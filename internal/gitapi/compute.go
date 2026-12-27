package gitapi

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/failpoint"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Compute (M5.W1). A router sends a public API write here, to one current replica, which
// builds the write's objects in a scratch quarantine (work) and answers with the ref changes
// and a pack of exactly the objects it built. Nothing on the replica changes: the router
// sends the changes and the pack through the push path, whose Prepare indexes the pack on
// every replica of the write quorum (this one included) and checks it as strictly as a
// pushed pack.
//
// Expected old targets are checked here against the replica's refs at the pinned generation,
// so a stale write fails early, and again by the push path against PostgreSQL, which decides.

type computeServer struct {
	nodev1.UnimplementedComputeServiceServer
	s *Server
}

// maxChanges caps UpdateRefs.
const maxChanges = 1000

// packChunk is the size of the pack messages.
const packChunk = 256 << 10

// Compute implements nodev1.ComputeServiceServer.
func (c computeServer) Compute(st grpc.BidiStreamingServer[nodev1.ComputeRequest, nodev1.ComputeResponse]) error {
	m, err := st.Recv()
	if err != nil {
		return err
	}
	h := m.GetHeader()
	if h == nil || h.GetRepoId() <= 0 {
		return status.Error(codes.InvalidArgument, "the first message must be a header with a repo id")
	}
	begin := c.s.begin
	switch h.GetOp().(type) {
	case *nodev1.ComputeHeader_MirrorFetch, *nodev1.ComputeHeader_MirrorPush, *nodev1.ComputeHeader_ImportBundle:
		timeout := h.GetMirrorFetch().GetTimeout()
		if b := h.GetImportBundle(); b != nil {
			timeout = b.GetTimeout()
		}
		begin = func(ctx context.Context) (context.Context, func(), error) {
			return c.s.beginMirror(ctx, timeout.AsDuration())
		}
	}
	ctx, done, err := begin(st.Context())
	if err != nil {
		return err
	}
	defer done()
	r := &repo{id: transport.RepoID(h.GetRepoId()), format: "sha1", head: "refs/heads/main", org: h.GetOrgId(), signingMode: h.GetSigningMode(),
		signingFormat: h.GetSigningFormat()}
	if h.GetObjectFormat() == "sha256" {
		r.format = "sha256"
	}
	if strings.HasPrefix(h.GetHead(), "refs/") {
		r.head = h.GetHead()
	}
	op := &op{s: c.s, r: r, contents: &contents{st: st, limit: c.s.cfg.MaxFileBytes}, now: time.Now(),
		src: transport.RepoID(h.GetSourceRepoId()), srcGen: transport.Generation(h.GetSourceGeneration())}
	res, w, err := op.run(ctx, h)
	if w != nil {
		defer w.close()
	}
	if err != nil {
		return toStatus(err)
	}
	res.Generation = int64(r.gen)
	var ids []string
	if w != nil && len(res.GetConflicts()) == 0 && len(res.GetChanges()) > 0 {
		if ids, err = w.newObjects(); err != nil {
			return toStatus(err)
		}
	}
	res.HasPack = len(ids) > 0
	if err := failpoint.Inject(failpoint.WithScope(ctx, c.s.cfg.Scope), failpoint.NodeComputeAfterWrite); err != nil {
		// As a compute node lost mid-call looks: the router tries another (F36).
		return status.Error(codes.Unavailable, err.Error())
	}
	if err := st.Send(&nodev1.ComputeResponse{Msg: &nodev1.ComputeResponse_Result{Result: res}}); err != nil {
		return err
	}
	if !res.HasPack {
		return nil
	}
	cw := &chunkWriter{send: func(b []byte) error {
		return st.Send(&nodev1.ComputeResponse{Msg: &nodev1.ComputeResponse_Pack{Pack: b}})
	}}
	if err := w.pack(ctx, ids, cw); err != nil {
		return toStatus(err)
	}
	return toStatus(cw.flush())
}

// chunkWriter sends what's written in packChunk messages.
type chunkWriter struct {
	buf  []byte
	send func([]byte) error
}

func (w *chunkWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		k := min(packChunk-len(w.buf), len(p))
		w.buf = append(w.buf, p[:k]...)
		p = p[k:]
		if len(w.buf) == packChunk {
			if err := w.flush(); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}

func (w *chunkWriter) flush() error {
	if len(w.buf) == 0 {
		return nil
	}
	err := w.send(w.buf)
	w.buf = nil
	return err
}

// contents reads one file's content from the stream: FileContent messages up to last.
type contents struct {
	st interface {
		Recv() (*nodev1.ComputeRequest, error)
	}
	limit int64
	buf   []byte
	n     int64
	done  bool
}

// next starts the next file's content.
func (c *contents) next() io.Reader {
	c.buf, c.n, c.done = nil, 0, false
	return c
}

func (c *contents) Read(p []byte) (int, error) {
	for len(c.buf) == 0 {
		if c.done {
			return 0, io.EOF
		}
		m, err := c.st.Recv()
		if errors.Is(err, io.EOF) {
			return 0, invalid("the request ended before a file's content did")
		}
		if err != nil {
			return 0, err
		}
		fc := m.GetContent()
		if fc == nil {
			return 0, invalid("expected file content")
		}
		c.buf, c.done = fc.GetData(), fc.GetLast()
	}
	k := copy(p, c.buf)
	c.buf = c.buf[k:]
	if c.n += int64(k); c.n > c.limit {
		return 0, status.Errorf(codes.ResourceExhausted, "a file's content is over %d bytes", c.limit)
	}
	return k, nil
}

// op is one Compute call.
type op struct {
	s        *Server
	r        *repo
	w        *work
	contents *contents
	now      time.Time
	// src is the write's source repo in the fork network (M6.P1, M6.W1), at least at srcGen;
	// 0 is none.
	src    transport.RepoID
	srcGen transport.Generation
}

func (o *op) run(ctx context.Context, h *nodev1.ComputeHeader) (*nodev1.ComputeResult, *work, error) {
	var res *nodev1.ComputeResult
	var err error
	gen := transport.Generation(h.GetGeneration())
	switch x := h.GetOp().(type) {
	case *nodev1.ComputeHeader_UpdateRefs:
		res, err = o.updateRefs(ctx, gen, x.UpdateRefs.GetChanges())
	case *nodev1.ComputeHeader_ApplyPatch:
		res, err = o.applyPatch(ctx, gen, x.ApplyPatch)
	case *nodev1.ComputeHeader_CreateTag:
		res, err = o.createTag(ctx, gen, x.CreateTag)
	case *nodev1.ComputeHeader_CreateBranch:
		res, err = o.createBranch(ctx, gen, x.CreateBranch)
	case *nodev1.ComputeHeader_CommitFiles:
		res, err = o.commitFiles(ctx, gen, x.CommitFiles)
	case *nodev1.ComputeHeader_MergeBranch:
		res, err = o.mergeBranch(ctx, gen, x.MergeBranch)
	case *nodev1.ComputeHeader_CherryPick:
		res, err = o.pick(ctx, gen, x.CherryPick.GetBranch(), x.CherryPick.GetExpectedTarget(), x.CherryPick.GetStartPoint(),
			x.CherryPick.GetCommit(), false, nil, x.CherryPick.GetCommitter(), x.CherryPick.GetMessage())
	case *nodev1.ComputeHeader_Revert:
		res, err = o.pick(ctx, gen, x.Revert.GetBranch(), x.Revert.GetExpectedTarget(), x.Revert.GetStartPoint(),
			x.Revert.GetCommit(), true, x.Revert.GetAuthor(), x.Revert.GetCommitter(), x.Revert.GetMessage())
	case *nodev1.ComputeHeader_ResolveConflicts:
		res, err = o.resolveConflicts(ctx, gen, x.ResolveConflicts)
	case *nodev1.ComputeHeader_SpeculativeMerge:
		res, err = o.speculativeMerge(ctx, gen, x.SpeculativeMerge)
	case *nodev1.ComputeHeader_MirrorFetch:
		res, err = o.mirrorFetch(ctx, gen, x.MirrorFetch)
	case *nodev1.ComputeHeader_MirrorPush:
		res, err = o.mirrorPush(ctx, gen, x.MirrorPush)
	case *nodev1.ComputeHeader_ImportBundle:
		res, err = o.importBundle(ctx, gen, x.ImportBundle)
	default:
		err = invalid("no operation")
	}
	return res, o.w, err
}

// pin pins the repo at gen and, under the pin, reads the refs named and resolves revs to
// commits. Raw ids among revs must pass checkReachable after.
func (o *op) pin(ctx context.Context, gen transport.Generation, refs []string, revs []string) (map[string]string, []string, error) {
	tips := map[string]string{}
	var res resolved
	err := o.s.cfg.Repos.Pin(ctx, o.r.id, gen, func(dir string, g transport.Generation) error {
		o.r.dir, o.r.gen = dir, g
		var err error
		if tips, err = o.s.refTargets(ctx, o.r, refs); err != nil {
			return err
		}
		res, err = o.s.resolveCommits(ctx, o.r, revs, false)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	if err := o.s.checkReachable(ctx, o.r, res.raw); err != nil {
		return nil, nil, err
	}
	w, err := o.s.newWork(o.r)
	if err != nil {
		return nil, nil, err
	}
	o.w = w
	return tips, res.ids, nil
}

// refTargets reads refs' targets, without peeling; a missing ref is absent from the map.
func (s *Server) refTargets(ctx context.Context, r *repo, names []string) (map[string]string, error) {
	out := map[string]string{}
	if len(names) == 0 {
		return out, nil
	}
	var in strings.Builder
	for _, n := range names {
		in.WriteString(n + "\n")
	}
	b, err := s.run(ctx, r, in.String(), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for i := 0; sc.Scan() && i < len(names); i++ {
		oid, _, _ := strings.Cut(sc.Text(), " ")
		if isOID(oid) {
			out[names[i]] = oid
		}
	}
	return out, sc.Err()
}

// branchRef is a branch's full ref.
func branchRef(name string) (string, error) {
	if !strings.HasPrefix(name, "refs/") {
		name = "refs/heads/" + name
	}
	if !strings.HasPrefix(name, "refs/heads/") || !validRefName(name) {
		return "", invalid("bad branch %q", name)
	}
	return name, nil
}

func checkOID(r *repo, id, what string) error {
	if id != "" && (!isOID(id) || len(id) != len(r.zero())) {
		return invalid("%s %q is not a %s object id", what, id, r.format)
	}
	return nil
}

// expect checks a ref's current target against the expected one ("" for absent).
func expect(tips map[string]string, ref, want string) error {
	if got := tips[ref]; got != want {
		if want == "" {
			return aborted("%s exists (at %s)", ref, got)
		}
		if got == "" {
			return aborted("%s doesn't exist", ref)
		}
		return aborted("%s is at %s, not %s", ref, got, want)
	}
	return nil
}

// updateRefs checks a ref CAS: names, expected targets, and that every new target is a
// commit some ref reaches or an annotated tag a ref points at (F5).
func (o *op) updateRefs(ctx context.Context, gen transport.Generation, changes []*gitv1.RefChange) (*nodev1.ComputeResult, error) {
	if len(changes) == 0 || len(changes) > maxChanges {
		return nil, invalid("give 1 to %d changes", maxChanges)
	}
	seen := map[string]bool{}
	var names []string
	for _, c := range changes {
		switch {
		case !strings.HasPrefix(c.GetName(), "refs/") || !validRefName(c.GetName()):
			return nil, invalid("bad ref name %q", c.GetName())
		case seen[c.GetName()]:
			return nil, invalid("%s is changed twice", c.GetName())
		case c.GetOldTarget() == "" && c.GetNewTarget() == "":
			return nil, invalid("%s has neither an old nor a new target", c.GetName())
		}
		if err := errors.Join(checkOID(o.r, c.GetOldTarget(), "old_target"), checkOID(o.r, c.GetNewTarget(), "new_target")); err != nil {
			return nil, err
		}
		if s := transport.RepoID(c.GetSourceRepositoryId()); s != 0 && s != o.src {
			return nil, invalid("%s names source %d, which the router didn't check", c.GetName(), s)
		}
		seen[c.GetName()] = true
		names = append(names, c.GetName())
	}
	// Changes from a source repo are checked against it; the rest against this one.
	var local, sourced []*gitv1.RefChange
	for _, c := range changes {
		if c.GetSourceRepositoryId() != 0 {
			sourced = append(sourced, c)
		} else {
			local = append(local, c)
		}
	}
	var tips map[string]string
	var types map[string]string
	err := o.s.cfg.Repos.Pin(ctx, o.r.id, gen, func(dir string, g transport.Generation) error {
		o.r.dir, o.r.gen = dir, g
		var err error
		if tips, err = o.s.refTargets(ctx, o.r, names); err != nil {
			return err
		}
		types, err = o.s.objectTypes(ctx, o.r, local)
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(sourced) > 0 {
		if err := o.sourced(ctx, sourced); err != nil {
			return nil, err
		}
	}
	var commits []string
	for _, c := range changes {
		if err := expect(tips, c.GetName(), c.GetOldTarget()); err != nil {
			return nil, err
		}
		if c.GetSourceRepositoryId() != 0 {
			continue
		}
		switch id := c.GetNewTarget(); {
		case id == "":
		case types[id] == "commit":
			commits = append(commits, id)
		case types[id] == "tag":
			if err := o.s.tagReachable(ctx, o.r, id); err != nil {
				return nil, err
			}
		default:
			return nil, notFound("revision %s", id)
		}
	}
	if err := o.s.checkReachable(ctx, o.r, commits); err != nil {
		return nil, err
	}
	return &nodev1.ComputeResult{Changes: changes}, nil
}

// sourced checks changes whose targets come from src (M6.P1): each must be a commit src's
// refs reach. The write's pack then carries the objects they reach and this repo's refs
// don't, read through a quarantine with src's objects as a second alternate; Prepare checks
// that pack on every replica as it would a push's.
func (o *op) sourced(ctx context.Context, changes []*gitv1.RefChange) error {
	var types map[string]string
	sr, err := o.pinSource(ctx, func(sr *repo) error {
		var err error
		types, err = o.s.objectTypes(ctx, sr, changes)
		return err
	})
	if err != nil {
		return err
	}
	var ids []string
	for _, c := range changes {
		if types[c.GetNewTarget()] != "commit" {
			return notFound("revision %s in the source repository", c.GetNewTarget())
		}
		ids = append(ids, c.GetNewTarget())
	}
	if err := o.s.checkReachable(ctx, sr, ids); err != nil {
		return err
	}
	return o.borrow(ctx, sr, ids)
}

// sourceCommit resolves rev in the source repo, as reads resolve revisions, and borrows
// what it reaches.
func (o *op) sourceCommit(ctx context.Context, rev string) (string, error) {
	var res resolved
	sr, err := o.pinSource(ctx, func(sr *repo) error {
		var err error
		res, err = o.s.resolveCommits(ctx, sr, []string{rev}, false)
		return err
	})
	if err != nil {
		return "", err
	}
	if err := o.s.checkReachable(ctx, sr, res.raw); err != nil {
		return "", err
	}
	return res.ids[0], o.borrow(ctx, sr, res.ids)
}

// pinSource pins the source repo at srcGen and runs fn under the pin.
func (o *op) pinSource(ctx context.Context, fn func(sr *repo) error) (*repo, error) {
	if o.src == 0 {
		return nil, invalid("no source repository")
	}
	sr := &repo{id: o.src, format: o.r.format, head: o.r.head, org: o.r.org}
	err := o.s.cfg.Repos.Pin(ctx, o.src, o.srcGen, func(dir string, g transport.Generation) error {
		sr.dir, sr.gen = dir, g
		return fn(sr)
	})
	return sr, err
}

// borrow makes the source's objects readable in the work, through a second alternate, and
// has the write carry what ids reach and this repo's refs don't.
func (o *op) borrow(ctx context.Context, sr *repo, ids []string) error {
	if o.w == nil {
		w, err := o.s.newWork(o.r)
		if err != nil {
			return err
		}
		o.w = w
	}
	o.w.q.Alternates = append(o.w.q.Alternates, filepath.Join(sr.dir, "objects"))
	// Ids only: validated hex, so no --end-of-options, which rev-list would take for a rev.
	out, err := o.w.git(ctx, nil, false, append(append([]string{"rev-list", "--objects", "--no-object-names"}, ids...), "--not", "--glob=refs/*")...)
	if err != nil {
		return err
	}
	o.w.copied = append(o.w.copied, strings.Fields(string(out))...)
	return nil
}

// objectTypes reads the type of each change's new target.
func (s *Server) objectTypes(ctx context.Context, r *repo, changes []*gitv1.RefChange) (map[string]string, error) {
	var in strings.Builder
	for _, c := range changes {
		if c.GetNewTarget() != "" {
			in.WriteString(c.GetNewTarget() + "\n")
		}
	}
	out := map[string]string{}
	if in.Len() == 0 {
		return out, nil
	}
	b, err := s.run(ctx, r, in.String(), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		if id, typ, ok := strings.Cut(line, " "); ok && isOID(id) {
			out[id] = typ
		}
	}
	return out, nil
}

// tagReachable refuses an annotated tag no ref points at.
func (s *Server) tagReachable(ctx context.Context, r *repo, id string) error {
	out, err := s.run(ctx, r, "", "for-each-ref", "--count=1", "--format=%(refname)", "--points-at="+id)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return notFound("revision %s", id)
	}
	return nil
}

func (o *op) createBranch(ctx context.Context, gen transport.Generation, req *gitv1.CreateBranchFromCommitRequest) (*nodev1.ComputeResult, error) {
	ref, err := branchRef(req.GetBranch())
	if err != nil {
		return nil, err
	}
	tips, ids, err := o.pin(ctx, gen, []string{ref}, []string{req.GetStartPoint()})
	if err != nil {
		return nil, err
	}
	if err := expect(tips, ref, ""); err != nil {
		return nil, err
	}
	return &nodev1.ComputeResult{CommitId: ids[0], Changes: []*gitv1.RefChange{{Name: ref, NewTarget: ids[0]}}}, nil
}

// createTag writes an annotated tag object of a commit (M6.W1) and creates its ref. The
// result's commit_id is the target; the change's new target is the tag.
func (o *op) createTag(ctx context.Context, gen transport.Generation, req *gitv1.CreateTagRequest) (*nodev1.ComputeResult, error) {
	ref := req.GetName()
	if !strings.HasPrefix(ref, "refs/") {
		ref = "refs/tags/" + ref
	}
	name := strings.TrimPrefix(ref, "refs/tags/")
	if !strings.HasPrefix(ref, "refs/tags/") || name == "" || !validRefName(ref) {
		return nil, invalid("bad tag %q", req.GetName())
	}
	if bytes.IndexByte(req.GetMessage(), 0) >= 0 {
		return nil, invalid("the message has a NUL byte")
	}
	tagger, err := ident(req.GetTagger(), o.now)
	if err != nil {
		return nil, fmt.Errorf("tagger: %w", err)
	}
	tips, ids, err := o.pin(ctx, gen, []string{ref}, []string{req.GetTarget()})
	if err != nil {
		return nil, err
	}
	if err := expect(tips, ref, ""); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "object %s\ntype commit\ntag %s\ntagger %s\n\n", ids[0], name, tagger)
	b.Write(req.GetMessage())
	if m := req.GetMessage(); len(m) > 0 && m[len(m)-1] != '\n' {
		b.WriteByte('\n')
	}
	obj, err := o.w.signed(ctx, "tag", b.Bytes())
	if err != nil {
		return nil, err
	}
	// mktag checks the object as fsck would before writing it.
	id, err := o.w.oid(ctx, bytes.NewReader(obj), false, "mktag")
	if err != nil {
		return nil, err
	}
	return &nodev1.ComputeResult{CommitId: ids[0], Changes: []*gitv1.RefChange{{Name: ref, NewTarget: id}}}, nil
}

// base is where a branch write starts: the branch's tip, which must be expected; or, when
// expected is empty, a new branch at startPoint (a revision; empty for a root commit when
// allowRoot).
func (o *op) base(ctx context.Context, gen transport.Generation, branch, expected, startPoint string, allowRoot bool, revs ...string) (ref, tip string, ids []string, err error) {
	if ref, err = branchRef(branch); err != nil {
		return "", "", nil, err
	}
	if err := checkOID(o.r, expected, "expected_target"); err != nil {
		return "", "", nil, err
	}
	all := revs
	if expected == "" && startPoint != "" {
		all = append(append([]string(nil), revs...), startPoint)
	} else if expected == "" && !allowRoot {
		return "", "", nil, invalid("give expected_target, or start_point for a new branch")
	}
	tips, resolvedIDs, err := o.pin(ctx, gen, []string{ref}, all)
	if err != nil {
		return "", "", nil, err
	}
	if err := expect(tips, ref, expected); err != nil {
		return "", "", nil, err
	}
	tip = expected
	if expected == "" && startPoint != "" {
		tip = resolvedIDs[len(resolvedIDs)-1]
	}
	if tip != "" {
		if err := o.isCommit(ctx, tip); err != nil {
			return "", "", nil, err
		}
	}
	return ref, tip, resolvedIDs[:len(revs)], nil
}

func (o *op) isCommit(ctx context.Context, id string) error {
	out, err := o.w.git(ctx, nil, false, "cat-file", "-t", id)
	if err != nil || strings.TrimSpace(string(out)) != "commit" {
		return precondition("the branch's tip %s is not a commit", id)
	}
	return nil
}

func change(ref, old, commit string) []*gitv1.RefChange {
	return []*gitv1.RefChange{{Name: ref, OldTarget: old, NewTarget: commit}}
}

func (o *op) idents(author, committer *gitv1.Signature) (a, c string, err error) {
	if c, err = ident(committer, o.now); err != nil {
		return "", "", fmt.Errorf("committer: %w", err)
	}
	if author == nil {
		return c, c, nil
	}
	if a, err = ident(author, o.now); err != nil {
		return "", "", fmt.Errorf("author: %w", err)
	}
	return a, c, nil
}

func (o *op) mergeBranch(ctx context.Context, gen transport.Generation, req *gitv1.MergeBranchRequest) (*nodev1.ComputeResult, error) {
	if req.GetExpectedTarget() == "" {
		return nil, invalid("expected_target is required")
	}
	var revs []string
	if o.src == 0 {
		revs = []string{req.GetSource()}
	}
	if req.GetUpstream() != "" {
		if req.GetMethod() != gitv1.MergeMethod_MERGE_METHOD_REBASE_ONTO_SOURCE {
			return nil, invalid("upstream is only for REBASE_ONTO_SOURCE")
		}
		revs = append(revs, req.GetUpstream()) // in the target's repo
	}
	ref, tip, ids, err := o.base(ctx, gen, req.GetTargetBranch(), req.GetExpectedTarget(), "", false, revs...)
	if err != nil {
		return nil, err
	}
	var upstream []string
	if req.GetUpstream() != "" {
		upstream = []string{ids[len(ids)-1]}
	}
	var src string
	if o.src == 0 {
		src = ids[0]
	} else if src, err = o.sourceCommit(ctx, req.GetSource()); err != nil {
		return nil, err
	}
	upToDate, err := o.ancestor(ctx, src, tip)
	if err != nil {
		return nil, err
	}
	if upToDate {
		return &nodev1.ComputeResult{CommitId: tip}, nil // nothing to merge
	}
	method := req.GetMethod()
	if method == gitv1.MergeMethod_MERGE_METHOD_FAST_FORWARD {
		ff, err := o.ancestor(ctx, tip, src)
		if err != nil {
			return nil, err
		}
		if !ff {
			return nil, precondition("%s is not a fast-forward of %s", req.GetSource(), ref)
		}
		return &nodev1.ComputeResult{CommitId: src, Changes: change(ref, tip, src)}, nil
	}
	author, committer, err := o.idents(req.GetAuthor(), req.GetCommitter())
	if err != nil {
		return nil, err
	}
	switch method {
	case gitv1.MergeMethod_MERGE_METHOD_REBASE:
		return o.rebase(ctx, ref, tip, tip, src, committer, req.GetMessage())
	case gitv1.MergeMethod_MERGE_METHOD_REBASE_ONTO_SOURCE:
		return o.rebase(ctx, ref, tip, src, tip, committer, nil, upstream...)
	case gitv1.MergeMethod_MERGE_METHOD_REBASE_MERGE:
		cur, conflicts, _, err := o.replay(ctx, tip, src, committer, maxRebase)
		if err != nil || len(conflicts) > 0 {
			return &nodev1.ComputeResult{Conflicts: conflicts}, err
		}
		tree, err := o.w.treeOf(ctx, cur)
		if err != nil {
			return nil, err
		}
		msg := req.GetMessage()
		if len(msg) == 0 {
			msg = fmt.Appendf(nil, "Merge %s into %s\n", req.GetSource(), strings.TrimPrefix(ref, "refs/heads/"))
		}
		id, err := o.w.commit(ctx, tree, []string{tip, cur}, author, committer, msg)
		if err != nil {
			return nil, err
		}
		return &nodev1.ComputeResult{CommitId: id, Changes: change(ref, tip, id)}, nil
	}
	m, err := o.w.mergeTree(ctx, "", tip, src)
	if err != nil {
		return nil, err
	}
	if len(m.conflicts) > 0 {
		return &nodev1.ComputeResult{Conflicts: m.conflicts}, nil
	}
	msg := req.GetMessage()
	parents := []string{tip, src}
	switch method {
	case gitv1.MergeMethod_MERGE_METHOD_SQUASH:
		parents = parents[:1]
		if len(msg) == 0 {
			msg = fmt.Appendf(nil, "Squashed %s into %s\n", req.GetSource(), strings.TrimPrefix(ref, "refs/heads/"))
		}
	case gitv1.MergeMethod_MERGE_METHOD_UNSPECIFIED, gitv1.MergeMethod_MERGE_METHOD_MERGE:
		if len(msg) == 0 {
			msg = fmt.Appendf(nil, "Merge %s into %s\n", req.GetSource(), strings.TrimPrefix(ref, "refs/heads/"))
		}
	default:
		return nil, invalid("unknown merge method %v", method)
	}
	id, err := o.w.commit(ctx, m.tree, parents, author, committer, msg)
	if err != nil {
		return nil, err
	}
	return &nodev1.ComputeResult{CommitId: id, Changes: change(ref, tip, id)}, nil
}

// ancestor reports whether a is an ancestor of b (or equal).
func (o *op) ancestor(ctx context.Context, a, b string) (bool, error) {
	_, err := o.w.git(ctx, nil, false, "merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	if strings.Contains(err.Error(), "exit 1:") {
		return false, nil
	}
	return false, err
}

// maxRebase caps the commits a rebase replays.
const maxRebase = 1000

// rebase replays from's commits that onto lacks onto onto, one merge-tree each, keeping each
// commit's author and message (msg, when set, replaces the last one's), and moves ref from
// tip to the result.
func (o *op) rebase(ctx context.Context, ref, tip, onto, from, committer string, msg []byte, exclude ...string) (*nodev1.ComputeResult, error) {
	cur, conflicts, n, err := o.replay(ctx, onto, from, committer, maxRebase, exclude...)
	if err != nil {
		return nil, err
	}
	if len(conflicts) > 0 {
		return &nodev1.ComputeResult{Conflicts: conflicts}, nil
	}
	if len(msg) > 0 && n > 0 {
		c, err := o.w.readCommit(ctx, cur)
		if err != nil {
			return nil, err
		}
		if cur, err = o.w.commit(ctx, c.tree, c.parents, c.author, committer, msg); err != nil {
			return nil, err
		}
	}
	if cur == tip {
		return &nodev1.ComputeResult{CommitId: tip}, nil
	}
	return &nodev1.ComputeResult{CommitId: cur, Changes: change(ref, tip, cur)}, nil
}

// replay replays src's commits that onto lacks (and exclude, when given, lacks too), oldest
// first, onto onto, and returns the new tip and how many commits it replayed. More than budget commits, a merge commit or a root
// commit is a precondition failure; a conflict stops it with the conflicts.
func (o *op) replay(ctx context.Context, onto, src, committer string, budget int, exclude ...string) (string, []*gitv1.Conflict, int, error) {
	args := []string{"rev-list", "--reverse", "--topo-order", "--parents", fmt.Sprintf("--max-count=%d", budget+1), src, "^" + onto}
	for _, x := range exclude {
		args = append(args, "^"+x)
	}
	out, err := o.w.git(ctx, nil, false, args...)
	if err != nil {
		return "", nil, 0, err
	}
	lines := strings.Fields(strings.ReplaceAll(strings.TrimSpace(string(out)), " ", ","))
	if len(lines) > budget {
		return "", nil, 0, precondition("rebase replays at most %d commits", budget)
	}
	cur := onto
	for _, l := range lines {
		ids := strings.Split(l, ",")
		if len(ids) != 2 {
			return "", nil, 0, precondition("commit %s is a merge or a root commit; rebase can't replay it", ids[0])
		}
		c, err := o.w.readCommit(ctx, ids[0])
		if err != nil {
			return "", nil, 0, err
		}
		m, err := o.w.mergeTree(ctx, ids[1], cur, ids[0])
		if err != nil {
			return "", nil, 0, err
		}
		if len(m.conflicts) > 0 {
			return "", m.conflicts, 0, nil
		}
		if cur, err = o.w.commit(ctx, m.tree, []string{cur}, c.author, committer, c.msg); err != nil {
			return "", nil, 0, err
		}
	}
	return cur, nil, len(lines), nil
}

// pick is cherry-pick (revert false) or revert of commit onto branch.
func (o *op) pick(ctx context.Context, gen transport.Generation, branch, expected, startPoint, commit string, revert bool,
	author, committer *gitv1.Signature, msg []byte,
) (*nodev1.ComputeResult, error) {
	ref, tip, ids, err := o.base(ctx, gen, branch, expected, startPoint, false, commit)
	if err != nil {
		return nil, err
	}
	c, err := o.w.readCommit(ctx, ids[0])
	if err != nil {
		return nil, err
	}
	if len(c.parents) != 1 {
		return nil, precondition("%s has %d parents; only a commit with one can be picked or reverted", ids[0], len(c.parents))
	}
	a, cm, err := o.idents(author, committer)
	if err != nil {
		return nil, err
	}
	base, theirs := c.parents[0], ids[0]
	if revert {
		base, theirs = ids[0], c.parents[0]
		if len(msg) == 0 {
			msg = fmt.Appendf(nil, "Revert %q\n\nThis reverts commit %s.\n", string(subject(c.msg)), ids[0])
		}
	} else {
		a = c.author
		if len(msg) == 0 {
			msg = c.msg
		}
	}
	m, err := o.w.mergeTree(ctx, base, tip, theirs)
	if err != nil {
		return nil, err
	}
	if len(m.conflicts) > 0 {
		return &nodev1.ComputeResult{Conflicts: m.conflicts}, nil
	}
	tipTree, err := o.w.treeOf(ctx, tip)
	if err != nil {
		return nil, err
	}
	if m.tree == tipTree {
		return nil, precondition("the change is already on %s", ref)
	}
	id, err := o.w.commit(ctx, m.tree, []string{tip}, a, cm, msg)
	if err != nil {
		return nil, err
	}
	return &nodev1.ComputeResult{CommitId: id, Changes: change(ref, expected, id)}, nil
}
