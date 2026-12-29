package router

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/pktline"
	"github.com/hyperspike/gitdb/internal/tee"
	"github.com/hyperspike/gitdb/internal/telemetry"
	"github.com/hyperspike/gitdb/internal/transport"
)

func telemetryTx(ctx context.Context, tx transport.TxID) context.Context {
	return telemetry.WithTxID(ctx, tx.String())
}

// Messages shown to the git client. Retryable failures say so (M1.R4).
const (
	msgRetry       = "gitdb: temporarily unable to replicate, retry the push"
	msgFetchFirst  = "fetch first"
	msgStale       = "stale info"
	msgAtomic      = "atomic transaction failed" // what stock receive-pack says, on every ref
	msgForbidden   = "permission denied"
	msgReadOnly    = "gitdb: repository is read-only"
	msgInternal    = "gitdb: internal error, retry the push"
	msgHook        = "gitdb: rejected by policy"
	msgDeleteFirst = "deletion of the current branch prohibited"
	msgAuthzRetry  = "gitdb: authorization is unavailable, retry"
)

// precheck sets each command's result from PG's refs at one generation and returns the
// commands still live. It resets earlier results, since admission may run it more than once.
func precheck(repo Repo, cmds []*command, refs []Ref) []*command {
	current := make(map[string][]byte, len(refs))
	for _, ref := range refs {
		current[ref.Name] = ref.Target
	}
	for _, c := range cmds {
		c.Result, c.noop, c.refusal, c.refusalMsg = "", false, "", ""
		_, exists := current[c.Name]
		switch {
		case checkRefName(c.Name) != nil:
			c.Result = "funny refname"
		case isZeroID(c.Old) && isZeroID(c.New) && !exists:
			// Deleting a ref that isn't there: ok and nothing to do, as in stock git. With
			// the ref present, a zero old value is stale (CAS), not "delete whatever".
			c.noop = true
		case !bytes.Equal(current[c.Name], nilIfZero(c.Old)):
			c.Result = msgFetchFirst
		case c.isDelete() && c.Name == repo.Head:
			c.Result = msgDeleteFirst
		}
	}
	return slices.DeleteFunc(slices.Clone(cmds), func(c *command) bool { return c.Result != "" || c.noop })
}

func anyRejected(cmds []*command) bool {
	return slices.ContainsFunc(cmds, func(c *command) bool { return c.Result != "" })
}

// pushResult is what the client is told.
type pushResult struct {
	unpack string // "" for ok
	cmds   []*command
	// gen is the generation committed, 0 if none.
	gen transport.Generation
	// reason is why an atomic push failed: the first command's own result, before every
	// command was told msgAtomic. The API maps it to a status code.
	reason string
}

// progress writes side-band progress lines unless the client asked for quiet.
type progress struct {
	w *pktline.Writer
}

func (p *progress) printf(format string, args ...any) {
	if p == nil || p.w == nil {
		return
	}
	_, _ = fmt.Fprintf(pktline.NewSideband(p.w, pktline.BandProgress), format, args...)
}

// push runs the write path for one receive-pack request (design §5.1 steps 1–9). role is the
// pusher's effective role on the repo, for ref rules.
func (r *Router) push(ctx context.Context, repo Repo, p *auth.Principal, role auth.Role, req *pushRequest, prog *progress) (out pushResult) {
	ctx, span := tracer.Start(ctx, "git.push", trace.WithAttributes(
		attribute.Int64("gitdb.repo_id", int64(repo.ID)), attribute.Int64("gitdb.org_id", repo.Org),
		attribute.Int("gitdb.commands", len(req.Commands))))
	defer func() { endPushSpan(span, out) }()
	crashed := false
	res := pushResult{cmds: req.Commands}
	atomic := req.Caps.Has("atomic")
	failAll := func(msg string) pushResult {
		for _, c := range res.cmds {
			if c.Result == "" {
				c.Result = msg
			}
		}
		return res
	}
	// refuseAll is failAll for a refusal (M5.E2): the commands still live are refused for reason.
	refuseAll := func(reason, msg string) pushResult {
		for _, c := range res.cmds {
			if c.Result == "" {
				c.refuse(reason, msg)
			}
		}
		return res
	}
	failAtomic := func() pushResult {
		for _, c := range res.cmds {
			if res.reason == "" && c.Result != "" && c.Result != msgAtomic {
				res.reason = c.Result
			}
			c.Result = msgAtomic
		}
		return res
	}

	// Steps 1–2: pre-check the commands against PG's refs, then admit once Q replicas are
	// current at the generation those refs are from. A commit can land between the two reads,
	// and right after any commit the replicas are still applying it, so admission re-reads and
	// waits up to read_wait, like reads do (design §5.1 step 1). Failing instead would tell the
	// client "fetch first" or "retry" for a push whose leases still hold.
	start := r.cfg.Clock.Now()
	actx, admit := tracer.Start(ctx, "push.admit")
	defer admit.End() // ended early on success; a second End is a no-op
	q := max(r.cfg.WriteQuorum, repo.WriteQuorum)
	deadline := time.Now().Add(r.cfg.ReadWait)
	var (
		gen        transport.Generation
		live       []*command
		blockForce []string
		known      [][]byte // PG's tips at gen: what the scan and hooks treat as existing
		cur        []Replica
		replicas   []Replica
	)
	var rules []RefRule
	if r.cfg.Provider == nil { // a provider replaces ref rules (M5.A1)
		var err error
		if rules, err = r.cfg.Store.RefRules(actx, repo); err != nil {
			r.cfg.Log.ErrorContext(ctx, "push: read ref rules", "err", err)
			return failAll(msgInternal)
		}
	}
	for {
		var refs []Ref
		var err error
		gen, refs, err = r.cfg.Store.Refs(actx, repo)
		if err != nil {
			r.cfg.Log.ErrorContext(ctx, "push: read refs", "err", err)
			return failAll(msgInternal)
		}
		live = precheck(repo, req.Commands, refs)
		if req.Import {
			if live, err = r.importAdmit(actx, repo, p, live); err != nil {
				r.cfg.Log.WarnContext(ctx, "push: authorize import", "err", err)
				return failAll(msgAuthzRetry)
			}
		} else if r.cfg.Provider == nil {
			live, blockForce = admitRefs(rules, role, p, live)
			if live, err = r.admitReserved(actx, p, live); err != nil {
				r.cfg.Log.ErrorContext(ctx, "push: reserved refs", "err", err)
				return failAll(msgInternal)
			}
		} else if live, blockForce, err = r.providerAdmit(actx, repo, p, live); err != nil {
			r.cfg.Log.WarnContext(ctx, "push: authorize refs", "err", err)
			return failAll(msgAuthzRetry)
		}
		known = known[:0]
		for _, ref := range refs {
			known = append(known, ref.Target)
		}
		if atomic && anyRejected(req.Commands) {
			return failAtomic()
		}
		if len(live) == 0 {
			return res
		}
		if repo.ReadOnly {
			return failAll(msgReadOnly)
		}
		if reason, ro := r.readOnly(actx); ro {
			return failAll(maintenanceMsg(reason))
		}
		var pgGen transport.Generation
		pgGen, replicas, err = r.cfg.Store.Replicas(actx, repo)
		if err != nil {
			r.cfg.Log.ErrorContext(ctx, "push: read replicas", "err", err)
			return failAll(msgInternal)
		}
		if pgGen == gen {
			if cur = r.currentReplicas(replicas, gen); len(cur) >= q {
				break
			}
		}
		if !time.Now().Before(deadline) {
			r.m.pushes.WithLabelValues("no_quorum").Inc()
			return failAll(fmt.Sprintf("%s (%d of %d replicas current, %d needed)", msgRetry, len(cur), len(replicas), q))
		}
		select {
		case <-ctx.Done():
			return failAll(msgRetry)
		case <-time.After(50 * time.Millisecond):
		}
	}
	admit.SetAttributes(attribute.Int64("gitdb.generation", int64(gen)), attribute.Int("gitdb.current_replicas", len(cur)))
	admit.End()
	tx, err := newTxID()
	if err != nil {
		return failAll(msgInternal)
	}
	if err := r.cfg.Store.BeginTxn(ctx, repo, tx, r.cfg.ID, gen, req.OpenFor); err != nil {
		r.cfg.Log.ErrorContext(ctx, "push: begin txn", "err", err)
		return failAll(msgInternal)
	}
	ctx = telemetryTx(ctx, tx)
	span.SetAttributes(attribute.String("gitdb.txid", tx.String()))
	committed := false
	var opened []transport.NodeClient
	defer func() {
		if committed || crashed {
			return // a crashed router cleans nothing up: that is the sweeper's job (F4)
		}
		r.abort(ctx, repo, tx, opened)
	}()

	// Step 3–4: tee the pack to every current replica's Prepare.
	if err := crashAt(&crashed, failpoint.Inject(r.scoped(ctx), failpoint.RouterBeforePrepare)); err != nil {
		return failAll(msgRetry)
	}
	cmds := make([]transport.Command, len(live))
	for i, c := range live {
		cmds[i] = transport.Command{Name: c.Name, Old: c.Old, New: c.New}
	}
	pctx, prep := tracer.Start(ctx, "push.prepare")
	defer prep.End()
	hdr := transport.PrepareHeader{Repo: repo.ID, Tx: tx, Commands: cmds, ObjectFormat: repo.ObjectFormat, MaxInputSize: r.cfg.MaxPackInputSize}
	if req.Import {
		hdr.Import, hdr.MaxInputSize = true, 0 // the nodes' mirror_max_input_size
	}
	var teeReps []tee.Replica
	for _, rep := range cur {
		cl, err := r.cfg.Nodes.Get(rep.Node)
		if err != nil {
			continue
		}
		w, err := cl.Prepare(pctx, hdr)
		if err != nil {
			r.cfg.Log.WarnContext(ctx, "push: open prepare", "node", rep.Node, "err", err)
			continue
		}
		opened = append(opened, cl)
		teeReps = append(teeReps, tee.Replica{ID: rep.Node, W: w})
	}
	if len(teeReps) < q {
		for _, tr := range teeReps {
			tr.W.Abort()
		}
		return failAll(msgRetry)
	}
	pack := req.Pack
	if allDeletes(live) {
		pack = bytes.NewReader(nil)
	}
	teeRes, err := r.cfg.Tee.Run(pctx, pack, teeReps, q)
	r.observe("prepare", start)
	prep.SetAttributes(attribute.Int64("gitdb.pack_bytes", teeRes.Size), attribute.Int("gitdb.prepared", teeRes.Prepared),
		attribute.Int("gitdb.replicas", len(teeReps)))
	prep.End()
	if err != nil || teeRes.Prepared < q {
		if rejectedByAll(teeRes) {
			r.m.pushes.WithLabelValues("bad_pack").Inc()
			res.unpack = "index-pack failed"
			return failAll("unpacker error")
		}
		r.cfg.Log.WarnContext(ctx, "push: prepare quorum not reached", "prepared", teeRes.Prepared, "err", err)
		r.m.pushes.WithLabelValues("prepare_failed").Inc()
		if errors.Is(err, tee.ErrAdmission) || errors.Is(err, tee.ErrStalled) {
			return failAll(msgRetry + " (router busy)")
		}
		return failAll(msgRetry)
	}
	var prepared []transport.NodeID
	for _, rr := range teeRes.Replicas {
		if rr.OK() {
			prepared = append(prepared, rr.ID)
		}
	}
	prog.printf("gitdb: replicated %d/%d (%s)\n", len(prepared), len(cur), mib(teeRes.Size))
	if err := crashAt(&crashed, failpoint.Inject(r.scoped(ctx), failpoint.RouterAfterPrepared)); err != nil {
		return failAll(msgRetry)
	}

	// Step 5: policy hooks on the first prepared replica, one retry on another.
	hctx, hooks := tracer.Start(ctx, "push.hooks")
	hres, ok := r.runHooks(hctx, transport.HookRequest{Repo: repo.ID, Tx: tx, Commands: cmds, BlockForce: blockForce, KnownTips: known,
		ProtectionLevel: repo.ProtectionLevel, PushOptions: req.Options, Pusher: p.ID, RepoPath: repo.Path,
		Via: req.Via, AuthMethod: p.Method, ActingFor: p.ActingFor, CredentialID: p.CredentialID, DeployKey: deployKey(p),
		PullRequest: req.PullRequest, Import: req.Import}, prepared)
	hooks.SetAttributes(attribute.Int("gitdb.rejections", len(hres.Rejections)))
	hooks.End()
	if !ok {
		r.m.pushes.WithLabelValues("hooks_unavailable").Inc()
		return failAll(msgRetry)
	}
	if len(hres.Rejections) > 0 {
		r.m.pushes.WithLabelValues("hook_rejected").Inc()
		type refusal struct{ reason, msg string }
		byRef := map[string]refusal{}
		for _, rj := range hres.Rejections {
			x := refusal{reasonPolicy, msgHook + ": " + rj.Message}
			if rj.Reason == reasonNonFF {
				x = refusal{reasonRefRule, msgRefNoForce} // block_force, a ref rule's
			}
			if rj.Ref == "" {
				return refuseAll(x.reason, x.msg) // the whole push, as a failing pre-receive
			}
			byRef[rj.Ref] = x
		}
		for _, c := range live {
			if x, ok := byRef[c.Name]; ok {
				c.refuse(x.reason, x.msg)
			} else {
				c.Result = ""
			}
		}
		if atomic {
			for _, c := range res.cmds {
				if c.Result == "" {
					c.Result = msgAtomic
				} else if res.reason == "" {
					res.reason = c.Result
				}
			}
			return res
		}
		live = slices.DeleteFunc(live, func(c *command) bool { return c.Result != "" })
		if len(live) == 0 {
			return res
		}
	}

	// The secret scan's verdict for this repo's protection level (design §11.6, §11.9).
	sctx, verdict := tracer.Start(ctx, "push.secret_verdict")
	block, secrets, err := r.secretVerdict(sctx, repo, p.ID, req.Options, hres, req.Import)
	verdict.End()
	if err != nil {
		r.cfg.Log.ErrorContext(ctx, "push: secret verdict", "err", err)
		return failAll(msgInternal)
	}
	if block != "" {
		r.m.pushes.WithLabelValues("secret_blocked").Inc()
		var blocked []Finding
		for _, f := range secrets.Findings {
			if f.State == FindingBlocked {
				blocked = append(blocked, f)
			}
		}
		if len(blocked) > 0 {
			if err := r.cfg.Store.RecordBlockedFindings(ctx, repo, tx, p.ID, blocked); err != nil {
				r.cfg.Log.WarnContext(ctx, "push: record blocked findings", "err", err)
			}
		}
		return refuseAll(reasonSecret, block)
	}
	for _, c := range live {
		if !isZeroID(c.New) {
			secrets.Tips = append(secrets.Tips, c.New)
		}
	}
	secrets.Exclude = known
	if len(secrets.Tips) == 0 {
		secrets.Skipped = "" // only deletions, as a sync may be: nothing to scan
	}

	// Step 6: promote; Q must report PROMOTED.
	if err := crashAt(&crashed, failpoint.Inject(r.scoped(ctx), failpoint.RouterBeforePromote)); err != nil {
		return failAll(msgRetry)
	}
	pstart := r.cfg.Clock.Now()
	pmctx, prom := tracer.Start(ctx, "push.promote")
	defer prom.End()
	promoted := r.fanOut(pmctx, prepared, func(ctx context.Context, cl transport.NodeClient) error {
		return cl.Promote(ctx, repo.ID, tx)
	})
	r.observe("promote", pstart)
	if len(promoted) < q {
		r.m.pushes.WithLabelValues("promote_failed").Inc()
		return failAll(msgRetry)
	}
	if err := r.cfg.Store.MarkPromoted(pmctx, repo, tx, promoted); err != nil {
		r.cfg.Log.ErrorContext(ctx, "push: mark promoted", "err", err)
		return failAll(msgInternal)
	}
	prom.SetAttributes(attribute.Int("gitdb.promoted", len(promoted)))
	prom.End()
	if err := crashAt(&crashed, failpoint.Inject(r.scoped(ctx), failpoint.RouterAfterPromote)); err != nil {
		return failAll(msgRetry)
	}

	// Step 7: the single commit point.
	if err := crashAt(&crashed, failpoint.Inject(r.scoped(ctx), failpoint.RouterBeforeCommit)); err != nil {
		return failAll(msgRetry)
	}
	creq := CommitRequest{Repo: repo, Tx: tx, Principal: p, Atomic: atomic, Secrets: secrets, Via: req.Via, IdempotencyKey: req.IdempotencyKey,
		PullRequest: req.PullRequest}
	for _, c := range live {
		creq.Commands = append(creq.Commands, CommitCommand{Name: c.Name, Old: nilIfZero(c.Old), New: nilIfZero(c.New)})
	}
	if r.cfg.Provider != nil {
		// The commit-time re-check (design §11.4), asked of the provider afresh.
		names := make([]string, len(live))
		for i, c := range live {
			names[i] = c.Name
		}
		var ok bool
		var err error
		if req.Import {
			ok, err = r.importAllowed(ctx, repo, p)
		} else {
			ok, err = r.providerRecheck(ctx, repo, p, names)
		}
		switch {
		case err != nil:
			r.cfg.Log.WarnContext(ctx, "push: re-check access", "err", err)
			return failAll(msgAuthzRetry)
		case !ok:
			return refuseAll(reasonForbidden, msgForbidden)
		}
		// A counted caller's push is counted here, as git_access records the pushes that
		// commit (exchange.go).
		var rejected *exchangeRefused
		if err := r.countExchange(ctx, svcReceivePack, kindPush, sniffed{}, false); errors.As(err, &rejected) {
			return refuseAll(reasonSecurity, rejected.msg)
		} else if err != nil {
			r.cfg.Log.WarnContext(ctx, "push: count the push", "err", err)
			return failAll(msgAuthzRetry)
		}
		creq.Authorized = true
	}
	cstart := r.cfg.Clock.Now()
	// Past promote, a client hanging up must not leave the commit's outcome undecided: the
	// commit runs to completion on its own deadline.
	cctx, ccancel := context.WithTimeout(context.WithoutCancel(r.scoped(ctx)),
		30*time.Second+time.Duration(len(live))*5*time.Millisecond) // a mirror may bring 100,000 refs
	cctx, commit := tracer.Start(cctx, "push.commit")
	cres, err := r.cfg.Store.Commit(cctx, creq)
	if err == nil {
		commit.SetAttributes(attribute.Int64("gitdb.generation", int64(cres.Generation)))
	} else {
		commit.SetStatus(codes.Error, "commit failed")
	}
	commit.End()
	ccancel()
	r.observe("commit", cstart)
	var ro *InstanceReadOnlyError
	switch {
	case errors.Is(err, ErrForbidden):
		return refuseAll(reasonForbidden, msgForbidden)
	case errors.Is(err, ErrReadOnly):
		return failAll(msgReadOnly)
	case errors.As(err, &ro):
		return failAll(maintenanceMsg(ro.Reason))
	case errors.Is(err, ErrBypassApprovalUsed):
		return failAll("gitdb: the bypass approval was used by another push")
	case err != nil:
		// Includes ErrNoOrgContext (F33): internal, never "stale".
		r.cfg.Log.ErrorContext(ctx, "push: commit", "err", err)
		r.m.pushes.WithLabelValues("commit_failed").Inc()
		return failAll(msgInternal)
	}
	committed = true // from here the txn row is final; promoted objects stay either way
	res.gen = cres.Generation
	for i, c := range live {
		if cres.Stale[i] {
			c.Result = msgStale
		}
	}
	if cres.Generation == 0 {
		r.abortNodes(ctx, repo, tx, opened) // nothing committed: drop the quarantines
		if atomic {
			return failAtomic()
		}
		return res
	}
	if err := crashAt(&crashed, failpoint.Inject(r.scoped(ctx), failpoint.RouterAfterCommit)); err != nil {
		// Committed: the push is durable even though this router stops here (F6, F7).
		return res
	}

	// Step 8–9: Apply on the promoted replicas; reply after the first success or
	// apply_timeout, whichever comes first. The push is durable either way.
	astart := r.cfg.Clock.Now()
	apctx, ap := tracer.Start(ctx, "push.apply")
	r.apply(apctx, repo, cres.Generation, promoted)
	ap.End()
	r.observe("apply", astart)
	_ = crashAt(&crashed, failpoint.Inject(r.scoped(ctx), failpoint.RouterAfterApply))
	r.m.pushes.WithLabelValues("ok").Inc()
	r.observe("total", start)
	return res
}

// endPushSpan records a push's outcome on its root span: how many commands were accepted and
// rejected, and an error status when none was accepted. Rejection reasons stay out of the span,
// since they sit beside ref names in the report.
func endPushSpan(span trace.Span, res pushResult) {
	ok, rejected := 0, 0
	for _, c := range res.cmds {
		if c.Result == "" {
			ok++
		} else {
			rejected++
		}
	}
	span.SetAttributes(attribute.Int("gitdb.accepted", ok), attribute.Int("gitdb.rejected", rejected))
	if res.unpack != "" || (ok == 0 && rejected > 0) {
		span.SetStatus(codes.Error, "push rejected")
	}
	span.End()
}

func nilIfZero(b []byte) []byte {
	if isZeroID(b) {
		return nil
	}
	return b
}

func allDeletes(cmds []*command) bool {
	for _, c := range cmds {
		if !c.isDelete() {
			return false
		}
	}
	return true
}

// rejectedByAll reports whether every replica that answered rejected the input as invalid,
// which means the pack itself is bad rather than the cluster being unhealthy.
func rejectedByAll(res tee.Result) bool {
	n := 0
	for _, rr := range res.Replicas {
		if rr.Err == nil {
			return false
		}
		if errors.Is(rr.Err, transport.ErrRejected) {
			n++
		}
	}
	return n > 0 && n == len(res.Replicas)
}

// currentReplicas are the replicas that may take part in a write or serve a fresh read:
// healthy, at gen, on an active node with a fresh heartbeat.
func (r *Router) currentReplicas(reps []Replica, gen transport.Generation) []Replica {
	var out []Replica
	for _, rep := range reps {
		if rep.State == "healthy" && rep.Applied == gen && r.live(rep) {
			out = append(out, rep)
		}
	}
	return out
}

func (r *Router) live(rep Replica) bool {
	return rep.NodeState != "dead" && (r.cfg.HeartbeatTTL <= 0 || rep.HeartbeatAge <= r.cfg.HeartbeatTTL) &&
		r.br.usable(rep.Node)
}

// fanOut calls fn on each node in parallel and returns the nodes where it succeeded, in the
// order given.
func (r *Router) fanOut(ctx context.Context, nodes []transport.NodeID, fn func(context.Context, transport.NodeClient) error) []transport.NodeID {
	ok := make([]bool, len(nodes))
	var wg sync.WaitGroup
	for i, id := range nodes {
		cl, err := r.cfg.Nodes.Get(id)
		if err != nil {
			continue
		}
		wg.Go(func() {
			if err := fn(ctx, cl); err != nil {
				r.cfg.Log.WarnContext(ctx, "push: node call failed", "node", id, "err", err)
				return
			}
			ok[i] = true
		})
	}
	wg.Wait()
	var out []transport.NodeID
	for i, id := range nodes {
		if ok[i] {
			out = append(out, id)
		}
	}
	return out
}

// runHooks asks the first prepared replica to run policy hooks (design §5.1 step 5), each try
// bounded by hook_timeout. An error or a timeout is an infrastructure failure, not a verdict,
// so it retries once on another prepared replica. ok is false when no replica answered.
func (r *Router) runHooks(ctx context.Context, req transport.HookRequest, prepared []transport.NodeID) (res transport.HookResult, ok bool) {
	tries := 0
	for _, id := range prepared {
		if tries == 2 {
			break
		}
		cl, err := r.cfg.Nodes.Get(id)
		if err != nil {
			continue
		}
		tries++
		hctx, cancel := ctx, context.CancelFunc(func() {})
		if r.cfg.HookTimeout > 0 {
			hctx, cancel = context.WithTimeout(ctx, r.cfg.HookTimeout)
		}
		res, err := cl.RunHooks(hctx, req)
		cancel()
		if err != nil {
			r.cfg.Log.WarnContext(ctx, "push: hooks failed", "node", id, "err", err)
			continue
		}
		return res, true
	}
	return transport.HookResult{}, false
}

// apply sends Apply(gen) to the promoted nodes and returns after the first success or
// apply_timeout. The calls carry on in the background, bounded by the control timeout, so a
// slow replica still catches up.
func (r *Router) apply(ctx context.Context, repo Repo, gen transport.Generation, nodes []transport.NodeID) {
	done := make(chan struct{}, len(nodes))
	bg := context.WithoutCancel(ctx)
	for _, id := range nodes {
		cl, err := r.cfg.Nodes.Get(id)
		if err != nil {
			continue
		}
		go func() {
			actx, cancel := context.WithTimeout(bg, max(r.cfg.ApplyTimeout, r.cfg.ControlTimeout))
			defer cancel()
			if _, err := cl.Apply(actx, repo.ID, gen); err != nil {
				r.cfg.Log.WarnContext(actx, "apply failed; the reconciler will heal it", "node", id, "generation", gen, "err", err)
				return
			}
			done <- struct{}{}
		}()
	}
	t := time.NewTimer(r.cfg.ApplyTimeout) // a latency bound: real time, like read_wait
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	case <-ctx.Done():
	}
}

// abort closes the txn and drops quarantines on every node that was sent the pack.
func (r *Router) abort(ctx context.Context, repo Repo, tx transport.TxID, nodes []transport.NodeClient) {
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := r.cfg.Store.FinishTxn(bg, repo, tx, "aborted"); err != nil {
		r.cfg.Log.WarnContext(bg, "push: close txn", "err", err)
	}
	r.abortNodes(bg, repo, tx, nodes)
}

func (r *Router) abortNodes(ctx context.Context, repo Repo, tx transport.TxID, nodes []transport.NodeClient) {
	bg := context.WithoutCancel(ctx)
	for _, cl := range nodes {
		go func() {
			actx, cancel := context.WithTimeout(bg, r.cfg.ControlTimeout)
			defer cancel()
			if err := cl.Abort(actx, repo.ID, tx); err != nil {
				r.cfg.Log.DebugContext(actx, "abort failed; the sweep will clean up", "node", cl.ID(), "err", err)
			}
		}()
	}
}

// crashAt takes a write-path failpoint's result. The crash action stands for this router dying
// at that point: nothing is cleaned up and the client's connection is dropped without a reply
// (F4–F7, F26). Other actions come back as errors.
func crashAt(crashed *bool, err error) error {
	if errors.Is(err, failpoint.ErrCrashed) {
		*crashed = true
		panic(http.ErrAbortHandler)
	}
	return err
}

// deployKey reports whether p pushed with a deploy key: an SSH key scoped to repos.
func deployKey(p *auth.Principal) bool {
	return p.Method == "ssh_key" && len(p.Scope.Repos) > 0
}
