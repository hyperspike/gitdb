package client

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
)

type refs struct {
	gitv1.UnimplementedRefServiceServer
	md chan metadata.MD
}

func (r *refs) ListRefs(ctx context.Context, _ *gitv1.ListRefsRequest) (*gitv1.ListRefsResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	r.md <- md
	return &gitv1.ListRefsResponse{}, nil
}

func TestCredentialsAndActingFor(t *testing.T) {
	lis := bufconn.Listen(1 << 16)
	srv := grpc.NewServer()
	r := &refs{md: make(chan metadata.MD, 1)}
	gitv1.RegisterRefServiceServer(srv, r)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	calls := 0
	c, err := New("passthrough:///buf", WithInsecure(),
		WithTokenSource(func(context.Context) (string, error) { calls++; return "gdb_pat_x", nil }),
		WithDialOptions(grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) })))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx := ActingFor(ActingFor(t.Context(), "bob"), "alice")
	if _, err := c.Ref.ListRefs(ctx, &gitv1.ListRefsRequest{}); err != nil {
		t.Fatal(err)
	}
	md := <-r.md
	if got := md.Get("authorization"); len(got) != 1 || got[0] != "Bearer gdb_pat_x" {
		t.Errorf("authorization = %q", got)
	}
	if got := md.Get(ActingForHeader); len(got) != 1 || got[0] != "alice" {
		t.Errorf("%s = %q, want the last ActingFor only", ActingForHeader, got)
	}
	if calls != 1 {
		t.Errorf("token source called %d times", calls)
	}
}

func TestInsecureWithTLSRefused(t *testing.T) {
	if _, err := New("x", WithInsecure(), WithTLS(credentials.NewTLS(nil))); err == nil {
		t.Fatal("WithInsecure and WithTLS together were accepted")
	}
}
