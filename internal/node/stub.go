package node

import (
	"context"
	"crypto/sha256"
	"io"
	"sync"

	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Call is one RPC a Stub received.
type Call struct {
	Method string
	Repo   transport.RepoID
	Tx     transport.TxID
	Gen    transport.Generation
}

// Stub is the M0 node: it implements transport.NodeServer by recording every call and
// answering as a well-behaved node would, without touching git. Prepare hashes the pack it
// receives, so tee tests can check what arrived. M1 replaces it with the real node.
type Stub struct {
	ID transport.NodeID

	mu      sync.Mutex
	calls   []Call
	txns    map[transport.TxID]transport.TxnState
	applied map[transport.RepoID]transport.Generation
}

// NewStub returns a stub node.
func NewStub(id transport.NodeID) *Stub {
	return &Stub{ID: id, txns: map[transport.TxID]transport.TxnState{}, applied: map[transport.RepoID]transport.Generation{}}
}

var _ transport.NodeServer = (*Stub)(nil)

// Calls returns a copy of the calls received so far.
func (s *Stub) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

func (s *Stub) record(ctx context.Context, c Call, bulk bool) error {
	ctx = failpoint.WithScope(ctx, string(s.ID))
	var err error
	if bulk {
		err = failpoint.Inject(ctx, failpoint.NodeBulkRPC)
	} else {
		err = failpoint.Inject(ctx, failpoint.NodeControlRPC)
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.calls = append(s.calls, c)
	s.mu.Unlock()
	return nil
}

// Promote implements transport.NodeServer.
func (s *Stub) Promote(ctx context.Context, repo transport.RepoID, tx transport.TxID) (transport.TxnState, error) {
	if err := s.record(ctx, Call{Method: "Promote", Repo: repo, Tx: tx}, false); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.txns[tx]; ok && st != transport.TxnPrepared && st != transport.TxnPromoted {
		return st, nil
	}
	s.txns[tx] = transport.TxnPromoted
	return transport.TxnPromoted, nil
}

// Abort implements transport.NodeServer.
func (s *Stub) Abort(ctx context.Context, repo transport.RepoID, tx transport.TxID) (transport.TxnState, error) {
	if err := s.record(ctx, Call{Method: "Abort", Repo: repo, Tx: tx}, false); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.txns[tx]; !ok {
		return transport.TxnUnknown, nil
	}
	s.txns[tx] = transport.TxnAborted
	return transport.TxnAborted, nil
}

func (s *Stub) advance(repo transport.RepoID, gen transport.Generation) transport.Generation {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen > s.applied[repo] { // fenced: never regress
		s.applied[repo] = gen
	}
	return s.applied[repo]
}

// Apply implements transport.NodeServer.
func (s *Stub) Apply(ctx context.Context, repo transport.RepoID, gen transport.Generation) (transport.Generation, error) {
	if err := s.record(ctx, Call{Method: "Apply", Repo: repo, Gen: gen}, false); err != nil {
		return 0, err
	}
	return s.advance(repo, gen), nil
}

// Heal implements transport.NodeServer.
func (s *Stub) Heal(ctx context.Context, repo transport.RepoID, target transport.Generation, _ transport.NodeID) (transport.Generation, error) {
	if err := s.record(ctx, Call{Method: "Heal", Repo: repo, Gen: target}, false); err != nil {
		return 0, err
	}
	return s.advance(repo, target), nil
}

// RunHooks implements transport.NodeServer: every command passes.
func (s *Stub) RunHooks(ctx context.Context, req transport.HookRequest) (transport.HookResult, error) {
	return transport.HookResult{}, s.record(ctx, Call{Method: "RunHooks", Repo: req.Repo, Tx: req.Tx}, false)
}

// CreateRepo implements transport.NodeServer.
func (s *Stub) CreateRepo(ctx context.Context, repo transport.RepoID, _ string, _ int64) (transport.Generation, error) {
	if err := s.record(ctx, Call{Method: "CreateRepo", Repo: repo}, false); err != nil {
		return 0, err
	}
	return s.advance(repo, 0), nil
}

// SyncPool implements transport.NodeServer.
func (s *Stub) SyncPool(ctx context.Context, req transport.PoolSync) (int, error) {
	return len(req.Members), s.record(ctx, Call{Method: "SyncPool"}, false)
}

// LeavePool implements transport.NodeServer.
func (s *Stub) LeavePool(ctx context.Context, repo transport.RepoID) error {
	return s.record(ctx, Call{Method: "LeavePool", Repo: repo}, false)
}

// DeleteRepo implements transport.NodeServer.
func (s *Stub) DeleteRepo(ctx context.Context, repo transport.RepoID) error {
	return s.record(ctx, Call{Method: "DeleteRepo", Repo: repo}, false)
}

// DeletePool implements transport.NodeServer.
func (s *Stub) DeletePool(ctx context.Context, _ int64) error {
	return s.record(ctx, Call{Method: "DeletePool"}, false)
}

// Restore implements transport.NodeServer: an empty result.
func (s *Stub) Restore(ctx context.Context, req transport.RestoreRequest) (transport.RestoreResult, error) {
	return transport.RestoreResult{}, s.record(ctx, Call{Method: "Restore", Repo: req.Repo, Tx: req.Tx}, false)
}

// Backup implements transport.NodeServer: an empty result.
func (s *Stub) Backup(ctx context.Context, req transport.BackupRequest) (transport.BackupResult, error) {
	return transport.BackupResult{}, s.record(ctx, Call{Method: "Backup", Repo: req.Repo, Gen: req.Generation}, false)
}

// ScanRepo implements transport.NodeServer: nothing found.
func (s *Stub) ScanRepo(ctx context.Context, req transport.ScanRequest) (transport.ScanResult, error) {
	return transport.ScanResult{}, s.record(ctx, Call{Method: "ScanRepo", Repo: req.Repo, Gen: req.Generation}, false)
}

// RunMaintenance implements transport.NodeServer.
func (s *Stub) RunMaintenance(ctx context.Context, repo transport.RepoID, _ transport.MaintenanceTask, gen transport.Generation) (transport.Generation, error) {
	if err := s.record(ctx, Call{Method: "RunMaintenance", Repo: repo, Gen: gen}, false); err != nil {
		return 0, err
	}
	return s.advance(repo, 0), nil
}

// Prepare implements transport.NodeServer: it hashes the pack and discards it.
func (s *Stub) Prepare(ctx context.Context, hdr transport.PrepareHeader, body io.Reader) (transport.Prepared, error) {
	if err := s.record(ctx, Call{Method: "Prepare", Repo: hdr.Repo, Tx: hdr.Tx}, true); err != nil {
		return transport.Prepared{}, err
	}
	h := sha256.New()
	n, err := io.Copy(h, body)
	if err != nil {
		return transport.Prepared{}, err
	}
	s.mu.Lock()
	s.txns[hdr.Tx] = transport.TxnPrepared
	s.mu.Unlock()
	return transport.Prepared{SHA256: h.Sum(nil), Size: n}, nil
}

// UploadPack implements transport.NodeServer: it echoes what it reads.
func (s *Stub) UploadPack(ctx context.Context, hdr transport.UploadPackHeader, rw io.ReadWriter) error {
	if err := s.record(ctx, Call{Method: "UploadPack", Repo: hdr.Repo, Gen: hdr.MinGeneration}, true); err != nil {
		return err
	}
	_, err := io.Copy(rw, rw)
	return err
}

// InternalFetch implements transport.NodeServer: it echoes what it reads.
func (s *Stub) InternalFetch(ctx context.Context, hdr transport.InternalFetchHeader, rw io.ReadWriter) error {
	if err := s.record(ctx, Call{Method: "InternalFetch", Repo: hdr.Repo}, true); err != nil {
		return err
	}
	_, err := io.Copy(rw, rw)
	return err
}
