//go:build integration

package testcluster

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"strings"
	"testing"

	"github.com/hyperspike/gitdb/internal/app"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/reflog"
	"github.com/hyperspike/gitdb/internal/store/db"
	"github.com/hyperspike/gitdb/internal/transport"
)

// A push driven by hand through three real nodes: Prepare, Promote, a commit written as the
// router will (M1.R4), then Apply, which advances each replica in PostgreSQL as its own login.
func TestRealNodesPushByHand(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	cx := tctx(t)
	if _, err := c.DB.Super.Exec(cx, `
		INSERT INTO principals (id, kind, name) VALUES (1, 'user', 'alice');
		INSERT INTO orgs (id, name) VALUES (1, 'acme');
		INSERT INTO repos (id, org_id, path) VALUES (5, 1, 'acme/api');
		INSERT INTO replicas (repo_id, node_id, state) VALUES (5,'n1','healthy'), (5,'n2','healthy'), (5,'n3','healthy');`); err != nil {
		t.Fatal(err)
	}
	git, err := gitexec.New(cx, gitexec.Options{Home: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	run := func(stdin string, args ...string) string {
		cmd := gitexec.Cmd{Dir: src, Args: args}
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		out, err := git.Output(cx, cmd)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	run("", "init", "-q")
	blob := run("hello\n", "hash-object", "-w", "--stdin")
	tree := run("100644 blob "+blob+"\tREADME\n", "mktree")
	commit := run("", "-c", "user.name=a", "-c", "user.email=a@e", "commit-tree", tree, "-m", "first")
	var pack bytes.Buffer
	if err := git.Run(cx, gitexec.Cmd{Dir: src, Args: []string{"pack-objects", "--stdout", "--revs"}, Stdin: strings.NewReader(commit + "\n"), Stdout: &pack}); err != nil {
		t.Fatal(err)
	}
	newID, _ := hex.DecodeString(commit)
	tx := transport.TxID{0xab}
	cmds := []transport.Command{{Name: "refs/heads/main", New: newID}}

	for _, id := range c.Nodes() {
		cl := c.Client(0, id)
		if err := cl.CreateRepo(cx, 5, "sha1", 0); err != nil {
			t.Fatalf("%s create: %v", id, err)
		}
		w, err := cl.Prepare(cx, transport.PrepareHeader{Repo: 5, Tx: tx, Commands: cmds, ObjectFormat: "sha1"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(pack.Bytes()); err != nil {
			t.Fatal(err)
		}
		if _, err := w.CloseAndVerify(); err != nil {
			t.Fatalf("%s prepare: %v", id, err)
		}
		if err := cl.Promote(cx, 5, tx); err != nil {
			t.Fatalf("%s promote: %v", id, err)
		}
	}
	updates, _ := reflog.Encode([]reflog.Update{{Name: "refs/heads/main", New: commit}})
	if _, err := c.DB.Super.Exec(cx, `
		UPDATE repos SET generation = 1 WHERE id = 5;
		INSERT INTO refs (repo_id, org_id, name, target) VALUES (5, 1, 'refs/heads/main', decode('`+commit+`', 'hex'));`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB.Super.Exec(cx, `INSERT INTO ref_log (repo_id, org_id, generation, txid, updates, principal_id, auth_method)
		VALUES (5, 1, 1, '`+uuid(tx)+`', $1, 1, 'token')`, updates); err != nil {
		t.Fatal(err)
	}
	for _, id := range c.Nodes() {
		if g, err := c.Client(0, id).Apply(cx, 5, 1); err != nil || g != 1 {
			t.Fatalf("%s apply: %d %v", id, g, err)
		}
	}
	var n int
	if err := c.DB.Super.QueryRow(cx, `SELECT count(*) FROM replicas WHERE repo_id = 5 AND applied_generation = 1`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("replicas at generation 1: %d %v", n, err)
	}

	// The advertisement each node serves is PostgreSQL's refs (I2).
	rw, err := c.Client(0, "n2").UploadPack(cx, transport.UploadPackHeader{Repo: 5, AdvertiseRefs: true, MinGeneration: 1})
	if err != nil {
		t.Fatal(err)
	}
	_ = rw.Close()
	adv, err := io.ReadAll(rw)
	if err != nil || !bytes.Contains(adv, []byte(commit+" refs/heads/main")) {
		t.Fatalf("advertisement: %q %v", adv, err)
	}

	// RLS: n1's login can't move n2's replica.
	other := app.NewNodeStore(db.New(c.DB.Pool(t, "node_n1")), "n2")
	if ok, err := other.CASApplied(context.Background(), 5, 1, 2); ok || err != nil {
		t.Fatalf("n1 moved n2's replica: %v %v", ok, err)
	}
}

func uuid(tx transport.TxID) string {
	h := hex.EncodeToString(tx[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
