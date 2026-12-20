package gitapi

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
)

type treeServer struct {
	gitv1.UnimplementedTreeServiceServer
	s *Server
}

type blobServer struct {
	gitv1.UnimplementedBlobServiceServer
	s *Server
}

func entryMode(m string) gitv1.EntryMode {
	switch m {
	case "100644", "100664":
		return gitv1.EntryMode_ENTRY_MODE_FILE
	case "100755":
		return gitv1.EntryMode_ENTRY_MODE_EXECUTABLE
	case "120000":
		return gitv1.EntryMode_ENTRY_MODE_SYMLINK
	case "040000":
		return gitv1.EntryMode_ENTRY_MODE_TREE
	case "160000":
		return gitv1.EntryMode_ENTRY_MODE_SUBMODULE
	}
	return gitv1.EntryMode_ENTRY_MODE_UNSPECIFIED
}

// parseLsTree parses git ls-tree -z -l output: "<mode> <type> <id> <size>\t<path>\0".
func parseLsTree(out []byte) ([]*gitv1.TreeEntry, error) {
	var entries []*gitv1.TreeEntry
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		meta, path, ok := bytes.Cut(rec, []byte("\t"))
		f := strings.Fields(string(meta))
		if !ok || len(f) != 4 {
			return nil, errors.New("gitapi: ls-tree: bad line")
		}
		e := &gitv1.TreeEntry{Path: append([]byte(nil), path...), Mode: entryMode(f[0]), Type: objectType(f[1]), Id: f[2]}
		if f[1] == "commit" {
			e.Type = gitv1.ObjectType_OBJECT_TYPE_COMMIT // a submodule
		}
		if f[3] != "-" {
			e.Size, _ = strconv.ParseInt(f[3], 10, 64)
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// pathEntry is path's entry at commit: the root tree for an empty path.
func (s *Server) pathEntry(ctx context.Context, r *repo, commit string, path []byte) (*gitv1.TreeEntry, error) {
	if err := checkPaths([][]byte{path}); err != nil {
		return nil, err
	}
	if len(path) == 0 {
		out, err := s.run(ctx, r, commit+"^{tree}\n", "cat-file", "--batch-check=%(objectname)")
		if err != nil {
			return nil, err
		}
		return &gitv1.TreeEntry{Mode: gitv1.EntryMode_ENTRY_MODE_TREE, Type: gitv1.ObjectType_OBJECT_TYPE_TREE, Id: strings.TrimSpace(string(out))}, nil
	}
	out, err := s.run(ctx, r, "", "--literal-pathspecs", "ls-tree", "-z", "-l", "--full-tree", "--end-of-options", commit, "--", string(path))
	if err != nil {
		return nil, err
	}
	entries, err := parseLsTree(out)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if bytes.Equal(e.GetPath(), path) {
			return e, nil
		}
	}
	return nil, notFound("path %q", path)
}

// commitAndPath resolves a revision and then path at it.
func (s *Server) commitAndPath(ctx context.Context, h *gitv1.ReadHeader, rev string, path []byte) (*repo, string, *gitv1.TreeEntry, error) {
	r, ids, err := s.commits(ctx, h, []string{rev}, false)
	if err != nil {
		return nil, "", nil, err
	}
	e, err := s.pathEntry(ctx, r, ids[0], path)
	if err != nil {
		return nil, "", nil, toStatus(err)
	}
	return r, ids[0], e, nil
}

func (t treeServer) GetPathInfo(ctx context.Context, req *gitv1.GetPathInfoRequest) (*gitv1.GetPathInfoResponse, error) {
	ctx, done, err := t.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, commit, e, err := t.s.commitAndPath(ctx, req.GetHeader(), req.GetRevision(), req.GetPath())
	if err != nil {
		return nil, err
	}
	return &gitv1.GetPathInfoResponse{Header: r.header(), CommitId: commit, Entry: e}, nil
}

func (t treeServer) GetTreeEntries(ctx context.Context, req *gitv1.GetTreeEntriesRequest) (*gitv1.GetTreeEntriesResponse, error) {
	tok, err := decodeToken(req.GetPage().GetToken())
	if err != nil {
		return nil, toStatus(err)
	}
	ctx, done, err := t.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	var r *repo
	var commit string
	if tok != nil {
		if len(tok.IDs) != 1 {
			return nil, status.Error(codes.InvalidArgument, "bad page token")
		}
		if r, err = t.s.open(ctx, req.GetHeader(), nil); err != nil {
			return nil, err
		}
		if err := t.s.checkReachable(ctx, r, tok.IDs); err != nil {
			return nil, toStatus(err)
		}
		r.atToken(tok)
		commit = tok.IDs[0]
	} else {
		var ids []string
		if r, ids, err = t.s.commits(ctx, req.GetHeader(), []string{req.GetRevision()}, false); err != nil {
			return nil, err
		}
		commit = ids[0]
	}
	dir, err := t.s.pathEntry(ctx, r, commit, req.GetPath())
	if err != nil {
		return nil, toStatus(err)
	}
	if dir.GetType() != gitv1.ObjectType_OBJECT_TYPE_TREE {
		return nil, status.Errorf(codes.InvalidArgument, "%q is not a directory", req.GetPath())
	}
	args := []string{"--literal-pathspecs", "ls-tree", "-z", "-l", "--full-tree"}
	if req.GetRecursive() {
		args = append(args, "-r")
	}
	args = append(args, "--end-of-options", commit)
	if p := req.GetPath(); len(p) > 0 {
		args = append(args, "--", string(p)+"/")
	}
	out, err := t.s.run(ctx, r, "", args...)
	if err != nil {
		return nil, toStatus(err)
	}
	entries, err := parseLsTree(out)
	if err != nil {
		return nil, toStatus(err)
	}
	if !req.GetRecursive() {
		// Directories first, then files, as git hosts list a tree.
		sort.SliceStable(entries, func(i, j int) bool {
			di := entries[i].GetType() == gitv1.ObjectType_OBJECT_TYPE_TREE
			dj := entries[j].GetType() == gitv1.ObjectType_OBJECT_TYPE_TREE
			if di != dj {
				return di
			}
			return bytes.Compare(entries[i].GetPath(), entries[j].GetPath()) < 0
		})
	}
	offset := 0
	if tok != nil {
		offset = tok.Offset
	}
	size := pageSize(req.GetPage().GetSize())
	resp := &gitv1.GetTreeEntriesResponse{Header: r.header(), CommitId: commit, TreeId: dir.GetId()}
	if offset < len(entries) {
		end := min(offset+size, len(entries))
		resp.Entries = entries[offset:end]
		if end < len(entries) {
			resp.NextPageToken = pageToken{Gen: int64(r.gen), IDs: []string{commit}, Offset: end}.encode()
		}
	}
	return resp, nil
}

// sniff is how much of a blob git looks at to call it binary.
const sniff = 8000

func blobInfo(commit string, e *gitv1.TreeEntry, head []byte) *gitv1.BlobInfo {
	return &gitv1.BlobInfo{
		CommitId: commit, Id: e.GetId(), Size: e.GetSize(), Mode: e.GetMode(),
		Binary:     bytes.IndexByte(head[:min(len(head), sniff)], 0) >= 0,
		LfsPointer: e.GetSize() < 1024 && bytes.HasPrefix(head, []byte("version https://git-lfs.github.com/spec/v1")),
	}
}

func isBlob(e *gitv1.TreeEntry) bool { return e.GetType() == gitv1.ObjectType_OBJECT_TYPE_BLOB }

// chunkSize is the data per streamed message.
const chunkSize = 64 << 10

func (b blobServer) GetBlob(req *gitv1.GetBlobRequest, stream grpc.ServerStreamingServer[gitv1.GetBlobResponse]) error {
	ctx, done, err := b.s.begin(stream.Context())
	if err != nil {
		return err
	}
	defer done()
	r, commit, e, err := b.s.commitAndPath(ctx, req.GetHeader(), req.GetRevision(), req.GetPath())
	if err != nil {
		return err
	}
	if !isBlob(e) {
		return status.Errorf(codes.InvalidArgument, "%q is not a file", req.GetPath())
	}
	limit := req.GetLimit()
	if limit <= 0 || limit > e.GetSize() {
		limit = e.GetSize()
	}
	w := &blobWriter{limit: limit, send: func(first bool, data []byte) error {
		m := &gitv1.GetBlobResponse{Data: data}
		if first {
			m.Header, m.Info, m.Truncated = r.header(), blobInfo(commit, e, data), limit < e.GetSize()
		}
		return stream.Send(m)
	}}
	err = b.s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Stdout: w, Args: []string{"cat-file", "blob", e.GetId()}})
	if err != nil && !errors.Is(err, errLimit) && !w.full() {
		return toStatus(err)
	}
	return w.flush()
}

var errLimit = errors.New("gitapi: limit reached")

// blobWriter sends what git writes in chunks, the first holding at least sniff bytes (or the
// whole blob) so that its info can say whether the blob is binary. It stops at limit.
type blobWriter struct {
	limit, n int64
	buf      []byte
	sent     bool
	send     func(first bool, data []byte) error
}

func (w *blobWriter) full() bool { return w.n >= w.limit }

func (w *blobWriter) Write(p []byte) (int, error) {
	if w.full() {
		return 0, errLimit
	}
	take := p[:min(int64(len(p)), w.limit-w.n)]
	w.n += int64(len(take))
	w.buf = append(w.buf, take...)
	for len(w.buf) >= chunkSize { // > sniff, so the first message can tell binary from text
		if err := w.send(!w.sent, w.buf[:chunkSize]); err != nil {
			return 0, err
		}
		w.sent = true
		w.buf = append(w.buf[:0:0], w.buf[chunkSize:]...)
	}
	if w.full() {
		return len(take), errLimit
	}
	return len(p), nil
}

// flush sends what's left; the first message is always sent, even for an empty blob.
func (w *blobWriter) flush() error {
	if len(w.buf) == 0 && w.sent {
		return nil
	}
	err := w.send(!w.sent, w.buf)
	w.sent, w.buf = true, nil
	return err
}

// maxBlobsBytes caps GetBlobs' content.
const maxBlobsBytes = 16 << 20

func (b blobServer) GetBlobs(ctx context.Context, req *gitv1.GetBlobsRequest) (*gitv1.GetBlobsResponse, error) {
	paths := req.GetPaths()
	if len(paths) == 0 || len(paths) > 1000 {
		return nil, status.Error(codes.InvalidArgument, "give 1 to 1000 paths")
	}
	if err := checkPaths(paths); err != nil {
		return nil, toStatus(err)
	}
	limit := req.GetLimit()
	if limit <= 0 {
		limit = 1 << 20
	}
	ctx, done, err := b.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, ids, err := b.s.commits(ctx, req.GetHeader(), []string{req.GetRevision()}, false)
	if err != nil {
		return nil, err
	}
	commit := ids[0]
	args := []string{"--literal-pathspecs", "ls-tree", "-z", "-l", "--full-tree", "--end-of-options", commit, "--"}
	for _, p := range paths {
		args = append(args, string(p))
	}
	out, err := b.s.run(ctx, r, "", args...)
	if err != nil {
		return nil, toStatus(err)
	}
	entries, err := parseLsTree(out)
	if err != nil {
		return nil, toStatus(err)
	}
	byPath := make(map[string]*gitv1.TreeEntry, len(entries))
	for _, e := range entries {
		byPath[string(e.GetPath())] = e
	}
	var want []*gitv1.TreeEntry
	var budget int64 = maxBlobsBytes
	for _, p := range paths {
		e := byPath[string(p)]
		if e == nil || !isBlob(e) {
			continue
		}
		take := min(e.GetSize(), limit)
		if take > budget {
			break
		}
		budget -= take
		want = append(want, e)
	}
	oids := make([]string, len(want))
	for i, e := range want {
		oids[i] = e.GetId()
	}
	objs, err := b.s.readObjects(ctx, r, oids, limit)
	if err != nil {
		return nil, toStatus(err)
	}
	resp := &gitv1.GetBlobsResponse{Header: r.header(), CommitId: commit}
	for i, o := range objs {
		if o.typ != "blob" {
			continue
		}
		e := want[i]
		resp.Blobs = append(resp.Blobs, &gitv1.Blob{Path: e.GetPath(), Info: blobInfo(commit, e, o.data), Data: o.data, Truncated: int64(len(o.data)) < o.size})
	}
	return resp, nil
}
