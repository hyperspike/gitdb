package router

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/authzprovider"
	"github.com/hyperspike/gitdb/internal/failpoint"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/pktline"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Public API writes (M5.W1–W4). A write is a second way into the push path, not a commit
// protocol of its own:
//
//  1. The router authenticates the caller and authorizes write (admin for SetHead).
//  2. One current replica, the compute node, builds the write's objects in a scratch
//     quarantine (gitapi.Compute) and answers with the ref changes and a pack of the new
//     objects. Nothing on it changes.
//  3. The router runs push() with those changes and that pack as an atomic push, via "api":
//     admission against PostgreSQL's refs, Prepare on the write quorum (the pack streams
//     from the compute node through the tee), RunHooks (ref rules, the force-push check,
//     the secret scan, PolicyHook, which sees via=api), Promote, the CAS and Apply. So an
//     API write is exactly as durable and as linearizable as a push, and passes the same
//     checks.
//
// Each write names the expected old target of each ref it changes; a mismatch is ABORTED.
// A retry after an unknown outcome either commits or fails on its old targets; with an
// idempotency key, a failure caused by the retry's own earlier commit answers with that
// commit's generation and already_applied.

const maxIdempotencyKey = 128

// apiWriteOpen authenticates and authorizes a write: need on the repo, a hot and writable
// repo, and a valid key. The role is the caller's, for ref rules.
func (r *Router) apiWriteOpen(ctx context.Context, h *gitv1.WriteHeader, need auth.Role) (context.Context, Repo, *auth.Principal, auth.Role, error) {
	ctx, p, err := r.apiAuthenticate(ctx)
	if err != nil {
		return ctx, Repo{}, nil, 0, err
	}
	if p == nil {
		return ctx, Repo{}, nil, 0, status.Error(codes.Unauthenticated, "credentials required")
	}
	if h == nil {
		return ctx, Repo{}, nil, 0, status.Error(codes.InvalidArgument, "header.repository is required")
	}
	if len(h.GetIdempotencyKey()) > maxIdempotencyKey {
		return ctx, Repo{}, nil, 0, status.Errorf(codes.InvalidArgument, "idempotency_key is over %d bytes", maxIdempotencyKey)
	}
	if pr := h.GetPullRequest(); pr != nil {
		switch {
		case p.ActingFor == 0:
			return ctx, Repo{}, nil, 0, status.Error(codes.PermissionDenied, "pull_request: only a service acting for a user may say a write merges a pull request")
		case pr.GetNumber() <= 0:
			return ctx, Repo{}, nil, 0, status.Error(codes.InvalidArgument, "pull_request.number is required")
		case !oidOrEmpty(pr.GetHeadOid()) || !oidOrEmpty(pr.GetBaseOid()):
			return ctx, Repo{}, nil, 0, status.Error(codes.InvalidArgument, "pull_request: head_oid and base_oid are hex object ids")
		}
	}
	ctx, repo, role, err := r.apiRepoRole(ctx, p, h.GetRepository(), need)
	if err != nil {
		return ctx, Repo{}, nil, 0, err
	}
	switch {
	case repo.Tier != "hot":
		return ctx, Repo{}, nil, 0, status.Error(codes.FailedPrecondition, "repository is archived")
	case repo.ReadOnly:
		return ctx, Repo{}, nil, 0, status.Error(codes.FailedPrecondition, "repository is read-only")
	}
	if reason, ro := r.readOnly(ctx); ro {
		return ctx, Repo{}, nil, 0, status.Error(codes.Unavailable, maintenanceMsg(reason))
	}
	return ctx, repo, p, role, nil
}

// write is one API write in progress.
type write struct {
	r    *Router
	repo Repo
	p    *auth.Principal
	role auth.Role
	key  string
	// pr is the forge pull request the write merges, if it says so (M6.H1).
	pr *transport.PullRequest
	// contents forwards the caller's file contents to the compute stream, for CommitFiles
	// and ResolveConflicts; nil for the rest.
	contents func(send func(*gitv1.FileContent) error) error
	// imported and openFor are pushRequest's Import and OpenFor.
	imported bool
	openFor  time.Duration
}

// run computes the write on a replica and sends it through the push path.
func (w *write) run(ctx context.Context, hdr *nodev1.ComputeHeader) (*nodev1.ComputeResult, *gitv1.WriteResponseHeader, error) {
	r := w.r
	hdr.RepoId, hdr.ObjectFormat, hdr.Head, hdr.OrgId = int64(w.repo.ID), w.repo.ObjectFormat, w.repo.Head, w.repo.Org
	hdr.SigningMode, hdr.SigningFormat = w.repo.SigningMode, w.repo.SigningFormat
	if err := w.source(ctx, hdr); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // ends the compute stream, whatever push read of it
	res, stream, err := w.compute(ctx, hdr)
	if err != nil {
		return nil, nil, w.keyed(ctx, err, nil)
	}
	out := &gitv1.WriteResponseHeader{RepositoryId: int64(w.repo.ID), Generation: res.GetGeneration(), IdempotencyKey: w.key}
	if len(res.GetConflicts()) > 0 {
		st, err := status.New(codes.FailedPrecondition, "merge conflicts").WithDetails(&gitv1.ListConflictsResponse{Conflicts: res.GetConflicts()})
		if err != nil {
			return nil, nil, r.apiInternal(ctx, "conflict details", err)
		}
		return nil, nil, st.Err()
	}
	if len(res.GetChanges()) == 0 {
		return res, out, nil // nothing to write (already merged)
	}
	if err := failpoint.Inject(r.scoped(ctx), failpoint.RouterAPIAfterCompute); err != nil {
		return nil, nil, status.Error(codes.Unavailable, err.Error())
	}
	req := &pushRequest{Caps: pktline.Capabilities{"atomic": ""}, Via: "api", IdempotencyKey: w.key, PullRequest: w.pr, Pack: bytes.NewReader(nil),
		Import: w.imported, OpenFor: w.openFor}
	for _, c := range res.GetChanges() {
		old, err1 := hex.DecodeString(c.GetOldTarget())
		nw, err2 := hex.DecodeString(c.GetNewTarget())
		if err := errors.Join(err1, err2); err != nil {
			return nil, nil, r.apiInternal(ctx, "compute result", err)
		}
		req.Commands = append(req.Commands, &command{Name: c.GetName(), Old: old, New: nw})
	}
	if res.GetHasPack() {
		req.Pack = &packReader{st: stream}
	}
	pr := r.push(ctx, w.repo, w.p, w.role, req, nil)
	if pr.gen > 0 {
		out.Generation = int64(pr.gen)
		return res, out, nil
	}
	return nil, nil, w.keyed(ctx, pushStatus(pr), res.GetChanges())
}

// keyed turns an ABORTED write into already_applied when the write's own key committed
// the same refs before: the caller's retry of a write whose answer it never saw.
func (w *write) keyed(ctx context.Context, err error, changes []*gitv1.RefChange) error {
	if w.key == "" || status.Code(err) != codes.Aborted {
		return err
	}
	kw, ok, kerr := w.r.cfg.Store.KeyedWrite(ctx, w.repo, w.key)
	if kerr != nil || !ok {
		return err
	}
	if changes != nil {
		var names []string
		for _, c := range changes {
			names = append(names, c.GetName())
		}
		slices.Sort(names)
		slices.Sort(kw.Refs)
		if !slices.Equal(names, kw.Refs) {
			return err
		}
	}
	return &alreadyApplied{gen: kw.Generation, err: err}
}

// alreadyApplied is a retry whose write committed earlier, at gen.
type alreadyApplied struct {
	gen transport.Generation
	err error
}

func (a *alreadyApplied) Error() string { return "already applied: " + a.err.Error() }

// finish builds a write's response header, or its error.
func (w *write) finish(out *gitv1.WriteResponseHeader, err error) (*gitv1.WriteResponseHeader, error) {
	var aa *alreadyApplied
	if errors.As(err, &aa) {
		return &gitv1.WriteResponseHeader{RepositoryId: int64(w.repo.ID), Generation: int64(aa.gen), IdempotencyKey: w.key,
			AlreadyApplied: true}, nil
	}
	return out, err
}

// compute runs Compute on a current replica, trying up to maxReplicaTries while no content
// has been sent. It returns the result and the stream, from which the pack follows.
func (w *write) compute(ctx context.Context, hdr *nodev1.ComputeHeader) (*nodev1.ComputeResult, nodev1.ComputeService_ComputeClient, error) {
	r := w.r
	skip := map[transport.NodeID]bool{}
	for try := 0; ; try++ {
		node, gen, err := r.pickReplica(ctx, w.repo, skip)
		if err != nil {
			if errors.Is(err, errNoReplica) {
				return nil, nil, status.Error(codes.Unavailable, "no replica available, retry")
			}
			return nil, nil, status.FromContextError(err).Err()
		}
		hdr.Generation = int64(gen)
		res, st, sentContent, err := w.computeOn(ctx, node, hdr)
		if err == nil {
			return res, st, nil
		}
		if sentContent || try+1 >= maxReplicaTries || status.Code(err) != codes.Unavailable {
			return nil, nil, err
		}
		r.cfg.Log.WarnContext(ctx, "api write: compute node unavailable, trying another", "node", node, "err", err)
		skip[node] = true
	}
}

func (w *write) computeOn(ctx context.Context, node transport.NodeID, hdr *nodev1.ComputeHeader) (*nodev1.ComputeResult, nodev1.ComputeService_ComputeClient, bool, error) {
	cl, err := w.r.cfg.Nodes.Get(node)
	if err != nil {
		return nil, nil, false, status.Error(codes.Unavailable, err.Error())
	}
	conn, err := cl.Reads()
	if err != nil {
		return nil, nil, false, status.Error(codes.Unavailable, err.Error())
	}
	st, err := nodev1.NewComputeServiceClient(conn).Compute(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	if err := st.Send(&nodev1.ComputeRequest{Msg: &nodev1.ComputeRequest_Header{Header: hdr}}); err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, false, err
	}
	sent := false
	if w.contents != nil {
		err := w.contents(func(fc *gitv1.FileContent) error {
			sent = true
			return st.Send(&nodev1.ComputeRequest{Msg: &nodev1.ComputeRequest_Content{Content: fc}})
		})
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, nil, sent, err
		}
	}
	if err := st.CloseSend(); err != nil {
		return nil, nil, sent, err
	}
	m, err := st.Recv()
	if err != nil {
		return nil, nil, sent, err
	}
	res := m.GetResult()
	if res == nil {
		return nil, nil, sent, status.Error(codes.Internal, "compute answered without a result")
	}
	return res, st, sent, nil
}

// packReader reads the pack chunks that follow a compute result.
type packReader struct {
	st  nodev1.ComputeService_ComputeClient
	buf []byte
}

func (p *packReader) Read(b []byte) (int, error) {
	for len(p.buf) == 0 {
		m, err := p.st.Recv()
		if err != nil {
			return 0, err // io.EOF ends the pack
		}
		p.buf = m.GetPack()
	}
	n := copy(b, p.buf)
	p.buf = p.buf[n:]
	return n, nil
}

// pushStatus maps a failed push's results to the API's status (write.proto).
func pushStatus(pr pushResult) error {
	if pr.unpack != "" {
		return status.Error(codes.Internal, "the computed pack was rejected: "+pr.unpack)
	}
	reason := pr.reason
	if reason == "" {
		for _, c := range pr.cmds {
			if c.Result != "" && c.Result != msgAtomic {
				reason = c.Result
				break
			}
		}
	}
	switch {
	case reason == "", reason == msgFetchFirst, reason == msgStale:
		// Every command atomic-failed at the CAS: a ref moved after admission.
		return status.Error(codes.Aborted, "a ref is no longer at its expected target")
	case strings.HasPrefix(reason, msgRetry), reason == msgInternal, reason == msgAuthzRetry:
		return status.Error(codes.Unavailable, reason)
	case reason == msgReadOnly:
		return status.Error(codes.FailedPrecondition, "repository is read-only")
	case isMaintenance(reason):
		return status.Error(codes.Unavailable, reason)
	case reason == msgDeleteFirst:
		return status.Error(codes.FailedPrecondition, "the default branch can't be deleted")
	case reason == "funny refname":
		return status.Error(codes.InvalidArgument, "bad ref name")
	}
	return status.Error(codes.PermissionDenied, reason)
}

// operationServer is OperationService (M5.W3).
type operationServer struct {
	gitv1.UnimplementedOperationServiceServer
	r *Router
}

// writeCall runs one unary write: open, compute and push, then the response header.
func (r *Router) writeCall(ctx context.Context, method string, h *gitv1.WriteHeader, hdr *nodev1.ComputeHeader,
	contents func(send func(*gitv1.FileContent) error) error,
) (res *nodev1.ComputeResult, out *gitv1.WriteResponseHeader, err error) {
	start := time.Now()
	defer func() { r.observeAPI(ctx, method, start, err, "") }()
	defer func() {
		// crashAt stands for this router dying mid-write by panicking with
		// http.ErrAbortHandler; to a gRPC caller that is a dropped connection.
		if v := recover(); v != nil {
			if e, ok := v.(error); ok && errors.Is(e, http.ErrAbortHandler) {
				res, out, err = nil, nil, status.Error(codes.Unavailable, "router lost mid-write, retry")
				return
			}
			panic(v)
		}
	}()
	ctx, repo, p, role, err := r.apiWriteOpen(ctx, h, auth.Write)
	if err != nil {
		return nil, nil, err
	}
	w := &write{r: r, repo: repo, p: p, role: role, key: h.GetIdempotencyKey(), pr: pullRequest(h.GetPullRequest()), contents: contents}
	mirror := false
	switch op := hdr.GetOp().(type) {
	case *nodev1.ComputeHeader_MirrorFetch:
		mirror, w.imported, w.openFor = true, op.MirrorFetch.GetImportHistory(), op.MirrorFetch.GetTimeout().AsDuration()
	case *nodev1.ComputeHeader_ImportBundle:
		mirror, w.imported, w.openFor = true, true, op.ImportBundle.GetTimeout().AsDuration()
	}
	if mirror {
		if w.openFor < 0 || w.openFor > maxMirrorTimeout {
			return nil, nil, status.Errorf(codes.InvalidArgument, "timeout must be between 0 and %v", maxMirrorTimeout)
		}
		if w.imported {
			// Before the node fetches (or the caller sends) gigabytes for a push that would
			// refuse them.
			if err := r.importOpen(ctx, repo, p); err != nil {
				return nil, nil, err
			}
		}
	}
	res, out, err = w.run(ctx, hdr)
	out, err = w.finish(out, err)
	if res == nil {
		res = &nodev1.ComputeResult{}
	}
	return res, out, err
}

const opPrefix = "/gitdb.git.v1.OperationService/"

func (s operationServer) MergeBranch(ctx context.Context, req *gitv1.MergeBranchRequest) (*gitv1.MergeBranchResponse, error) {
	res, out, err := s.r.writeCall(ctx, opPrefix+"MergeBranch", req.GetHeader(),
		&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_MergeBranch{MergeBranch: req}}, nil)
	if err != nil {
		return nil, err
	}
	return &gitv1.MergeBranchResponse{Header: out, CommitId: res.GetCommitId()}, nil
}

// SpeculativeMerge publishes a merge-queue batch's candidates (Hagane spike 4). An
// already_applied retry carries no results: the candidates are at the refs it named.
func (s operationServer) SpeculativeMerge(ctx context.Context, req *gitv1.SpeculativeMergeRequest) (*gitv1.SpeculativeMergeResponse, error) {
	res, out, err := s.r.writeCall(ctx, opPrefix+"SpeculativeMerge", req.GetHeader(),
		&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_SpeculativeMerge{SpeculativeMerge: req}}, nil)
	if err != nil {
		return nil, err
	}
	return &gitv1.SpeculativeMergeResponse{Header: out, BaseId: req.GetExpectedTarget(), Results: res.GetSpeculative()}, nil
}

func (s operationServer) CherryPick(ctx context.Context, req *gitv1.CherryPickRequest) (*gitv1.CherryPickResponse, error) {
	res, out, err := s.r.writeCall(ctx, opPrefix+"CherryPick", req.GetHeader(),
		&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_CherryPick{CherryPick: req}}, nil)
	if err != nil {
		return nil, err
	}
	return &gitv1.CherryPickResponse{Header: out, CommitId: res.GetCommitId()}, nil
}

func (s operationServer) Revert(ctx context.Context, req *gitv1.RevertRequest) (*gitv1.RevertResponse, error) {
	res, out, err := s.r.writeCall(ctx, opPrefix+"Revert", req.GetHeader(),
		&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_Revert{Revert: req}}, nil)
	if err != nil {
		return nil, err
	}
	return &gitv1.RevertResponse{Header: out, CommitId: res.GetCommitId()}, nil
}

func (s operationServer) CreateBranchFromCommit(ctx context.Context, req *gitv1.CreateBranchFromCommitRequest) (*gitv1.CreateBranchFromCommitResponse, error) {
	res, out, err := s.r.writeCall(ctx, opPrefix+"CreateBranchFromCommit", req.GetHeader(),
		&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_CreateBranch{CreateBranch: req}}, nil)
	if err != nil {
		return nil, err
	}
	return &gitv1.CreateBranchFromCommitResponse{Header: out, CommitId: res.GetCommitId()}, nil
}

// CreateTag implements gitv1.OperationServiceServer (M6.W1).
func (s operationServer) CreateTag(ctx context.Context, req *gitv1.CreateTagRequest) (*gitv1.CreateTagResponse, error) {
	res, out, err := s.r.writeCall(ctx, opPrefix+"CreateTag", req.GetHeader(),
		&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_CreateTag{CreateTag: req}}, nil)
	if err != nil {
		return nil, err
	}
	resp := &gitv1.CreateTagResponse{Header: out, TargetId: res.GetCommitId()}
	if ch := res.GetChanges(); len(ch) == 1 {
		resp.TagId = ch[0].GetNewTarget()
	}
	return resp, nil
}

// streamContents forwards a client stream's FileContent messages until it ends.
func streamContents[T interface{ GetContent() *gitv1.FileContent }](recv func() (T, error)) func(send func(*gitv1.FileContent) error) error {
	return func(send func(*gitv1.FileContent) error) error {
		for {
			m, err := recv()
			if err != nil {
				return err
			}
			fc := m.GetContent()
			if fc == nil {
				return status.Error(codes.InvalidArgument, "only the first message is a header")
			}
			if err := send(fc); err != nil {
				return err
			}
		}
	}
}

func (s operationServer) CommitFiles(st grpc.ClientStreamingServer[gitv1.CommitFilesRequest, gitv1.CommitFilesResponse]) error {
	m, err := st.Recv()
	if err != nil {
		return err
	}
	h := m.GetHeader()
	if h == nil {
		return status.Error(codes.InvalidArgument, "the first message must be the header")
	}
	res, out, err := s.r.writeCall(st.Context(), opPrefix+"CommitFiles", h.GetHeader(),
		&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_CommitFiles{CommitFiles: h}}, streamContents(st.Recv))
	if err != nil {
		return err
	}
	return st.SendAndClose(&gitv1.CommitFilesResponse{Header: out, CommitId: res.GetCommitId()})
}

// ApplyPatch implements gitv1.OperationServiceServer (M6.W1).
func (s operationServer) ApplyPatch(st grpc.ClientStreamingServer[gitv1.ApplyPatchRequest, gitv1.ApplyPatchResponse]) error {
	m, err := st.Recv()
	if err != nil {
		return err
	}
	h := m.GetHeader()
	if h == nil {
		return status.Error(codes.InvalidArgument, "the first message must be the header")
	}
	res, out, err := s.r.writeCall(st.Context(), opPrefix+"ApplyPatch", h.GetHeader(),
		&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_ApplyPatch{ApplyPatch: h}}, streamContents(st.Recv))
	if err != nil {
		return err
	}
	return st.SendAndClose(&gitv1.ApplyPatchResponse{Header: out, CommitId: res.GetCommitId(), CommitIds: res.GetCommitIds()})
}

func (s operationServer) ResolveConflicts(st grpc.ClientStreamingServer[gitv1.ResolveConflictsRequest, gitv1.ResolveConflictsResponse]) error {
	m, err := st.Recv()
	if err != nil {
		return err
	}
	h := m.GetHeader()
	if h == nil {
		return status.Error(codes.InvalidArgument, "the first message must be the header")
	}
	res, out, err := s.r.writeCall(st.Context(), opPrefix+"ResolveConflicts", h.GetHeader(),
		&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_ResolveConflicts{ResolveConflicts: h}}, streamContents(st.Recv))
	if err != nil {
		return err
	}
	return st.SendAndClose(&gitv1.ResolveConflictsResponse{Header: out, CommitId: res.GetCommitId()})
}

// UpdateRefs implements gitv1.RefServiceServer (M5.W2): a compute that only checks the
// changes (expected targets, reachable new targets) and builds nothing.
func (s refServer) UpdateRefs(ctx context.Context, req *gitv1.UpdateRefsRequest) (*gitv1.UpdateRefsResponse, error) {
	_, out, err := s.r.writeCall(ctx, "/gitdb.git.v1.RefService/UpdateRefs", req.GetHeader(),
		&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_UpdateRefs{UpdateRefs: req}}, nil)
	if err != nil {
		return nil, err
	}
	return &gitv1.UpdateRefsResponse{Header: out}, nil
}

// headAdmit waits up to read_wait for Q replicas to be current at PG's generation and returns
// the replicas as read then.
func (r *Router) headAdmit(ctx context.Context, repo Repo) ([]Replica, error) {
	q := max(r.cfg.WriteQuorum, repo.WriteQuorum)
	deadline := time.Now().Add(r.cfg.ReadWait)
	for {
		gen, reps, err := r.cfg.Store.Replicas(ctx, repo)
		if err != nil {
			return nil, r.apiInternal(ctx, "read replicas", err)
		}
		cur := len(r.currentReplicas(reps, gen))
		if cur >= q {
			return reps, nil
		}
		if time.Now().After(deadline) {
			return nil, status.Errorf(codes.Unavailable, "%d of %d replicas current, %d needed; retry", cur, len(reps), q)
		}
		select {
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// SetHead implements gitv1.RepositoryServiceServer (M5.W2): HEAD moves in PostgreSQL in a
// generation of its own, which the current replicas then apply (git symbolic-ref).
func (s repositoryServer) SetHead(ctx context.Context, req *gitv1.SetHeadRequest) (resp *gitv1.SetHeadResponse, err error) {
	r := s.r
	start := time.Now()
	defer func() { r.observeAPI(ctx, "/gitdb.git.v1.RepositoryService/SetHead", start, err, "") }()
	ctx, repo, p, _, err := r.apiWriteOpen(ctx, req.GetHeader(), auth.Admin)
	if err != nil {
		return nil, err
	}
	head := req.GetBranch()
	if !strings.HasPrefix(head, "refs/") {
		head = "refs/heads/" + head
	}
	if !strings.HasPrefix(head, "refs/heads/") || checkRefName(head) != nil {
		return nil, status.Errorf(codes.InvalidArgument, "bad branch %q", req.GetBranch())
	}
	w := &write{r: r, repo: repo, p: p, key: req.GetHeader().GetIdempotencyKey()}
	// Admission, as for a push (design §5.1 step 1): Q replicas current at the generation
	// HEAD commits on top of, so they can apply it. One still applying the last write when
	// SetHead commits would otherwise be left for heal.
	before, err := r.headAdmit(ctx, repo)
	if err != nil {
		return nil, err
	}
	hreq := HeadRequest{Repo: repo, Principal: p, Head: head, Expected: req.GetExpectedHead(), IdempotencyKey: w.key}
	if r.cfg.Provider != nil {
		// The commit-time re-check (design §11.4), asked of the provider afresh.
		d, err := r.cfg.Provider.Fresh(ctx, providerRequest(ctx, repo, p, authzprovider.Admin, ""))
		if err != nil {
			r.cfg.Log.WarnContext(ctx, "api: re-check access", "err", err)
			return nil, status.Error(codes.Unavailable, "authorization is unavailable; retry")
		}
		if !d.Allow {
			return nil, status.Error(codes.PermissionDenied, "permission denied")
		}
		hreq.Authorized = true
	}
	gen, err := r.cfg.Store.SetHead(ctx, hreq)
	var ro *InstanceReadOnlyError
	switch {
	case errors.As(err, &ro):
		err = status.Error(codes.Unavailable, maintenanceMsg(ro.Reason))
	case errors.Is(err, ErrHeadMoved):
		err = w.keyed(ctx, status.Error(codes.Aborted, "HEAD is not at expected_head"), []*gitv1.RefChange{{Name: "HEAD"}})
	case errors.Is(err, ErrNoBranch):
		err = status.Errorf(codes.FailedPrecondition, "%s doesn't exist", head)
	case errors.Is(err, ErrReadOnly):
		err = status.Error(codes.FailedPrecondition, "repository is read-only")
	case errors.Is(err, ErrForbidden):
		err = status.Error(codes.PermissionDenied, "permission denied")
	case err != nil:
		err = r.apiInternal(ctx, "set head", err)
	}
	out, err := w.finish(&gitv1.WriteResponseHeader{RepositoryId: int64(repo.ID), Generation: int64(gen), IdempotencyKey: w.key}, err)
	if err != nil {
		return nil, err
	}
	if !out.GetAlreadyApplied() && transport.Generation(gen) > repo.Generation {
		// Apply on the replicas that were current just before; the rest heal.
		var nodes []transport.NodeID
		for _, rep := range r.currentReplicas(before, gen-1) {
			nodes = append(nodes, rep.Node)
		}
		r.apply(ctx, repo, gen, nodes)
	}
	return &gitv1.SetHeadResponse{Header: out, Head: head}, nil
}

func pullRequest(pr *gitv1.PullRequestMerge) *transport.PullRequest {
	if pr == nil {
		return nil
	}
	return &transport.PullRequest{Number: pr.GetNumber(), HeadOID: strings.ToLower(pr.GetHeadOid()), BaseOID: strings.ToLower(pr.GetBaseOid()),
		HeadRepositoryID: pr.GetHeadRepositoryId()}
}

// oidOrEmpty: s is empty, or a SHA-1 or SHA-256 object id in hex.
func oidOrEmpty(s string) bool {
	if s == "" {
		return true
	}
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// source checks a write's source repo (RefChange.source_repository_id, M6.P1, or
// MergeBranchRequest's, M6.W1): one repo, readable by the caller, in the target's fork
// network. The compute node gets it with its generation, so its copy has every ref the
// caller could have seen.
func (w *write) source(ctx context.Context, hdr *nodev1.ComputeHeader) error {
	id := hdr.GetMergeBranch().GetSourceRepositoryId()
	if id < 0 {
		return status.Error(codes.InvalidArgument, "source_repository_id must be positive")
	}
	for _, c := range hdr.GetUpdateRefs().GetChanges() {
		switch s := c.GetSourceRepositoryId(); {
		case s == 0:
		case s < 0:
			return status.Error(codes.InvalidArgument, "source_repository_id must be positive")
		case id != 0 && s != id:
			return status.Error(codes.InvalidArgument, "every change naming a source must name the same one")
		case c.GetNewTarget() == "":
			return status.Errorf(codes.InvalidArgument, "%s: a deletion takes no source", c.GetName())
		default:
			id = s
		}
	}
	if id == 0 {
		return nil
	}
	_, src, err := w.r.apiRepo(ctx, w.p, &gitv1.Repository{Repo: &gitv1.Repository_Id{Id: id}}, auth.Read)
	if err != nil {
		return err
	}
	if src.ID != w.repo.ID && (src.Pool == 0 || src.Pool != w.repo.Pool) {
		return status.Error(codes.FailedPrecondition, "the source repository is not in this repository's fork network")
	}
	hdr.SourceRepoId, hdr.SourceGeneration = int64(src.ID), int64(src.Generation)
	return nil
}
