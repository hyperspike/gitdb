package node

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"time"

	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/policyhook"
	"github.com/hyperspike/gitdb/internal/reflog"
	"github.com/hyperspike/gitdb/internal/scan"
	"github.com/hyperspike/gitdb/internal/transport"
)

// PolicyHook runs the operator's custom hook (M3.H2); *policyhook.Client satisfies it.
type PolicyHook interface {
	Check(ctx context.Context, push policyhook.Push, src policyhook.Source) ([]policyhook.Rejection, error)
}

// Hook rejection reasons (transport.HookRejection.Reason).
const (
	ReasonNonFastForward = "non_fast_forward"
	ReasonSecret         = "secret"
	ReasonHook           = "hook"
)

// quarantine is where tx's objects are, reading the repo's own objects as an alternate.
func (n *Node) quarantine(repoDir string, tx transport.TxID) *gitexec.Quarantine {
	return &gitexec.Quarantine{Dir: n.txDir(tx), Alternates: []string{filepath.Join(repoDir, "objects")}}
}

// RunHooks implements transport.NodeServer (design §5.1 step 5): against the prepared
// quarantine, the force-push check for refs with block_force, then the secret scan, then the
// operator's custom hook on the commands still standing. A rejection is a verdict; an error
// (including the router's hook_timeout) is an infrastructure failure the router retries on
// another prepared node.
func (n *Node) RunHooks(ctx context.Context, req transport.HookRequest) (transport.HookResult, error) {
	if err := n.inject(ctx, false); err != nil {
		return transport.HookResult{}, err
	}
	if rec, err := n.readTx(req.Tx); err != nil {
		return transport.HookResult{}, err
	} else if rec == nil || rec.Repo != req.Repo {
		return transport.HookResult{}, fmt.Errorf("%w: txn %s is not prepared here", transport.ErrConflict, req.Tx)
	}
	repoDir, err := n.checkedRepo(ctx, req.Repo)
	if err != nil {
		return transport.HookResult{}, err
	}
	q := n.quarantine(repoDir, req.Tx)
	var res transport.HookResult
	rejected := map[string]bool{}
	reject := func(ref, reason, msg string) {
		res.Rejections = append(res.Rejections, transport.HookRejection{Ref: ref, Reason: reason, Message: msg})
		rejected[ref] = true
	}

	// Force-push check (design §11.3).
	for _, c := range req.Commands {
		u := reflog.FromRaw(c.Name, c.Old, c.New)
		if u.Old == "" || u.New == "" || !slices.Contains(req.BlockForce, c.Name) {
			continue
		}
		ff, err := n.cfg.Git.IsAncestor(ctx, repoDir, q, u.Old, u.New)
		if err != nil {
			return transport.HookResult{}, fmt.Errorf("node: force-push check of %s: %w", c.Name, err)
		}
		if !ff {
			reject(c.Name, ReasonNonFastForward, "non-fast-forward update of a protected ref")
		}
	}

	// Secret scan (design §11.9) of the blobs the standing commands bring in. The router
	// decides what the findings mean for this repo's protection level.
	if n.cfg.Scanner != nil && req.Import {
		res.ScanSkipped, res.SkipReason = true, transport.SkipImport
	} else if n.cfg.Scanner != nil {
		var tips []string
		for _, c := range req.Commands {
			if u := reflog.FromRaw(c.Name, c.Old, c.New); !rejected[c.Name] && u.New != "" {
				tips = append(tips, u.New)
			}
		}
		src := &scanSource{git: n.cfg.Git, repo: repoDir, q: q, tips: tips, exclude: hexAll(req.KnownTips)}
		start := time.Now()
		sres, err := n.cfg.Scanner.Scan(ctx, src)
		src.close()
		if err == nil && n.cfg.OnScan != nil {
			n.cfg.OnScan(time.Since(start), sres.Skipped, len(sres.Findings))
		}
		if err != nil {
			return transport.HookResult{}, fmt.Errorf("node: secret scan: %w", err)
		}
		res.Findings = findingsOut(sres.Findings)
		res.ScanSkipped, res.SkipReason = sres.Skipped != "", sres.Skipped
		n.cfg.Log.InfoContext(ctx, "secret scan", "repo", req.Repo, "txid", req.Tx, "blobs", sres.Scanned,
			"oversize", sres.Oversize, "findings", len(sres.Findings), "skipped", sres.Skipped)
	}

	// Custom hook (M3.H2), on what's left.
	if n.cfg.Policy == nil {
		return res, nil
	}
	via := req.Via
	if via == "" {
		via = "git"
	}
	push := policyhook.Push{RepoID: int64(req.Repo), RepoPath: req.RepoPath, PushOptions: req.PushOptions, PusherID: req.Pusher,
		Via: via, AuthMethod: req.AuthMethod, ActingFor: req.ActingFor, CredentialID: req.CredentialID, DeployKey: req.DeployKey,
		PullRequest: hookPullRequest(req.PullRequest)}
	var tips []string
	for _, c := range req.Commands {
		if rejected[c.Name] {
			continue
		}
		u := reflog.FromRaw(c.Name, c.Old, c.New)
		push.Updates = append(push.Updates, policyhook.Update{Ref: u.Name, Old: u.Old, New: u.New})
		if u.New != "" {
			tips = append(tips, u.New)
		}
		push.ObjectFormat = objectFormat(c)
	}
	if len(push.Updates) == 0 {
		return res, nil
	}
	src := &quarantineSource{git: n.cfg.Git, repo: repoDir, q: q, tips: tips, known: hexAll(req.KnownTips)}
	defer src.close()
	rej, err := n.cfg.Policy.Check(ctx, push, src)
	if err != nil {
		return transport.HookResult{}, fmt.Errorf("node: custom hook: %w", err)
	}
	for _, r := range rej {
		if r.Ref != "" && !slices.ContainsFunc(push.Updates, func(u policyhook.Update) bool { return u.Ref == r.Ref }) {
			r.Ref = "" // a hook naming a ref that isn't in the push rejects the push
		}
		reject(r.Ref, ReasonHook, r.Message)
	}
	return res, nil
}

func objectFormat(c transport.Command) string {
	if len(c.Old) == 32 || len(c.New) == 32 {
		return "sha256"
	}
	return "sha1"
}

func hexAll(bs [][]byte) []string {
	if bs == nil {
		return nil
	}
	out := make([]string, 0, len(bs))
	for _, b := range bs {
		out = append(out, hex.EncodeToString(b))
	}
	return out
}

// quarantineSource serves a hook's reads from the quarantine and the repo.
type quarantineSource struct {
	git   *gitexec.Runner
	repo  string
	q     *gitexec.Quarantine
	tips  []string
	known []string // nil: exclude what any ref reaches
	or    *gitexec.ObjectReader
}

func (s *quarantineSource) ReadObject(ctx context.Context, oid string) (policyhook.Object, io.Reader, error) {
	if s.or == nil {
		s.or = s.git.OpenObjectReader(context.WithoutCancel(ctx), s.repo, s.q)
	}
	o, body, err := s.or.Read(oid)
	if errors.Is(err, gitexec.ErrMissing) {
		return policyhook.Object{}, nil, policyhook.ErrMissing
	}
	if err != nil {
		return policyhook.Object{}, nil, err
	}
	return policyhook.Object{OID: o.OID, Type: o.Type, Size: o.Size}, body, nil
}

func (s *quarantineSource) NewObjects(ctx context.Context) ([]policyhook.NewObject, error) {
	objs, err := s.git.NewObjects(ctx, s.repo, s.q, s.tips, s.known)
	if err != nil {
		return nil, err
	}
	out := make([]policyhook.NewObject, len(objs))
	for i, o := range objs {
		out[i] = policyhook.NewObject{OID: o.OID, Type: o.Type, Size: o.Size, Path: o.Path}
	}
	return out, nil
}

func (s *quarantineSource) close() {
	if s.or != nil {
		_ = s.or.Close()
	}
}

// rescanAttribute is how long a rescan looks for the commits its findings came in with. Each
// takes a walk of the history, and an import can have hundreds.
const rescanAttribute = 10 * time.Minute

// ScanRepo implements transport.NodeServer: the reconciler's rescan of committed objects
// (design §11.9). The per-blob cap applies; the others are for the push path.
func (n *Node) ScanRepo(ctx context.Context, req transport.ScanRequest) (transport.ScanResult, error) {
	if err := n.inject(ctx, false); err != nil {
		return transport.ScanResult{}, err
	}
	if n.cfg.Scanner == nil {
		return transport.ScanResult{}, fmt.Errorf("%w: secret scanning is off on this node", errors.ErrUnsupported)
	}
	repoDir, err := n.checkedRepo(ctx, req.Repo)
	if err != nil {
		return transport.ScanResult{}, err
	}
	applied, err := n.cfg.Store.Applied(ctx, req.Repo)
	if err != nil {
		return transport.ScanResult{}, err
	}
	if applied < req.Generation {
		return transport.ScanResult{}, fmt.Errorf("%w: repo %d is at generation %d, below %d", transport.ErrConflict, req.Repo, applied, req.Generation)
	}
	exclude := hexAll(req.Exclude)
	if req.Full || exclude == nil {
		exclude = []string{} // everything reachable from tips, not "what no ref reaches"
	}
	s := *n.cfg.Scanner
	s.Limits = scan.Limits{MaxBlob: s.Limits.MaxBlob, Attribute: rescanAttribute}
	src := &scanSource{git: n.cfg.Git, repo: repoDir, tips: hexAll(req.Tips), exclude: exclude}
	defer src.close()
	res, err := s.Scan(ctx, src)
	if err != nil {
		return transport.ScanResult{}, fmt.Errorf("node: rescan: %w", err)
	}
	return transport.ScanResult{Findings: findingsOut(res.Findings), RulesVersion: s.Engine.Version(), Scanned: res.Scanned}, nil
}

func findingsOut(fs []scan.Finding) []transport.SecretFinding {
	var out []transport.SecretFinding
	for _, f := range fs {
		blob, _ := hex.DecodeString(f.BlobOID)
		commit, _ := hex.DecodeString(f.CommitOID)
		out = append(out, transport.SecretFinding{RuleID: f.RuleID, Fingerprint: f.Fingerprint, BlobOID: blob, CommitOID: commit,
			Path: f.Path, Category: string(f.Category), Line: f.Line, TokenLookup: f.TokenLookup})
	}
	return out
}

// scanSource is scan.Source over a quarantine (q set) or a repo's committed objects.
type scanSource struct {
	git     *gitexec.Runner
	repo    string
	q       *gitexec.Quarantine
	tips    []string
	exclude []string // nil: what no ref reaches
	or      *gitexec.ObjectReader
}

func (s *scanSource) Blobs(ctx context.Context) ([]scan.Blob, error) {
	objs, err := s.git.NewObjects(ctx, s.repo, s.q, s.tips, s.exclude)
	if err != nil {
		return nil, err
	}
	var out []scan.Blob
	for _, o := range objs {
		if o.Type == "blob" {
			out = append(out, scan.Blob{OID: o.OID, Path: o.Path, Size: o.Size})
		}
	}
	return out, nil
}

func (s *scanSource) Read(ctx context.Context, oid string) (io.Reader, error) {
	if s.or == nil {
		s.or = s.git.OpenObjectReader(context.WithoutCancel(ctx), s.repo, s.q)
	}
	_, body, err := s.or.Read(oid)
	return body, err
}

func (s *scanSource) Commit(ctx context.Context, oid string) (string, error) {
	return s.git.CommitWithObject(ctx, s.repo, s.q, oid, s.tips, s.exclude)
}

func (s *scanSource) close() {
	if s.or != nil {
		_ = s.or.Close()
	}
}

func hookPullRequest(pr *transport.PullRequest) *policyhook.PullRequest {
	if pr == nil {
		return nil
	}
	return &policyhook.PullRequest{Number: pr.Number, HeadOID: pr.HeadOID, BaseOID: pr.BaseOID, HeadRepositoryID: pr.HeadRepositoryID}
}
