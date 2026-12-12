package node

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"

	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/policyhook"
	"github.com/hyperspike/gitdb/internal/reflog"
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
	repoDir, err := n.repoExists(req.Repo)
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

	// Custom hook (M3.H2), on what's left.
	if n.cfg.Policy == nil {
		return res, nil
	}
	push := policyhook.Push{RepoID: int64(req.Repo), RepoPath: req.RepoPath, PushOptions: req.PushOptions, PusherID: req.Pusher}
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
