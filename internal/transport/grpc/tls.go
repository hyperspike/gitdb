package grpc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/hyperspike/gitdb/internal/certs"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
)

// TLSFiles names the PEM files of one service's mTLS identity (config.TLS).
type TLSFiles struct {
	CAFile, CertFile, KeyFile string
	// TrustDomain of the spiffe:// identities; empty means certs.DefaultTrustDomain.
	TrustDomain string
	// CheckEvery and OnError tune reloading (certs.Options).
	CheckEvery time.Duration
	OnError    func(error)
	OnReload   func()
	// Watch keeps checking the files until it is done (certs.Options.Watch).
	Watch context.Context
}

// Empty reports whether no TLS files are configured.
func (f TLSFiles) Empty() bool { return f.CAFile == "" && f.CertFile == "" && f.KeyFile == "" }

func (f TLSFiles) trustDomain() string {
	if f.TrustDomain == "" {
		return certs.DefaultTrustDomain
	}
	return f.TrustDomain
}

func (f TLSFiles) source() (*certs.Source, error) {
	if f.Empty() {
		return nil, errors.New("tls: no files configured")
	}
	if f.CAFile == "" {
		return nil, errors.New("tls: ca_file is required")
	}
	return certs.Load(certs.Files{CAFile: f.CAFile, CertFile: f.CertFile, KeyFile: f.KeyFile},
		certs.Options{CheckEvery: f.CheckEvery, OnError: f.OnError, OnReload: f.OnReload, Watch: f.Watch})
}

// ServerTLS returns a node's server credentials (design §10.2): TLS 1.3, a client certificate
// signed by the CA and naming a GitDB identity. Which identities may call which RPC is
// checked per call (ServerOptions.TrustDomain). The key pair and CA bundle reload when their
// files change (M4.X1).
func ServerTLS(f TLSFiles) (credentials.TransportCredentials, error) {
	src, err := f.source()
	if err != nil {
		return nil, err
	}
	td := f.trustDomain()
	return credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS13,
		// Verified in VerifyConnection, against the CA bundle as it is now.
		ClientAuth:     tls.RequireAnyClientCert,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return src.Certificate(), nil },
		VerifyConnection: func(cs tls.ConnectionState) error {
			_, err := certs.VerifyPeer(cs, src.Pool(), x509.ExtKeyUsageClientAuth, td)
			return err
		},
	}), nil
}

// ClientTLS returns the credentials a router, reconciler, node or gitdb-admin dials nodes
// with. The server must present a certificate from the CA whose identity is the node the
// client meant to reach: the TLS server name is the node ID (Dial sets it), never the address,
// so a proxy in the path changes nothing and one node can't answer for another.
func ClientTLS(f TLSFiles) (credentials.TransportCredentials, error) {
	src, err := f.source()
	if err != nil {
		return nil, err
	}
	td := f.trustDomain()
	return credentials.NewTLS(&tls.Config{
		MinVersion:           tls.VersionTLS13,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return src.Certificate(), nil },
		// The chain is verified in VerifyConnection, against the CA bundle as it is now, and
		// the name against the node identity rather than a DNS name.
		InsecureSkipVerify: true, // #nosec G402 -- VerifyConnection does the verification
		VerifyConnection: func(cs tls.ConnectionState) error {
			id, err := certs.VerifyPeer(cs, src.Pool(), x509.ExtKeyUsageServerAuth, td)
			if err != nil {
				return err
			}
			if id.Role != certs.RoleNode || id.Name != cs.ServerName {
				return fmt.Errorf("tls: peer is %s, want node/%s", id, cs.ServerName)
			}
			return nil
		},
	}), nil
}

// methodRoles says which identities may call each node RPC (M4.X1). A node certificate can't
// promote, apply or delete on another node, and a router can't take backups: a compromised
// service gets only the calls its role needs. The router serves the admin API, which creates,
// forks and deletes repos. gitdb-admin reads through UploadPack for check --full. An RPC
// missing here is refused, so a new one must be added deliberately.
var methodRoles = map[string][]certs.Role{
	nodev1.BulkService_Prepare_FullMethodName:           {certs.RoleRouter},
	nodev1.ComputeService_Compute_FullMethodName:        {certs.RoleRouter},
	nodev1.BulkService_UploadPack_FullMethodName:        {certs.RoleRouter, certs.RoleAdmin},
	nodev1.BulkService_InternalFetch_FullMethodName:     {certs.RoleNode},
	nodev1.ControlService_Promote_FullMethodName:        {certs.RoleRouter, certs.RoleReconciler},
	nodev1.ControlService_Abort_FullMethodName:          {certs.RoleRouter, certs.RoleReconciler},
	nodev1.ControlService_Apply_FullMethodName:          {certs.RoleRouter, certs.RoleReconciler},
	nodev1.ControlService_Heal_FullMethodName:           {certs.RoleRouter, certs.RoleReconciler},
	nodev1.ControlService_RunHooks_FullMethodName:       {certs.RoleRouter},
	nodev1.ControlService_CreateRepo_FullMethodName:     {certs.RoleRouter},
	nodev1.ControlService_RunMaintenance_FullMethodName: {certs.RoleReconciler},
	nodev1.ControlService_ScanRepo_FullMethodName:       {certs.RoleReconciler},
	nodev1.ControlService_SyncPool_FullMethodName:       {certs.RoleRouter, certs.RoleReconciler},
	nodev1.ControlService_LeavePool_FullMethodName:      {certs.RoleRouter},
	nodev1.ControlService_DeleteRepo_FullMethodName:     {certs.RoleRouter, certs.RoleReconciler},
	nodev1.ControlService_DeletePool_FullMethodName:     {certs.RoleReconciler},
	nodev1.ControlService_Backup_FullMethodName:         {certs.RoleReconciler},
	nodev1.ControlService_Restore_FullMethodName:        {certs.RoleReconciler},
}

// readAPIPrefix is the public git API's package (M5.R1). On a node's read listener only the
// router may call it: the router has authenticated and authorized the end user, and rewrote
// the request for the replica it chose.
const readAPIPrefix = "/gitdb.git.v1."

func rolesFor(method string) []certs.Role {
	if strings.HasPrefix(method, readAPIPrefix) {
		return []certs.Role{certs.RoleRouter}
	}
	return methodRoles[method]
}

type peerKey struct{}

// peerIdentity is the caller's identity, when the server checked one.
func peerIdentity(ctx context.Context) (certs.Identity, bool) {
	id, ok := ctx.Value(peerKey{}).(certs.Identity)
	return id, ok
}

// authorize returns ctx carrying the caller's identity, or PermissionDenied.
func authorize(ctx context.Context, method, td string) (context.Context, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "no peer")
	}
	ti, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(ti.State.PeerCertificates) == 0 {
		return nil, status.Error(codes.Unauthenticated, "no client certificate")
	}
	id, err := certs.IdentityOf(ti.State.PeerCertificates[0], td)
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}
	if !slices.Contains(rolesFor(method), id.Role) {
		return nil, status.Errorf(codes.PermissionDenied, "%s may not call %s", id, method)
	}
	return context.WithValue(ctx, peerKey{}, id), nil
}

type authorizedStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s authorizedStream) Context() context.Context { return s.ctx }

// authzOptions are the interceptors that enforce methodRoles.
func authzOptions(td string) []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
			ctx, err := authorize(ctx, info.FullMethod, td)
			if err != nil {
				return nil, err
			}
			return h(ctx, req)
		}),
		grpc.ChainStreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
			ctx, err := authorize(ss.Context(), info.FullMethod, td)
			if err != nil {
				return err
			}
			return h(srv, authorizedStream{ServerStream: ss, ctx: ctx})
		}),
	}
}
