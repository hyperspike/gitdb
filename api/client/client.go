// Package client dials gitdb's public API (M5). It is deliberately thin: it sets up the
// connection and the call credentials and hands back the generated service clients, so
// every request and response is the proto contract itself.
//
//	c, err := client.New("gitdb.example.com:443", client.WithToken(tok))
//	...
//	ctx = client.ActingFor(ctx, "alice")
//	view, err := c.View.GetTreeView(ctx, req)
package client

import (
	"context"
	"crypto/tls"
	"errors"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	adminv1 "github.com/hyperspike/gitdb/api/gen/gitdb/admin/v1"
	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
)

// ActingForHeader is the metadata key naming the user a service acts for (M5.A3). Only a
// service account the gitdb admin has granted act_as may send it.
const ActingForHeader = "gitdb-acting-for"

// ActingFor returns ctx with the calls made under it acting for user (a gitdb login),
// replacing any acting-for user ctx already carried.
func ActingFor(ctx context.Context, user string) context.Context {
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Set(ActingForHeader, user)
	return metadata.NewOutgoingContext(ctx, md)
}

// TokenSource returns the bearer credential for a call: a gitdb token, an OIDC session, or
// a JWT from a trusted issuer such as the forge (M5.A2). It is called once per call, so it
// can refresh a short-lived token; it should cache.
type TokenSource func(ctx context.Context) (string, error)

// Option configures New.
type Option func(*options)

type options struct {
	tokens   TokenSource
	creds    credentials.TransportCredentials
	insecure bool
	dial     []grpc.DialOption
}

// WithToken sends a fixed bearer credential on every call.
func WithToken(token string) Option {
	return WithTokenSource(func(context.Context) (string, error) { return token, nil })
}

// WithTokenSource sends the credential ts returns on every call.
func WithTokenSource(ts TokenSource) Option { return func(o *options) { o.tokens = ts } }

// WithTLS sets the transport credentials, for a private CA or a client certificate. The
// default is TLS with the system roots.
func WithTLS(c credentials.TransportCredentials) Option { return func(o *options) { o.creds = c } }

// WithInsecure dials without TLS, for tests and unix sockets. Credentials are still sent.
func WithInsecure() Option { return func(o *options) { o.insecure = true } }

// WithDialOptions adds gRPC dial options, such as interceptors or a stats handler.
func WithDialOptions(d ...grpc.DialOption) Option {
	return func(o *options) { o.dial = append(o.dial, d...) }
}

// Client holds one connection to a router and the public API's service clients on it.
// It is safe for concurrent use.
type Client struct {
	conn *grpc.ClientConn

	Repository gitv1.RepositoryServiceClient
	Ref        gitv1.RefServiceClient
	Commit     gitv1.CommitServiceClient
	Tree       gitv1.TreeServiceClient
	Blob       gitv1.BlobServiceClient
	Diff       gitv1.DiffServiceClient
	Blame      gitv1.BlameServiceClient
	Archive    gitv1.ArchiveServiceClient
	View       gitv1.ViewServiceClient
	Conflict   gitv1.ConflictServiceClient
	Operation  gitv1.OperationServiceClient
	Event      gitv1.EventServiceClient
	// Admin manages orgs, repos and users, as the REST admin API does.
	Admin adminv1.AdminServiceClient
}

// New dials target (a gRPC target, such as host:port or unix:///path) lazily: the
// connection is made on the first call.
func New(target string, opts ...Option) (*Client, error) {
	var o options
	for _, f := range opts {
		f(&o)
	}
	if o.insecure && o.creds != nil {
		return nil, errors.New("client: WithInsecure and WithTLS together")
	}
	dial := []grpc.DialOption{}
	switch {
	case o.insecure:
		dial = append(dial, grpc.WithTransportCredentials(insecure.NewCredentials()))
	case o.creds != nil:
		dial = append(dial, grpc.WithTransportCredentials(o.creds))
	default:
		dial = append(dial, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})))
	}
	if o.tokens != nil {
		dial = append(dial, grpc.WithPerRPCCredentials(bearer{ts: o.tokens, secure: !o.insecure}))
	}
	conn, err := grpc.NewClient(target, append(dial, o.dial...)...)
	if err != nil {
		return nil, err
	}
	return &Client{
		conn:       conn,
		Repository: gitv1.NewRepositoryServiceClient(conn),
		Ref:        gitv1.NewRefServiceClient(conn),
		Commit:     gitv1.NewCommitServiceClient(conn),
		Tree:       gitv1.NewTreeServiceClient(conn),
		Blob:       gitv1.NewBlobServiceClient(conn),
		Diff:       gitv1.NewDiffServiceClient(conn),
		Blame:      gitv1.NewBlameServiceClient(conn),
		Archive:    gitv1.NewArchiveServiceClient(conn),
		View:       gitv1.NewViewServiceClient(conn),
		Conflict:   gitv1.NewConflictServiceClient(conn),
		Operation:  gitv1.NewOperationServiceClient(conn),
		Event:      gitv1.NewEventServiceClient(conn),
		Admin:      adminv1.NewAdminServiceClient(conn),
	}, nil
}

// Conn is the underlying connection, for services not wrapped here.
func (c *Client) Conn() *grpc.ClientConn { return c.conn }

// Close closes the connection.
func (c *Client) Close() error { return c.conn.Close() }

type bearer struct {
	ts     TokenSource
	secure bool
}

func (b bearer) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	tok, err := b.ts(ctx)
	if err != nil {
		return nil, err
	}
	if tok == "" {
		return nil, nil
	}
	return map[string]string{"authorization": "Bearer " + tok}, nil
}

func (b bearer) RequireTransportSecurity() bool { return b.secure }
