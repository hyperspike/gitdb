//go:build integration

package testcluster

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/hyperspike/gitdb/internal/app"
	"github.com/hyperspike/gitdb/internal/config"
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

	// F35: n1's login can't move n2's replica, and the refusal is reported as an identity
	// violation rather than a lost race.
	other := app.NewNodeStore(db.New(c.DB.Pool(t, "node_n1")), "n2")
	if ok, err := other.CASApplied(context.Background(), 5, 1, 2); ok || !errors.Is(err, app.ErrIdentity) {
		t.Fatalf("n1 CAS on n2's replica: ok=%v err=%v, want ErrIdentity", ok, err)
	}
	var g int64
	if err := c.DB.Super.QueryRow(cx, `SELECT applied_generation FROM replicas WHERE repo_id = 5 AND node_id = 'n2'`).Scan(&g); err != nil || g != 1 {
		t.Fatalf("n2's replica at %d (%v), want 1", g, err)
	}
	// A lost race is not a violation.
	if ok, err := app.NewNodeStore(db.New(c.DB.Pool(t, "node_n2")), "n2").CASApplied(context.Background(), 5, 0, 1); ok || err != nil {
		t.Fatalf("stale CAS: ok=%v err=%v", ok, err)
	}
}

func uuid(tx transport.TxID) string {
	h := hex.EncodeToString(tx[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// M2.L4: a node won't start under another node's database login.
func TestNodeIdentityMismatch(t *testing.T) {
	c := New(t, Options{Nodes: 1})
	var cfg config.Node
	c.loadConfig(&cfg, "GITDB_PG_DSN="+c.DB.DSN("node_n1"), "GITDB_NODE_ID=n9", "GITDB_DATA_DIR="+t.TempDir(),
		"GITDB_CONTROL_LISTEN=127.0.0.1:0", "GITDB_BULK_LISTEN=127.0.0.1:0")
	err := app.RunNode(tctx(t), cfg, app.NodeDeps{Deps: app.Deps{Clock: c.clock, Log: c.logger("gitdb-node", "n9"), HTTP: listen(t, "127.0.0.1:0")}})
	if err == nil || !strings.Contains(err.Error(), "node identity") {
		t.Fatalf("RunNode as node_n1 with node_id n9: %v", err)
	}
}
