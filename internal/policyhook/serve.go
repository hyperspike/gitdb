package policyhook

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"google.golang.org/grpc"

	hookv1 "github.com/hyperspike/gitdb/api/gen/gitdb/hook/v1"
)

// Handler is a policy hook written in Go. Check returns the rejections, none to accept. An
// error fails the call, which the push sees as retryable, never as a rejection.
type Handler interface {
	Check(ctx context.Context, req *Request) ([]Rejection, error)
}

// HandlerFunc adapts a function to Handler.
type HandlerFunc func(ctx context.Context, req *Request) ([]Rejection, error)

// Check implements Handler.
func (f HandlerFunc) Check(ctx context.Context, req *Request) ([]Rejection, error) {
	return f(ctx, req)
}

// Request is one push, with reads over its quarantine.
type Request struct {
	Push
	st grpc.BidiStreamingServer[hookv1.CheckRequest, hookv1.CheckResponse]
}

// ReadObject reads an object, at most maxBytes of its content (0 for all). The header's Size
// is the full size. A missing object is ErrMissing.
func (r *Request) ReadObject(oid string, maxBytes int64) (Object, []byte, error) {
	if err := r.st.Send(&hookv1.CheckResponse{Msg: &hookv1.CheckResponse_ReadObject{
		ReadObject: &hookv1.ReadObject{Oid: oid, MaxBytes: maxBytes}}}); err != nil {
		return Object{}, nil, err
	}
	var o Object
	var data bytes.Buffer
	for first := true; ; first = false {
		m, err := r.st.Recv()
		if err != nil {
			return Object{}, nil, err
		}
		c := m.GetObject()
		if c == nil {
			return Object{}, nil, fmt.Errorf("policyhook: expected an object, got %T", m.GetMsg())
		}
		if c.GetMissing() {
			return Object{OID: oid}, nil, fmt.Errorf("%w: %s", ErrMissing, oid)
		}
		if first {
			o = Object{OID: c.GetOid(), Type: c.GetType(), Size: c.GetSize()}
		}
		data.Write(c.GetData())
		if c.GetLast() {
			return o, data.Bytes(), nil
		}
	}
}

// NewObjects lists every object the push adds.
func (r *Request) NewObjects() ([]NewObject, error) {
	if err := r.st.Send(&hookv1.CheckResponse{Msg: &hookv1.CheckResponse_ListNewObjects{ListNewObjects: &hookv1.ListNewObjects{}}}); err != nil {
		return nil, err
	}
	var out []NewObject
	for {
		m, err := r.st.Recv()
		if err != nil {
			return nil, err
		}
		page := m.GetNewObjects()
		if page == nil {
			return nil, fmt.Errorf("policyhook: expected new objects, got %T", m.GetMsg())
		}
		for _, o := range page.GetObjects() {
			out = append(out, NewObject{OID: o.GetOid(), Type: o.GetType(), Size: o.GetSize(), Path: o.GetPath()})
		}
		if page.GetLast() {
			return out, nil
		}
	}
}

// Server adapts a Handler to the PolicyHookService; register it with Register.
type Server struct {
	hookv1.UnimplementedPolicyHookServiceServer
	h Handler
}

// Register serves h as the PolicyHookService on s.
func Register(s grpc.ServiceRegistrar, h Handler) {
	hookv1.RegisterPolicyHookServiceServer(s, &Server{h: h})
}

// Check implements hookv1.PolicyHookServiceServer.
func (s *Server) Check(st grpc.BidiStreamingServer[hookv1.CheckRequest, hookv1.CheckResponse]) error {
	m, err := st.Recv()
	if err != nil {
		return err
	}
	p := m.GetPush()
	if p == nil {
		return errors.New("policyhook: the first message must be a push")
	}
	req := &Request{st: st, Push: Push{RepoID: p.GetRepoId(), RepoPath: p.GetRepoPath(), PushOptions: p.GetPushOptions(),
		PusherID: p.GetPusherId(), ObjectFormat: p.GetObjectFormat(), Via: p.GetVia(), AuthMethod: p.GetAuthMethod(),
		ActingFor: p.GetActingForId(), CredentialID: p.GetCredentialId(), DeployKey: p.GetDeployKey()}}
	if pr := p.GetPullRequest(); pr != nil {
		req.PullRequest = &PullRequest{Number: pr.GetNumber(), HeadOID: pr.GetHeadOid(), BaseOID: pr.GetBaseOid(), HeadRepositoryID: pr.GetHeadRepositoryId()}
	}
	for _, u := range p.GetUpdates() {
		req.Updates = append(req.Updates, Update{Ref: u.GetRefName(), Old: u.GetOldOid(), New: u.GetNewOid()})
	}
	rej, err := s.h.Check(st.Context(), req)
	if err != nil {
		return err
	}
	v := &hookv1.Verdict{}
	for _, r := range rej {
		v.Rejections = append(v.Rejections, &hookv1.Rejection{RefName: r.Ref, Message: r.Message})
	}
	return st.Send(&hookv1.CheckResponse{Msg: &hookv1.CheckResponse_Verdict{Verdict: v}})
}
