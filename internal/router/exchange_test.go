package router

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

// The v0 SSH gate counts a session once, before "done" (or the flush of a request that wants
// nothing) reaches the node, with the kind git_access records, and passes the stream unchanged.
func TestV0Gate(t *testing.T) {
	cases := []struct {
		name string
		req  []byte
		kind string
	}{
		{"clone", request("want "+oid+" multi_ack", "want "+oid, "", "done"), kindClone},
		{"fetch", request("want "+oid, "", "have "+oid, "have "+oid, "", "done"), kindFetch},
		{"ls-remote", request(""), kindAdvertise},
		{"hang up", nil, kindAdvertise},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			counts := 0
			g := newV0Gate(&splitReader{b: c.req, n: 3}, func(q sniffed) error {
				counts++
				if q.kind() != c.kind {
					t.Errorf("kind = %s, want %s", q.kind(), c.kind)
				}
				if bytes.Contains(out.Bytes(), []byte("done")) {
					t.Error("counted after done passed")
				}
				return nil
			})
			if _, err := io.Copy(&out, g); err != nil {
				t.Fatal(err)
			}
			if counts != 1 || !bytes.Equal(out.Bytes(), c.req) || g.result() != nil {
				t.Fatalf("counts = %d, stream changed = %v, err = %v", counts, !bytes.Equal(out.Bytes(), c.req), g.result())
			}
		})
	}

	// Refused: nothing from "done" on passes, and the refusal is the gate's result.
	req := request("want "+oid, "", "have "+oid, "", "done")
	refused := &exchangeRefused{msg: "gitdb: over the limit"}
	g := newV0Gate(bytes.NewReader(req), func(sniffed) error { return refused })
	got, err := io.ReadAll(g)
	if !errors.Is(err, refused) || bytes.Contains(got, []byte("done")) || !errors.Is(g.result(), refused) {
		t.Fatalf("refused: read %q, err %v, result %v", got, err, g.result())
	}
	if _, err := g.Read(make([]byte, 10)); !errors.Is(err, refused) {
		t.Fatalf("read after the refusal = %v", err)
	}
}
