package gitapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
)

type archiveServer struct {
	gitv1.UnimplementedArchiveServiceServer
	s *Server
}

// archiveCache keeps built archives on the node's disk, named by what determines their bytes:
// the tree, the mtime git stamps on every entry (the commit's time), the format and the
// prefix. Two commits with one tree and time share an entry. It holds at most max bytes,
// dropping the least recently served first.
type archiveCache struct {
	dir string
	max int64
	mu  sync.Mutex // serializes eviction
}

func newArchiveCache(dir string, maxBytes int64) (*archiveCache, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("gitapi: archive cache: %w", err)
	}
	// Leftovers of builds a crash interrupted.
	if tmp, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(tmp) > 0 {
		for _, t := range tmp {
			_ = os.Remove(t)
		}
	}
	return &archiveCache{dir: dir, max: maxBytes}, nil
}

func (c *archiveCache) path(key string) string { return filepath.Join(c.dir, key) }

// get opens a cached archive and marks it used.
func (c *archiveCache) get(key string) (*os.File, bool) {
	p := c.path(key)
	f, err := os.Open(p) // #nosec G304 -- a hash under the cache dir
	if err != nil {
		return nil, false
	}
	now := time.Now()
	_ = os.Chtimes(p, now, now)
	return f, true
}

// put builds an archive with build into the cache, then evicts down to max.
func (c *archiveCache) put(key string, build func(io.Writer) error) error {
	tmp, err := os.CreateTemp(c.dir, key+"-*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := build(tmp); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), c.path(key)); err != nil {
		return err
	}
	c.evict()
	return nil
}

func (c *archiveCache) evict() {
	c.mu.Lock()
	defer c.mu.Unlock()
	ents, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	type file struct {
		name string
		size int64
		used time.Time
	}
	var files []file
	var total int64
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".tmp") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, file{e.Name(), info.Size(), info.ModTime()})
		total += info.Size()
	}
	sort.Slice(files, func(i, j int) bool { return files[i].used.Before(files[j].used) })
	for _, f := range files {
		if total <= c.max {
			break
		}
		if os.Remove(filepath.Join(c.dir, f.name)) == nil {
			total -= f.size
		}
	}
}

func archiveFormat(f gitv1.ArchiveFormat) (string, error) {
	switch f {
	case gitv1.ArchiveFormat_ARCHIVE_FORMAT_TAR:
		return "tar", nil
	case gitv1.ArchiveFormat_ARCHIVE_FORMAT_TAR_GZ, gitv1.ArchiveFormat_ARCHIVE_FORMAT_UNSPECIFIED:
		return "tar.gz", nil
	case gitv1.ArchiveFormat_ARCHIVE_FORMAT_ZIP:
		return "zip", nil
	}
	return "", invalid("unknown archive format %v", f)
}

func (a archiveServer) GetArchive(req *gitv1.GetArchiveRequest, stream grpc.ServerStreamingServer[gitv1.GetArchiveResponse]) error {
	format, err := archiveFormat(req.GetFormat())
	if err != nil {
		return toStatus(err)
	}
	prefix := req.GetPrefix()
	if strings.ContainsRune(prefix, 0) || strings.Contains(prefix, "..") || strings.HasPrefix(prefix, "/") {
		return status.Error(codes.InvalidArgument, "bad prefix")
	}
	ctx, done, err := a.s.begin(stream.Context())
	if err != nil {
		return err
	}
	defer done()
	r, commit, e, err := a.s.commitAndPath(ctx, req.GetHeader(), req.GetRevision(), req.GetPath())
	if err != nil {
		return err
	}
	if e.GetType() != gitv1.ObjectType_OBJECT_TYPE_TREE {
		return status.Errorf(codes.InvalidArgument, "%q is not a directory", req.GetPath())
	}
	cs, err := a.s.readCommits(ctx, r, []string{commit})
	if err != nil || len(cs) != 1 {
		return toStatus(errors.Join(err, notFound("commit")))
	}
	mtime := cs[0].GetCommitter().GetWhen().GetSeconds()

	first := true
	cw := &chunker{w: func(p []byte) error {
		m := &gitv1.GetArchiveResponse{Data: p}
		if first {
			m.Header, m.CommitId, m.TreeId, first = r.header(), commit, e.GetId(), false
		}
		return stream.Send(m)
	}}
	build := func(w io.Writer) error {
		// Archiving the tree, not the commit, makes the bytes depend only on the cache key:
		// a commit would add its id to the tar header.
		return a.s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Stdout: w, Args: []string{
			"archive", "--format=" + format, "--prefix=" + prefix, "--mtime=" + strconv.FormatInt(mtime, 10),
			"--end-of-options", e.GetId()}})
	}
	if a.s.archives == nil {
		if err := build(cw); err != nil {
			return toStatus(err)
		}
	} else {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s\x00%s", e.GetId(), mtime, format, prefix)))
		key := hex.EncodeToString(sum[:]) + "." + format
		f, ok := a.s.archives.get(key)
		if !ok {
			if err := a.s.archives.put(key, build); err != nil {
				return toStatus(err)
			}
			if f, ok = a.s.archives.get(key); !ok {
				return status.Error(codes.Unavailable, "archive evicted as it was built; retry")
			}
		}
		defer func() { _ = f.Close() }()
		if _, err := io.Copy(cw, f); err != nil {
			return toStatus(err)
		}
	}
	if err := cw.flush(); err != nil {
		return err
	}
	if first {
		return stream.Send(&gitv1.GetArchiveResponse{Header: r.header(), CommitId: commit, TreeId: e.GetId()})
	}
	return nil
}
