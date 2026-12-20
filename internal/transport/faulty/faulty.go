package faulty

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"google.golang.org/grpc"

	"github.com/hyperspike/gitdb/internal/transport"
)

// Method names a NodeClient method. Any matches every method.
type Method string

// Methods that rules can target.
const (
	Any            Method = "*"
	Promote        Method = "Promote"
	Abort          Method = "Abort"
	Apply          Method = "Apply"
	Heal           Method = "Heal"
	RunHooks       Method = "RunHooks"
	CreateRepo     Method = "CreateRepo"
	RunMaintenance Method = "RunMaintenance"
	ScanRepo       Method = "ScanRepo"
	SyncPool       Method = "SyncPool"
	LeavePool      Method = "LeavePool"
	DeleteRepo     Method = "DeleteRepo"
	DeletePool     Method = "DeletePool"
	Backup         Method = "Backup"
	Restore        Method = "Restore"
	Prepare        Method = "Prepare"
	UploadPack     Method = "UploadPack"
	InternalFetch  Method = "InternalFetch"
	// Reads is the public API's read connection (only Drop applies).
	Reads Method = "Reads"
)

// Rule is the fault applied to calls of one method on one node. The zero Rule passes calls
// through.
type Rule struct {
	// Drop fails the call with transport.ErrUnavailable without sending it.
	Drop bool
	// Delay waits before sending (or until the context ends).
	Delay time.Duration
	// Duplicate sends a control call twice and returns the first result, as a retried
	// request would arrive. Ignored for streams.
	Duplicate bool
	// Hold stalls the call until Release, which can also reorder held calls.
	Hold bool
}

type key struct {
	node   transport.NodeID
	method Method
}

type heldCall struct {
	proceed chan struct{}
	done    chan struct{}
}

// Faults holds the rules for a set of wrapped clients. Rules may change while calls run.
type Faults struct {
	mu    sync.Mutex
	rules map[key]Rule
	held  map[key][]*heldCall
	cond  *sync.Cond
}

// New returns an empty set of rules.
func New() *Faults {
	f := &Faults{rules: map[key]Rule{}, held: map[key][]*heldCall{}}
	f.cond = sync.NewCond(&f.mu)
	return f
}

// Set applies r to calls of m on node (m may be Any).
func (f *Faults) Set(node transport.NodeID, m Method, r Rule) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules[key{node, m}] = r
}

// Clear removes the rule for node and m. Calls already held stay held until Release.
func (f *Faults) Clear(node transport.NodeID, m Method) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.rules, key{node, m})
}

// Partition drops every call to node; Heal undoes it.
func (f *Faults) Partition(node transport.NodeID) { f.Set(node, Any, Rule{Drop: true}) }

// Heal removes every rule for node.
func (f *Faults) Heal(node transport.NodeID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k := range f.rules {
		if k.node == node {
			delete(f.rules, k)
		}
	}
}

// Reset removes every rule and releases every held call.
func (f *Faults) Reset() {
	f.mu.Lock()
	clear(f.rules)
	held := f.held
	f.held = map[key][]*heldCall{}
	f.mu.Unlock()
	for _, hs := range held {
		for _, h := range hs {
			close(h.proceed)
		}
	}
}

func (f *Faults) rule(node transport.NodeID, m Method) Rule {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.rules[key{node, m}]; ok {
		return r
	}
	return f.rules[key{node, Any}]
}

// WaitHeld blocks until n calls of m on node are held, or ctx ends.
func (f *Faults) WaitHeld(ctx context.Context, node transport.NodeID, m Method, n int) error {
	stop := context.AfterFunc(ctx, func() {
		f.mu.Lock()
		f.cond.Broadcast()
		f.mu.Unlock()
	})
	defer stop()
	f.mu.Lock()
	defer f.mu.Unlock()
	for len(f.held[key{node, m}]) < n {
		if err := ctx.Err(); err != nil {
			return err
		}
		f.cond.Wait()
	}
	return nil
}

// Release lets held calls of m on node proceed, one at a time: each finishes before the next
// starts. order lists indexes in arrival order (0 = first held); with no order every held call
// is released in arrival order. Released calls are removed from the held list.
func (f *Faults) Release(node transport.NodeID, m Method, order ...int) error {
	k := key{node, m}
	f.mu.Lock()
	hs := f.held[k]
	if len(order) == 0 {
		for i := range hs {
			order = append(order, i)
		}
	}
	picked := make([]*heldCall, 0, len(order))
	used := map[int]bool{}
	for _, i := range order {
		if i < 0 || i >= len(hs) || used[i] {
			f.mu.Unlock()
			return fmt.Errorf("faulty: bad release index %d of %d held", i, len(hs))
		}
		used[i] = true
		picked = append(picked, hs[i])
	}
	var rest []*heldCall
	for i, h := range hs {
		if !used[i] {
			rest = append(rest, h)
		}
	}
	f.held[k] = rest
	f.mu.Unlock()
	for _, h := range picked {
		close(h.proceed)
		<-h.done
	}
	return nil
}

// gate applies the rule before a call; finish must be called when the call returns.
func (f *Faults) gate(ctx context.Context, node transport.NodeID, m Method) (r Rule, finish func(), err error) {
	r = f.rule(node, m)
	finish = func() {}
	if r.Drop {
		return r, finish, fmt.Errorf("faulty: %s %s dropped: %w", node, m, transport.ErrUnavailable)
	}
	if r.Delay > 0 {
		t := time.NewTimer(r.Delay)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return r, finish, ctx.Err()
		}
	}
	if r.Hold {
		h := &heldCall{proceed: make(chan struct{}), done: make(chan struct{})}
		k := key{node, m}
		f.mu.Lock()
		f.held[k] = append(f.held[k], h)
		f.cond.Broadcast()
		f.mu.Unlock()
		select {
		case <-h.proceed:
			finish = func() { close(h.done) }
		case <-ctx.Done():
			f.mu.Lock()
			for i, x := range f.held[k] {
				if x == h {
					f.held[k] = append(f.held[k][:i:i], f.held[k][i+1:]...)
					break
				}
			}
			f.mu.Unlock()
			select { // Release may have picked it concurrently
			case <-h.proceed:
				close(h.done)
			default:
			}
			return r, func() {}, ctx.Err()
		}
	}
	return r, finish, nil
}

// Dialer wraps every client a dialer makes.
func (f *Faults) Dialer(d transport.Dialer) transport.Dialer {
	return func(a transport.NodeAddr) (transport.NodeClient, error) {
		c, err := d(a)
		if err != nil {
			return nil, err
		}
		return f.Wrap(c), nil
	}
}

// Wrap returns c with faults applied.
func (f *Faults) Wrap(c transport.NodeClient) transport.NodeClient { return &client{f: f, c: c} }

type client struct {
	f *Faults
	c transport.NodeClient
}

// control runs one control call under the node's rule for m.
func control[T any](ctx context.Context, cl *client, m Method, call func() (T, error)) (T, error) {
	r, finish, err := cl.f.gate(ctx, cl.c.ID(), m)
	defer finish()
	if err != nil {
		var zero T
		return zero, err
	}
	v, err := call()
	if r.Duplicate {
		_, _ = call()
	}
	return v, err
}

func (cl *client) ID() transport.NodeID { return cl.c.ID() }
func (cl *client) Close() error         { return cl.c.Close() }

func (cl *client) Reads() (grpc.ClientConnInterface, error) {
	if cl.f.rule(cl.c.ID(), Reads).Drop {
		return nil, fmt.Errorf("%w: %s %s dropped by fault injection", transport.ErrUnavailable, cl.c.ID(), Reads)
	}
	return cl.c.Reads()
}

func (cl *client) Promote(ctx context.Context, repo transport.RepoID, tx transport.TxID) error {
	_, err := control(ctx, cl, Promote, func() (struct{}, error) { return struct{}{}, cl.c.Promote(ctx, repo, tx) })
	return err
}

func (cl *client) Abort(ctx context.Context, repo transport.RepoID, tx transport.TxID) error {
	_, err := control(ctx, cl, Abort, func() (struct{}, error) { return struct{}{}, cl.c.Abort(ctx, repo, tx) })
	return err
}

func (cl *client) Apply(ctx context.Context, repo transport.RepoID, gen transport.Generation) (transport.Generation, error) {
	return control(ctx, cl, Apply, func() (transport.Generation, error) { return cl.c.Apply(ctx, repo, gen) })
}

func (cl *client) Heal(ctx context.Context, repo transport.RepoID, target transport.Generation, sibling transport.NodeID) (transport.Generation, error) {
	return control(ctx, cl, Heal, func() (transport.Generation, error) { return cl.c.Heal(ctx, repo, target, sibling) })
}

func (cl *client) RunHooks(ctx context.Context, req transport.HookRequest) (transport.HookResult, error) {
	return control(ctx, cl, RunHooks, func() (transport.HookResult, error) { return cl.c.RunHooks(ctx, req) })
}

func (cl *client) CreateRepo(ctx context.Context, repo transport.RepoID, format string, pool int64) error {
	_, err := control(ctx, cl, CreateRepo, func() (struct{}, error) { return struct{}{}, cl.c.CreateRepo(ctx, repo, format, pool) })
	return err
}

func (cl *client) RunMaintenance(ctx context.Context, repo transport.RepoID, task transport.MaintenanceTask, gen transport.Generation) error {
	_, err := control(ctx, cl, RunMaintenance, func() (struct{}, error) {
		return struct{}{}, cl.c.RunMaintenance(ctx, repo, task, gen)
	})
	return err
}

func (cl *client) ScanRepo(ctx context.Context, req transport.ScanRequest) (transport.ScanResult, error) {
	return control(ctx, cl, ScanRepo, func() (transport.ScanResult, error) { return cl.c.ScanRepo(ctx, req) })
}

func (cl *client) SyncPool(ctx context.Context, req transport.PoolSync) (int, error) {
	return control(ctx, cl, SyncPool, func() (int, error) { return cl.c.SyncPool(ctx, req) })
}

func (cl *client) Restore(ctx context.Context, req transport.RestoreRequest) (transport.RestoreResult, error) {
	return control(ctx, cl, Restore, func() (transport.RestoreResult, error) { return cl.c.Restore(ctx, req) })
}

func (cl *client) Backup(ctx context.Context, req transport.BackupRequest) (transport.BackupResult, error) {
	return control(ctx, cl, Backup, func() (transport.BackupResult, error) { return cl.c.Backup(ctx, req) })
}

func (cl *client) LeavePool(ctx context.Context, repo transport.RepoID) error {
	_, err := control(ctx, cl, LeavePool, func() (struct{}, error) { return struct{}{}, cl.c.LeavePool(ctx, repo) })
	return err
}

func (cl *client) DeleteRepo(ctx context.Context, repo transport.RepoID) error {
	_, err := control(ctx, cl, DeleteRepo, func() (struct{}, error) { return struct{}{}, cl.c.DeleteRepo(ctx, repo) })
	return err
}

func (cl *client) DeletePool(ctx context.Context, pool int64) error {
	_, err := control(ctx, cl, DeletePool, func() (struct{}, error) { return struct{}{}, cl.c.DeletePool(ctx, pool) })
	return err
}

// Streams: the rule applies when the stream is opened.

func (cl *client) Prepare(ctx context.Context, hdr transport.PrepareHeader) (transport.PackWriter, error) {
	_, finish, err := cl.f.gate(ctx, cl.c.ID(), Prepare)
	defer finish()
	if err != nil {
		return nil, err
	}
	return cl.c.Prepare(ctx, hdr)
}

func (cl *client) UploadPack(ctx context.Context, hdr transport.UploadPackHeader) (io.ReadWriteCloser, error) {
	_, finish, err := cl.f.gate(ctx, cl.c.ID(), UploadPack)
	defer finish()
	if err != nil {
		return nil, err
	}
	return cl.c.UploadPack(ctx, hdr)
}

func (cl *client) InternalFetch(ctx context.Context, hdr transport.InternalFetchHeader) (io.ReadWriteCloser, error) {
	_, finish, err := cl.f.gate(ctx, cl.c.ID(), InternalFetch)
	defer finish()
	if err != nil {
		return nil, err
	}
	return cl.c.InternalFetch(ctx, hdr)
}
