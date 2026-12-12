package invariant

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/pktline"
	"github.com/hyperspike/gitdb/internal/transport"
)

// NodeClients gives a client per node; *transport.Registry satisfies it.
type NodeClients interface {
	Get(id transport.NodeID) (transport.NodeClient, error)
}

// Remote is Nodes over the nodes' UploadPack RPC, for gitdb-admin check --full. Refs come from
// the v0 advertisement. Closure fetches a full pack for the tips into a scratch repo, indexes it
// and walks it: a replica missing any reachable object can't produce that pack.
type Remote struct {
	Nodes NodeClients
	Git   *gitexec.Runner
	// Scratch is where fetched packs are indexed; each Closure uses and removes a subdirectory.
	Scratch string
}

var _ Nodes = Remote{}

func (r Remote) client(node string) (transport.NodeClient, error) {
	cl, err := r.Nodes.Get(transport.NodeID(node))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return cl, nil
}

// Refs implements Nodes.
func (r Remote) Refs(ctx context.Context, node string, repo int64) (map[string]string, error) {
	cl, err := r.client(node)
	if err != nil {
		return nil, err
	}
	rw, err := cl.UploadPack(ctx, transport.UploadPackHeader{Repo: transport.RepoID(repo), AdvertiseRefs: true})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer func() { _ = rw.Close() }()
	if err := closeWrite(rw); err != nil {
		return nil, err
	}
	refs := map[string]string{}
	pr := pktline.NewReader(rw)
	for {
		line, kind, err := pr.ReadLine()
		if err != nil {
			return nil, fmt.Errorf("advertisement: %w", err)
		}
		if kind == pktline.Flush {
			return refs, nil
		}
		line, _ = pktline.SplitCapabilities(line)
		oid, name, ok := strings.Cut(strings.TrimSuffix(string(line), "\n"), " ")
		if !ok {
			return nil, fmt.Errorf("advertisement: bad line %q", line)
		}
		if name == "HEAD" || name == "capabilities^{}" || strings.HasSuffix(name, "^{}") {
			continue
		}
		refs[name] = oid
	}
}

// closeWrite ends the request side; a transport stream's Close is a half-close (CloseSend),
// and the response stays readable.
func closeWrite(rw io.ReadWriteCloser) error { return rw.Close() }

// Closure implements Nodes.
func (r Remote) Closure(ctx context.Context, node string, repo int64, tips []string) error {
	cl, err := r.client(node)
	if err != nil {
		return err
	}
	var req bytes.Buffer
	w := pktline.NewWriter(&req)
	for i, t := range tips {
		if i == 0 {
			_ = w.Line("want %s ofs-delta no-progress", t)
		} else {
			_ = w.Line("want %s", t)
		}
	}
	_ = w.Flush()
	_ = w.Line("done")
	rw, err := cl.UploadPack(ctx, transport.UploadPackHeader{Repo: transport.RepoID(repo)})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer func() { _ = rw.Close() }()
	if _, err := rw.Write(req.Bytes()); err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if err := closeWrite(rw); err != nil {
		return err
	}
	// "NAK", read unbuffered so the pack that follows stays in rw.
	if line, err := readPkt(rw); err != nil || strings.TrimSpace(line) != "NAK" {
		return fmt.Errorf("%w: upload-pack answered %q: %v", ErrMissing, line, err)
	}
	if err := os.MkdirAll(r.Scratch, 0o750); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(r.Scratch, "closure-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	scratch := filepath.Join(dir, "repo.git")
	if err := r.Git.Init(ctx, scratch, "sha1"); err != nil {
		return err
	}
	if _, err := r.Git.IndexPack(ctx, scratch, nil, rw, 0); err != nil {
		return fmt.Errorf("%w: %v", ErrMissing, err)
	}
	err = r.Git.Run(ctx, gitexec.Cmd{Dir: scratch, Stdin: strings.NewReader(strings.Join(tips, "\n") + "\n"),
		Args: []string{"rev-list", "--objects", "--stdin", "--quiet"}})
	var ge *gitexec.Error
	if errors.As(err, &ge) {
		return fmt.Errorf("%w: %s", ErrMissing, strings.TrimSpace(ge.Stderr))
	}
	return err
}

func readPkt(r io.Reader) (string, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return "", err
	}
	n, err := strconv.ParseUint(string(hdr[:]), 16, 16)
	if err != nil || n < 4 {
		return string(hdr[:]), fmt.Errorf("bad pkt-line header %q", hdr)
	}
	b := make([]byte, n-4)
	_, err = io.ReadFull(r, b)
	return string(b), err
}
