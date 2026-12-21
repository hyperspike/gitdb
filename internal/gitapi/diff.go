package gitapi

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"golang.org/x/sync/errgroup"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
)

type diffServer struct {
	gitv1.UnimplementedDiffServiceServer
	s *Server
}

// diffRange is a resolved base and head.
type diffRange struct {
	r          *repo
	base, head string
}

// commitRange resolves a commit against its first parent, or the empty tree for a root.
func (s *Server) commitRange(ctx context.Context, h *gitv1.ReadHeader, rev string) (diffRange, error) {
	r, ids, err := s.commits(ctx, h, []string{rev}, false)
	if err != nil {
		return diffRange{}, err
	}
	cs, err := s.readCommits(ctx, r, ids)
	if err != nil || len(cs) != 1 {
		return diffRange{}, toStatus(errors.Join(err, notFound("commit %q", rev)))
	}
	base := r.emptyTree()
	if p := cs[0].GetParentIds(); len(p) > 0 {
		base = p[0]
	}
	return diffRange{r: r, base: base, head: ids[0]}, nil
}

// compareRange resolves base and head; with mergeBase the base is their merge base.
func (s *Server) compareRange(ctx context.Context, h *gitv1.ReadHeader, base, head string, mergeBase bool) (diffRange, error) {
	r, ids, err := s.commits(ctx, h, []string{base, head}, false)
	if err != nil {
		return diffRange{}, err
	}
	d := diffRange{r: r, base: ids[0], head: ids[1]}
	if mergeBase {
		mb, err := s.mergeBase(ctx, r, ids[0], ids[1])
		if err != nil {
			return diffRange{}, toStatus(err)
		}
		if mb == "" {
			return diffRange{}, status.Error(codes.FailedPrecondition, "base and head share no history")
		}
		d.base = mb
	}
	return d, nil
}

func diffOpts(o *gitv1.DiffOptions) ([]string, error) {
	if err := checkPaths(o.GetPaths()); err != nil {
		return nil, err
	}
	var args []string
	switch o.GetIgnoreWhitespace() {
	case "":
	case "all":
		args = append(args, "-w")
	case "change":
		args = append(args, "-b")
	case "eol":
		args = append(args, "--ignore-space-at-eol")
	default:
		return nil, invalid(`ignore_whitespace must be "", "all", "change" or "eol"`)
	}
	return args, nil
}

func pathArgs(o *gitv1.DiffOptions) []string {
	args := []string{"--"}
	for _, p := range o.GetPaths() {
		args = append(args, string(p))
	}
	return args
}

func fileStatus(s byte) gitv1.FileStatus {
	switch s {
	case 'A':
		return gitv1.FileStatus_FILE_STATUS_ADDED
	case 'D':
		return gitv1.FileStatus_FILE_STATUS_DELETED
	case 'M':
		return gitv1.FileStatus_FILE_STATUS_MODIFIED
	case 'R':
		return gitv1.FileStatus_FILE_STATUS_RENAMED
	case 'C':
		return gitv1.FileStatus_FILE_STATUS_COPIED
	case 'T':
		return gitv1.FileStatus_FILE_STATUS_TYPE_CHANGED
	}
	return gitv1.FileStatus_FILE_STATUS_UNSPECIFIED
}

// diffFiles runs diff-tree --raw --numstat and returns the changed files with their stats.
func (s *Server) diffFiles(ctx context.Context, d diffRange, o *gitv1.DiffOptions) ([]*gitv1.FileDiff, error) {
	return s.diffFilesStat(ctx, d, o, true)
}

// diffFilesStat is diffFiles, without the line counts (numstat reads every changed blob)
// unless numstat.
func (s *Server) diffFilesStat(ctx context.Context, d diffRange, o *gitv1.DiffOptions, numstat bool) ([]*gitv1.FileDiff, error) {
	extra, err := diffOpts(o)
	if err != nil {
		return nil, err
	}
	args := []string{"--literal-pathspecs", "diff-tree", "-r", "-z", "-M", "--raw", "--no-ext-diff"}
	if numstat {
		args = append(args, "--numstat")
	}
	args = append(append(append(args, extra...), "--end-of-options", d.base, d.head), pathArgs(o)...)
	out, err := s.run(ctx, d.r, "", args...)
	if err != nil {
		return nil, err
	}
	return parseRawNumstat(out, numstat)
}

// parseRawNumstat parses diff-tree -z --raw --numstat: every raw record, then every numstat
// record, in the same order. Without numstat there are only raw records.
func parseRawNumstat(out []byte, numstat bool) ([]*gitv1.FileDiff, error) {
	fields := bytes.Split(out, []byte{0})
	bad := errors.New("gitapi: diff-tree: unexpected output")
	var files []*gitv1.FileDiff
	i := 0
	for i < len(fields) && len(fields[i]) > 0 && fields[i][0] == ':' {
		f := strings.Fields(string(fields[i][1:]))
		if len(f) != 5 || len(f[4]) == 0 || i+1 >= len(fields) {
			return nil, bad
		}
		fd := &gitv1.FileDiff{
			Status: fileStatus(f[4][0]), OldMode: entryMode(f[0]), NewMode: entryMode(f[1]), OldId: f[2], NewId: f[3],
			OldPath: fields[i+1], NewPath: fields[i+1],
		}
		i += 2
		if c := f[4][0]; c == 'R' || c == 'C' {
			if i >= len(fields) {
				return nil, bad
			}
			fd.NewPath = fields[i]
			fd.Similarity = int32(atoi(f[4][1:])) // #nosec G115 -- 0..100
			i++
		}
		switch fd.GetStatus() {
		case gitv1.FileStatus_FILE_STATUS_ADDED:
			fd.OldPath, fd.OldId, fd.OldMode = nil, "", gitv1.EntryMode_ENTRY_MODE_UNSPECIFIED
		case gitv1.FileStatus_FILE_STATUS_DELETED:
			fd.NewPath, fd.NewId, fd.NewMode = nil, "", gitv1.EntryMode_ENTRY_MODE_UNSPECIFIED
		}
		files = append(files, fd)
	}
	if !numstat {
		return files, nil
	}
	for _, fd := range files {
		if i >= len(fields) {
			return nil, bad
		}
		f := bytes.SplitN(fields[i], []byte("\t"), 3)
		if len(f) != 3 {
			return nil, bad
		}
		i++
		if len(f[2]) == 0 { // a rename: the two paths follow as fields of their own
			i += 2
		}
		if string(f[0]) == "-" {
			fd.Binary = true
			continue
		}
		fd.Additions, fd.Deletions = int32(atoi(string(f[0]))), int32(atoi(string(f[1]))) // #nosec G115 -- line counts
	}
	return files, nil
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// patches streams diff-tree -p and calls each with the patch of the next file (from its first
// "@@" on), in raw order, until each returns false. A type change is two sections in git's
// patch and one file in its raw output, so its sections are joined.
func (s *Server) patches(ctx context.Context, d diffRange, o *gitv1.DiffOptions, files []*gitv1.FileDiff, each func(i int, patch []byte, truncated bool) bool) error {
	extra, err := diffOpts(o)
	if err != nil {
		return err
	}
	ctxLines := o.GetContextLines()
	if ctxLines <= 0 {
		ctxLines = 3
	}
	maxPatch := o.GetMaxPatchBytes()
	if maxPatch <= 0 {
		maxPatch = 512 << 10
	}
	args := append([]string{"--literal-pathspecs", "diff-tree", "-r", "-p", "-M", "--no-color", "--no-ext-diff", "--full-index", "-U" + strconv.Itoa(int(ctxLines))}, extra...)
	args = append(append(args, "--end-of-options", d.base, d.head), pathArgs(o)...)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	go func() {
		err := s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: d.r.dir, Class: gitexec.Read, Args: args, Stdout: pw})
		_ = pw.CloseWithError(err)
		errc <- err
	}()
	br := bufio.NewReaderSize(pr, 64<<10)
	file, sections := -1, 0
	var patch []byte
	inHunks, truncated, stopped := false, false, false
	emit := func() bool {
		if file < 0 {
			return true
		}
		ok := each(file, patch, truncated)
		patch, inHunks, truncated = nil, false, false
		return ok
	}
	for !stopped {
		line, rerr := br.ReadSlice('\n')
		if errors.Is(rerr, bufio.ErrBufferFull) {
			// A very long line: keep reading it whole.
			full := append([]byte(nil), line...)
			for errors.Is(rerr, bufio.ErrBufferFull) {
				line, rerr = br.ReadSlice('\n')
				full = append(full, line...)
			}
			line = full
		}
		if len(line) > 0 {
			if bytes.HasPrefix(line, []byte("diff --git ")) {
				sections++
				joined := file >= 0 && files[file].GetStatus() == gitv1.FileStatus_FILE_STATUS_TYPE_CHANGED && sections == 2
				if !joined {
					if !emit() {
						stopped = true
						break
					}
					file++
					sections = 1
					if file >= len(files) {
						break
					}
				}
				inHunks = false
			} else if bytes.HasPrefix(line, []byte("@@")) {
				inHunks = true
			}
			if inHunks && !truncated {
				if int64(len(patch)+len(line)) > maxPatch {
					truncated, patch = true, nil
				} else {
					patch = append(patch, line...)
				}
			}
		}
		if rerr != nil {
			break
		}
	}
	if !stopped && file < len(files) {
		emit()
	}
	cancel()
	_ = pr.Close()
	err = <-errc
	if stopped || err == nil || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// streamDiff sends files in batches: patches for the first max_files, stats after that.
func (s *Server) streamDiff(ctx context.Context, d diffRange, o *gitv1.DiffOptions, send func(first bool, files []*gitv1.FileDiff, truncated bool) error) error {
	files, err := s.diffFiles(ctx, d, o)
	if err != nil {
		return toStatus(err)
	}
	maxFiles := int(o.GetMaxFiles())
	if maxFiles <= 0 {
		maxFiles = 1000
	}
	first := true
	var batch []*gitv1.FileDiff
	var size int
	var sendErr error
	flush := func() bool {
		if len(batch) == 0 && !first {
			return true
		}
		sendErr = send(first, batch, false)
		first, batch, size = false, nil, 0
		return sendErr == nil
	}
	n := min(maxFiles, len(files))
	if n > 0 {
		err = s.patches(ctx, d, o, files[:n], func(i int, patch []byte, cut bool) bool {
			f := files[i]
			if !f.GetBinary() {
				f.Patch, f.PatchTruncated = patch, cut
			}
			batch = append(batch, f)
			size += len(patch)
			if len(batch) >= 100 || size >= 1<<20 {
				return flush()
			}
			return true
		})
		if sendErr != nil {
			return sendErr
		}
		if err != nil {
			return toStatus(err)
		}
	}
	batch = append(batch, files[n:]...)
	if !flush() {
		return sendErr
	}
	if len(files) > n {
		return send(false, nil, true)
	}
	return nil
}

func (ds diffServer) CommitDiff(req *gitv1.CommitDiffRequest, stream grpc.ServerStreamingServer[gitv1.CommitDiffResponse]) error {
	ctx, done, err := ds.s.begin(stream.Context())
	if err != nil {
		return err
	}
	defer done()
	d, err := ds.s.commitRange(ctx, req.GetHeader(), req.GetRevision())
	if err != nil {
		return err
	}
	return ds.s.streamDiff(ctx, d, req.GetOptions(), func(first bool, files []*gitv1.FileDiff, truncated bool) error {
		m := &gitv1.CommitDiffResponse{Files: files, FilesTruncated: truncated}
		if first {
			m.Header, m.BaseId, m.HeadId = d.r.header(), d.base, d.head
		}
		return stream.Send(m)
	})
}

func (ds diffServer) CompareDiff(req *gitv1.CompareDiffRequest, stream grpc.ServerStreamingServer[gitv1.CompareDiffResponse]) error {
	ctx, done, err := ds.s.begin(stream.Context())
	if err != nil {
		return err
	}
	defer done()
	d, err := ds.s.compareRange(ctx, req.GetHeader(), req.GetBase(), req.GetHead(), req.GetMergeBase())
	if err != nil {
		return err
	}
	return ds.s.streamDiff(ctx, d, req.GetOptions(), func(first bool, files []*gitv1.FileDiff, truncated bool) error {
		m := &gitv1.CompareDiffResponse{Files: files, FilesTruncated: truncated}
		if first {
			m.Header, m.BaseId, m.HeadId = d.r.header(), d.base, d.head
		}
		return stream.Send(m)
	})
}

func fileStats(files []*gitv1.FileDiff) ([]*gitv1.FileStat, int64, int64) {
	out := make([]*gitv1.FileStat, len(files))
	var add, del int64
	for i, f := range files {
		out[i] = &gitv1.FileStat{Status: f.GetStatus(), OldPath: f.GetOldPath(), NewPath: f.GetNewPath(),
			Additions: f.GetAdditions(), Deletions: f.GetDeletions(), Binary: f.GetBinary()}
		add += int64(f.GetAdditions())
		del += int64(f.GetDeletions())
	}
	return out, add, del
}

func (ds diffServer) DiffStats(ctx context.Context, req *gitv1.DiffStatsRequest) (*gitv1.DiffStatsResponse, error) {
	ctx, done, err := ds.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	d, err := ds.s.compareRange(ctx, req.GetHeader(), req.GetBase(), req.GetHead(), req.GetMergeBase())
	if err != nil {
		return nil, err
	}
	files, err := ds.s.diffFiles(ctx, d, req.GetOptions())
	if err != nil {
		return nil, toStatus(err)
	}
	stats, add, del := fileStats(files)
	return &gitv1.DiffStatsResponse{Header: d.r.header(), BaseId: d.base, HeadId: d.head, Files: stats, Additions: add, Deletions: del}, nil
}

func (ds diffServer) FileList(ctx context.Context, req *gitv1.FileListRequest) (*gitv1.FileListResponse, error) {
	ctx, done, err := ds.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	d, err := ds.s.compareRange(ctx, req.GetHeader(), req.GetBase(), req.GetHead(), req.GetMergeBase())
	if err != nil {
		return nil, err
	}
	files, err := ds.s.diffFilesStat(ctx, d, req.GetOptions(), !req.GetPathsOnly())
	if err != nil {
		return nil, toStatus(err)
	}
	stats, _, _ := fileStats(files)
	return &gitv1.FileListResponse{Header: d.r.header(), BaseId: d.base, HeadId: d.head, Files: stats}, nil
}

func (ds diffServer) RawPatch(req *gitv1.RawPatchRequest, stream grpc.ServerStreamingServer[gitv1.RawPatchResponse]) error {
	ctx, done, err := ds.s.begin(stream.Context())
	if err != nil {
		return err
	}
	defer done()
	var d diffRange
	if req.GetBase() == "" {
		d, err = ds.s.commitRange(ctx, req.GetHeader(), req.GetHead())
	} else {
		d, err = ds.s.compareRange(ctx, req.GetHeader(), req.GetBase(), req.GetHead(), false)
	}
	if err != nil {
		return err
	}
	args := []string{"format-patch", "--stdout", "--no-color", "--no-signature", "--full-index", "--binary"}
	if d.base == d.r.emptyTree() {
		args = append(args, "--root", "-1", "--end-of-options", d.head)
	} else {
		args = append(args, "--end-of-options", d.base+".."+d.head)
	}
	first := true
	w := writerFunc(func(p []byte) error {
		m := &gitv1.RawPatchResponse{Data: p}
		if first {
			m.Header, first = d.r.header(), false
		}
		return stream.Send(m)
	})
	cw := &chunker{w: w}
	if err := ds.s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: d.r.dir, Class: gitexec.Read, Args: args, Stdout: cw}); err != nil {
		return toStatus(err)
	}
	if err := cw.flush(); err != nil {
		return err
	}
	if first {
		return stream.Send(&gitv1.RawPatchResponse{Header: d.r.header()})
	}
	return nil
}

// writerFunc sends one chunk.
type writerFunc func([]byte) error

// chunker collects writes into chunkSize messages.
type chunker struct {
	w   writerFunc
	buf []byte
}

func (c *chunker) Write(p []byte) (int, error) {
	c.buf = append(c.buf, p...)
	for len(c.buf) >= chunkSize {
		if err := c.w(c.buf[:chunkSize]); err != nil {
			return 0, err
		}
		c.buf = append(c.buf[:0:0], c.buf[chunkSize:]...)
	}
	return len(p), nil
}

func (c *chunker) flush() error {
	if len(c.buf) == 0 {
		return nil
	}
	err := c.w(c.buf)
	c.buf = nil
	return err
}

// maxPatchIDCommits caps PatchIDRequest.per_commit.
const maxPatchIDCommits = 1000

// PatchID implements gitv1.DiffServiceServer.
func (ds diffServer) PatchID(ctx context.Context, req *gitv1.PatchIDRequest) (*gitv1.PatchIDResponse, error) {
	ctx, done, err := ds.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	d, err := ds.s.compareRange(ctx, req.GetHeader(), req.GetBase(), req.GetHead(), req.GetMergeBase())
	if err != nil {
		return nil, err
	}
	resp := &gitv1.PatchIDResponse{Header: d.r.header(), BaseId: d.base, HeadId: d.head}
	ids, err := ds.s.patchIDs(ctx, d.r, "diff-tree", "-p", "--no-color", "--full-index", "--binary", "--end-of-options", d.base, d.head)
	if err != nil {
		return nil, toStatus(err)
	}
	if len(ids) > 0 {
		resp.PatchId = ids[0][0]
	}
	if !req.GetPerCommit() {
		return resp, nil
	}
	// Each commit's own patch, in base..head order, oldest first; patch-id names the commit
	// from the "commit <id>" line before each patch.
	out, err := ds.s.run(ctx, d.r, "", "rev-list", "--no-merges", "--reverse", "--max-count="+strconv.Itoa(maxPatchIDCommits+1),
		"--end-of-options", d.base+".."+d.head)
	if err != nil {
		return nil, toStatus(err)
	}
	commits := strings.Fields(string(out))
	if len(commits) > maxPatchIDCommits {
		commits, resp.Truncated = commits[:maxPatchIDCommits], true
	}
	if len(commits) == 0 {
		return resp, nil
	}
	pairs, err := ds.s.patchIDsOf(ctx, d.r, commits)
	if err != nil {
		return nil, toStatus(err)
	}
	for _, c := range commits {
		resp.Commits = append(resp.Commits, &gitv1.CommitPatchID{CommitId: c, PatchId: pairs[c]})
	}
	return resp, nil
}

// patchIDs pipes git's output for args into git patch-id --stable and returns its pairs.
func (s *Server) patchIDs(ctx context.Context, r *repo, args ...string) ([][2]string, error) {
	pr, pw := io.Pipe()
	var out bytes.Buffer
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		err := s.cfg.Git.Run(gctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Args: args, Stdout: pw})
		_ = pw.CloseWithError(err) // always nil
		return err
	})
	g.Go(func() error {
		err := s.cfg.Git.Run(gctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Args: []string{"patch-id", "--stable"}, Stdin: pr, Stdout: &out})
		_ = pr.CloseWithError(err) // always nil
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	var pairs [][2]string
	for line := range strings.SplitSeq(out.String(), "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			pairs = append(pairs, [2]string{f[0], f[1]})
		}
	}
	return pairs, nil
}

// patchIDsOf is each commit's patch id against its first parent, by commit id; a commit that
// changes nothing has none.
func (s *Server) patchIDsOf(ctx context.Context, r *repo, commits []string) (map[string]string, error) {
	args := []string{"diff-tree", "--stdin", "-p", "--no-color", "--full-index", "--binary", "--root"}
	pr, pw := io.Pipe()
	var out bytes.Buffer
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		err := s.cfg.Git.Run(gctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Args: args,
			Stdin: strings.NewReader(strings.Join(commits, "\n") + "\n"), Stdout: pw})
		_ = pw.CloseWithError(err) // always nil
		return err
	})
	g.Go(func() error {
		err := s.cfg.Git.Run(gctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Args: []string{"patch-id", "--stable"}, Stdin: pr, Stdout: &out})
		_ = pr.CloseWithError(err) // always nil
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	m := map[string]string{}
	for line := range strings.SplitSeq(out.String(), "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			m[f[1]] = f[0]
		}
	}
	return m, nil
}
