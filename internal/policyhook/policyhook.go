// Package policyhook is the custom policy hook protocol (M3.H2, design §11.3): the hook
// runner's client for an operator's PolicyHookService, and Serve, a helper for writing such a
// service in Go. A hook in another language implements proto/gitdb/hook/v1/policy.proto.
package policyhook

import (
	"context"
	"errors"
	"fmt"
	"io"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	hookv1 "github.com/hyperspike/gitdb/api/gen/gitdb/hook/v1"
)

// chunkSize is the most object content sent in one message.
const chunkSize = 1 << 20

// pageSize is the most objects listed in one message.
const pageSize = 4096

// Push describes a push to the hook.
type Push struct {
	RepoID       int64
	RepoPath     string
	Updates      []Update
	PushOptions  []string
	PusherID     int64
	ObjectFormat string
	// Via is "git" or "api" (M5.W1); AuthMethod is how the pusher authenticated.
	Via, AuthMethod string
	// ActingFor is the user a service acted for (M5.A3); CredentialID and DeployKey the
	// pusher's credential; PullRequest the forge pull request an API write merges (M6.H1).
	ActingFor, CredentialID int64
	DeployKey               bool
	PullRequest             *PullRequest
}

// PullRequest is the forge pull request an API write merges.
type PullRequest struct {
	Number           int64
	HeadOID, BaseOID string
	HeadRepositoryID int64
}

// Update is one ref update, with hex object ids; Old is empty for a create, New for a delete.
type Update struct {
	Ref, Old, New string
}

// Object is an object's header.
type Object struct {
	OID, Type string
	Size      int64
}

// NewObject is one object a push adds.
type NewObject struct {
	OID, Type, Path string
	Size            int64
}

// Rejection refuses one ref, or the whole push when Ref is empty.
type Rejection struct {
	Ref, Message string
}

// ErrMissing is an object neither the quarantine nor the repo has.
var ErrMissing = errors.New("policyhook: object missing")

// Source is the hook runner's view of the quarantine.
type Source interface {
	// ReadObject returns an object's header and content; the reader is valid until the next
	// call. A missing object is ErrMissing.
	ReadObject(ctx context.Context, oid string) (Object, io.Reader, error)
	// NewObjects lists the objects the push adds.
	NewObjects(ctx context.Context) ([]NewObject, error)
}

// Client calls an operator's PolicyHookService.
type Client struct {
	conn *grpc.ClientConn
	c    hookv1.PolicyHookServiceClient
}

// Dial connects to the hook at target (any gRPC target, e.g. "unix:///run/hook.sock" or
// "dns:///hook:9000"). tls nil dials in plaintext, which suits a hook on the same host.
func Dial(target string, tls credentials.TransportCredentials) (*Client, error) {
	if tls == nil {
		tls = insecure.NewCredentials()
	}
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(tls))
	if err != nil {
		return nil, fmt.Errorf("policyhook: %w", err)
	}
	return NewClient(conn), nil
}

// NewClient wraps an existing connection.
func NewClient(conn *grpc.ClientConn) *Client {
	return &Client{conn: conn, c: hookv1.NewPolicyHookServiceClient(conn)}
}

// Close closes the connection.
func (c *Client) Close() error { return c.conn.Close() }

// Check runs the hook on one push, answering its reads from src, and returns its verdict.
// Any error is an infrastructure failure, never a rejection.
func (c *Client) Check(ctx context.Context, push Push, src Source) ([]Rejection, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st, err := c.c.Check(ctx)
	if err != nil {
		return nil, fmt.Errorf("policyhook: %w", err)
	}
	p := &hookv1.Push{RepoId: push.RepoID, RepoPath: push.RepoPath, PushOptions: push.PushOptions,
		PusherId: push.PusherID, ObjectFormat: push.ObjectFormat, Via: push.Via, AuthMethod: push.AuthMethod,
		ActingForId: push.ActingFor, CredentialId: push.CredentialID, DeployKey: push.DeployKey}
	if pr := push.PullRequest; pr != nil {
		p.PullRequest = &hookv1.PullRequestMerge{Number: pr.Number, HeadOid: pr.HeadOID, BaseOid: pr.BaseOID, HeadRepositoryId: pr.HeadRepositoryID}
	}
	for _, u := range push.Updates {
		p.Updates = append(p.Updates, &hookv1.RefUpdate{RefName: u.Ref, OldOid: u.Old, NewOid: u.New})
	}
	if err := st.Send(&hookv1.CheckRequest{Msg: &hookv1.CheckRequest_Push{Push: p}}); err != nil {
		return nil, fmt.Errorf("policyhook: send push: %w", err)
	}
	for {
		resp, err := st.Recv()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("policyhook: hook ended without a verdict")
		}
		if err != nil {
			return nil, fmt.Errorf("policyhook: %w", err)
		}
		switch m := resp.GetMsg().(type) {
		case *hookv1.CheckResponse_Verdict:
			_ = st.CloseSend()
			var out []Rejection
			for _, r := range m.Verdict.GetRejections() {
				out = append(out, Rejection{Ref: r.GetRefName(), Message: r.GetMessage()})
			}
			return out, nil
		case *hookv1.CheckResponse_ReadObject:
			if err := sendObject(ctx, st, src, m.ReadObject); err != nil {
				return nil, err
			}
		case *hookv1.CheckResponse_ListNewObjects:
			if err := sendNewObjects(ctx, st, src); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("policyhook: unexpected message %T", m)
		}
	}
}

func sendObject(ctx context.Context, st grpc.BidiStreamingClient[hookv1.CheckRequest, hookv1.CheckResponse], src Source, req *hookv1.ReadObject) error {
	send := func(c *hookv1.ObjectChunk) error {
		return st.Send(&hookv1.CheckRequest{Msg: &hookv1.CheckRequest_Object{Object: c}})
	}
	o, body, err := src.ReadObject(ctx, req.GetOid())
	if errors.Is(err, ErrMissing) {
		return send(&hookv1.ObjectChunk{Oid: req.GetOid(), Missing: true, Last: true})
	}
	if err != nil {
		return fmt.Errorf("policyhook: read %s: %w", req.GetOid(), err)
	}
	limit := o.Size
	if m := req.GetMaxBytes(); m > 0 && m < limit {
		limit = m
	}
	first := &hookv1.ObjectChunk{Oid: o.OID, Type: o.Type, Size: o.Size}
	buf := make([]byte, min(limit, chunkSize))
	r := io.LimitReader(body, limit)
	for {
		n, err := io.ReadFull(r, buf)
		last := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		if err != nil && !last {
			return fmt.Errorf("policyhook: read %s: %w", o.OID, err)
		}
		c := &hookv1.ObjectChunk{Data: buf[:n]}
		if first != nil {
			c, first = first, nil
			c.Data = buf[:n]
		}
		if !last && int64(len(buf)) == 0 {
			last = true
		}
		c.Last = last
		if err := send(c); err != nil {
			return err
		}
		if last {
			return nil
		}
	}
}

func sendNewObjects(ctx context.Context, st grpc.BidiStreamingClient[hookv1.CheckRequest, hookv1.CheckResponse], src Source) error {
	objs, err := src.NewObjects(ctx)
	if err != nil {
		return fmt.Errorf("policyhook: list new objects: %w", err)
	}
	for start := 0; ; start += pageSize {
		page := &hookv1.NewObjects{}
		for _, o := range objs[start:min(start+pageSize, len(objs))] {
			page.Objects = append(page.Objects, &hookv1.NewObject{Oid: o.OID, Type: o.Type, Size: o.Size, Path: o.Path})
		}
		page.Last = start+pageSize >= len(objs)
		if err := st.Send(&hookv1.CheckRequest{Msg: &hookv1.CheckRequest_NewObjects{NewObjects: page}}); err != nil {
			return err
		}
		if page.Last {
			return nil
		}
	}
}
