package policyhook

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type fakeSource struct {
	objs map[string][]byte
	news []NewObject
}

func (f fakeSource) ReadObject(_ context.Context, oid string) (Object, io.Reader, error) {
	b, ok := f.objs[oid]
	if !ok {
		return Object{}, nil, ErrMissing
	}
	return Object{OID: oid, Type: "blob", Size: int64(len(b))}, bytes.NewReader(b), nil
}

func (f fakeSource) NewObjects(context.Context) ([]NewObject, error) { return f.news, nil }

func serve(t *testing.T, h Handler) *Client {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	s := grpc.NewServer()
	Register(s, h)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	conn, err := grpc.NewClient("passthrough:///hook",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(conn)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestCheckProtocol(t *testing.T) {
	big := bytes.Repeat([]byte("x"), 3*chunkSize+17)
	src := fakeSource{objs: map[string][]byte{"aa": big, "bb": nil}}
	for i := range 2*pageSize + 3 {
		src.news = append(src.news, NewObject{OID: string(rune('a' + i%26)), Type: "blob", Size: int64(i)})
	}
	var seen Push
	c := serve(t, HandlerFunc(func(_ context.Context, req *Request) ([]Rejection, error) {
		seen = req.Push
		o, data, err := req.ReadObject("aa", 0)
		if err != nil || o.Size != int64(len(big)) || !bytes.Equal(data, big) {
			return nil, errors.New("full read wrong")
		}
		if o, data, err = req.ReadObject("aa", 10); err != nil || o.Size != int64(len(big)) || len(data) != 10 {
			return nil, errors.New("capped read wrong")
		}
		if o, data, err = req.ReadObject("bb", 0); err != nil || o.Size != 0 || len(data) != 0 {
			return nil, errors.New("empty read wrong")
		}
		if _, _, err := req.ReadObject("cc", 0); !errors.Is(err, ErrMissing) {
			return nil, errors.New("missing read wrong")
		}
		objs, err := req.NewObjects()
		if err != nil || len(objs) != len(src.news) {
			return nil, errors.New("listing wrong")
		}
		return []Rejection{{Ref: "refs/heads/main", Message: "no"}}, nil
	}))
	push := Push{RepoID: 7, RepoPath: "acme/api", Updates: []Update{{Ref: "refs/heads/main", New: "aa"}},
		PushOptions: []string{"ci.skip"}, PusherID: 3, ObjectFormat: "sha1", Via: "api", AuthMethod: "token",
		ActingFor: 9, CredentialID: 11, DeployKey: true,
		PullRequest: &PullRequest{Number: 7, HeadOID: "aa", BaseOID: "bb", HeadRepositoryID: 4}}
	rej, err := c.Check(context.Background(), push, src)
	if err != nil {
		t.Fatal(err)
	}
	if len(rej) != 1 || rej[0].Ref != "refs/heads/main" || rej[0].Message != "no" {
		t.Fatalf("rejections %+v", rej)
	}
	if !reflect.DeepEqual(seen, push) { // every field crosses: one the server drops fails here
		t.Fatalf("hook saw %+v (pull request %+v), sent %+v", seen, seen.PullRequest, push)
	}
}

func TestCheckErrorsAreNotRejections(t *testing.T) {
	c := serve(t, HandlerFunc(func(context.Context, *Request) ([]Rejection, error) { return nil, errors.New("boom") }))
	if _, err := c.Check(context.Background(), Push{}, fakeSource{}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
}

func TestMaxBlobSize(t *testing.T) {
	c := serve(t, MaxBlobSize{Limit: 100})
	src := fakeSource{news: []NewObject{{OID: "a", Type: "commit", Size: 500}, {OID: "b", Type: "blob", Size: 100, Path: "ok.txt"}}}
	if rej, err := c.Check(context.Background(), Push{}, src); err != nil || len(rej) != 0 {
		t.Fatalf("%+v %v", rej, err)
	}
	src.news = append(src.news, NewObject{OID: "c", Type: "blob", Size: 101, Path: "big.bin"})
	rej, err := c.Check(context.Background(), Push{}, src)
	if err != nil || len(rej) != 1 || rej[0].Ref != "" || !strings.Contains(rej[0].Message, "big.bin") {
		t.Fatalf("%+v %v", rej, err)
	}
}
