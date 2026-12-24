package router

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/auth"
)

// The ref event stream (M5.E1) reads ref_log, the outbox, after a consumer's cursor.
//
// Rows are read in batches. A batch is every row whose writing transaction id is in
// [lo, hi), where hi was the oldest running transaction when the batch began: every
// transaction below it had finished, and none can start below it, so a batch never gains a
// row once it is read (migration 0026). Within a batch rows go in seq order, which within
// one repo is generation order. A cursor is (lo, hi, seq): everything below lo was sent, and
// of the batch [lo, hi) everything up to seq.

const (
	eventPage = 500
	// eventIdle is how often a stream with nothing to send still sends its cursor, when the
	// cursor has moved (past other repos' rows, or filtered ones), so a consumer can save it.
	eventIdle = 10 * time.Second
)

// eventCursor is a position in ref_log.
type eventCursor struct {
	Lo  uint64 `json:"l,string"`
	Hi  uint64 `json:"h,string"`
	Seq int64  `json:"s"`
}

func (c eventCursor) encode() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeEventCursor(s string) (eventCursor, error) {
	var c eventCursor
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil || c.Lo > c.Hi || c.Seq < 0 {
		return eventCursor{}, status.Error(codes.InvalidArgument, "malformed cursor")
	}
	return c, nil
}

// wake is a broadcast: every waiter on C() is released by the next Notify.
type wake struct {
	mu sync.Mutex
	ch chan struct{}
}

func newWake() *wake { return &wake{ch: make(chan struct{})} }

func (w *wake) C() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ch
}

func (w *wake) Notify() {
	w.mu.Lock()
	defer w.mu.Unlock()
	close(w.ch)
	w.ch = make(chan struct{})
}

// RefLogCommitted wakes the event streams: ref_log rows committed (NOTIFY gitdb_ref_log, or
// the listener reconnected and may have missed some).
func (r *Router) RefLogCommitted() { r.refLog.Notify() }

// EndStreams ends every event stream, and refuses new ones, with UNAVAILABLE: the router is
// draining, and consumers resume from their cursor on another router. Without it a drain
// would wait drain_timeout for streams that never end on their own.
func (r *Router) EndStreams() { r.endStreams.Do(func() { close(r.streamsDone) }) }

type eventServer struct {
	gitv1.UnimplementedEventServiceServer
	r *Router
}

func (s eventServer) StreamRefUpdates(req *gitv1.StreamRefUpdatesRequest, stream gitv1.EventService_StreamRefUpdatesServer) (err error) {
	r := s.r
	ctx, start := stream.Context(), time.Now()
	r.api.streams.Inc()
	defer func() {
		r.api.streams.Dec()
		r.observeAPI(ctx, gitv1.EventService_StreamRefUpdates_FullMethodName, start, err, "")
	}()
	if err := r.draining(); err != nil {
		return err
	}
	var repo *gitv1.Repository
	var org *string
	switch x := req.GetScope().(type) {
	case *gitv1.StreamRefUpdatesRequest_Repository:
		repo = x.Repository
	case *gitv1.StreamRefUpdatesRequest_Org:
		org = &x.Org
	}
	ctx, q, err := s.scope(ctx, repo, org, true, func(ctx context.Context, q EventQuery) error {
		_, err := r.cfg.Store.RefEvents(ctx, q)
		return err
	})
	if err != nil {
		return err
	}
	for _, p := range req.GetRefPrefixes() {
		if p == "" {
			return status.Error(codes.InvalidArgument, "ref_prefixes has an empty prefix")
		}
	}
	cur, err := r.startCursor(ctx, req.GetCursor(), req.GetStartAtNow(), 0)
	if err != nil {
		return err
	}
	return streamEvents(ctx, r, r.refLog, q, cur, eventFeed[RefEvent, gitv1.RefEvent]{
		read: r.cfg.Store.RefEvents,
		seq:  func(e RefEvent) int64 { return e.Seq },
		conv: func(e RefEvent) *gitv1.RefEvent { return refEvent(e, req.GetRefPrefixes()) },
		send: func(events []*gitv1.RefEvent, cursor string) error {
			return stream.Send(&gitv1.StreamRefUpdatesResponse{Events: events, Cursor: cursor})
		},
		what: "ref events",
	})
}

// draining refuses a new stream while the router drains (EndStreams).
func (r *Router) draining() error {
	select {
	case <-r.streamsDone:
		return status.Error(codes.Unavailable, "router draining")
	default:
		return nil
	}
}

// startCursor is where a stream begins: the request's cursor, the horizon (start_at_now), or
// the oldest retained row. A cursor above the horizon is from another database; one whose lo
// is at or below pruned has lost rows to retention. Both are OUT_OF_RANGE.
func (r *Router) startCursor(ctx context.Context, cursor string, now bool, pruned uint64) (eventCursor, error) {
	horizon, err := r.cfg.Store.EventHorizon(ctx)
	if err != nil {
		return eventCursor{}, r.apiInternal(ctx, "event horizon", err)
	}
	switch {
	case cursor != "":
		cur, err := decodeEventCursor(cursor)
		if err != nil {
			return cur, err
		}
		if cur.Hi > horizon {
			return cur, status.Error(codes.OutOfRange, "cursor is not from this cluster's history; resync and start again from start_at_now")
		}
		if pruned > 0 && cur.Lo <= pruned {
			return cur, status.Error(codes.OutOfRange, "cursor is past retention; resync and start again from start_at_now")
		}
		return cur, nil
	case now:
		return eventCursor{Lo: horizon, Hi: horizon}, nil
	case pruned > 0:
		return eventCursor{Lo: pruned + 1, Hi: pruned + 1}, nil
	}
	return eventCursor{}, nil
}

// eventFeed is what streamEvents needs of one outbox: reading a batch's rows of a scope,
// each row's position, its message (nil when a filter drops it), and sending a response.
type eventFeed[R, E any] struct {
	read func(context.Context, EventQuery) ([]R, error)
	seq  func(R) int64
	conv func(R) *E
	send func(events []*E, cursor string) error
	// batch, when set, is called as each new batch begins; an error ends the stream.
	batch func(ctx context.Context, cur eventCursor) error
	what  string
}

// streamEvents sends the rows of q's scope after cur, then keeps the stream open and sends
// new ones as they commit, woken by w (M5.E1).
func streamEvents[R, E any](ctx context.Context, r *Router, w *wake, q EventQuery, cur eventCursor, f eventFeed[R, E]) error {
	// The first response carries the starting cursor, so a consumer that started now has a
	// position to save before any event.
	if err := f.send(nil, cur.encode()); err != nil {
		return err
	}
	sent, lastSend := cur, time.Now()
	poll := r.cfg.EventPoll
	if poll <= 0 {
		poll = time.Second
	}
	for {
		woken := w.C() // before reading, so a commit during the read isn't missed
		var events []*E
		idle := false
		if cur.Lo == cur.Hi {
			h, err := r.cfg.Store.EventHorizon(ctx)
			if err != nil {
				return r.apiErr(ctx, "event horizon", err)
			}
			if h > cur.Hi {
				cur = eventCursor{Lo: cur.Lo, Hi: h}
				if f.batch != nil {
					if err := f.batch(ctx, cur); err != nil {
						return err
					}
				}
			} else {
				idle = true
			}
		} else {
			q.Lo, q.Hi, q.After = cur.Lo, cur.Hi, cur.Seq
			rows, err := f.read(ctx, q)
			if errors.Is(err, ErrForbidden) {
				return status.Error(codes.PermissionDenied, "every org's events need a site admin")
			}
			if err != nil {
				return r.apiErr(ctx, f.what, err)
			}
			for _, e := range rows {
				cur.Seq = f.seq(e)
				if ev := f.conv(e); ev != nil {
					events = append(events, ev)
				}
			}
			if len(rows) < q.Limit {
				cur = eventCursor{Lo: cur.Hi, Hi: cur.Hi} // the batch is done
			}
		}
		if len(events) > 0 || (cur != sent && time.Since(lastSend) >= eventIdle) {
			if err := f.send(events, cur.encode()); err != nil {
				return err
			}
			sent, lastSend = cur, time.Now()
		}
		if !idle {
			continue
		}
		// Caught up. A NOTIFY wakes the stream; the poll covers rows held back behind an
		// older transaction that sends none, and a lost listener connection.
		t := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-r.streamsDone:
			t.Stop()
			return status.Error(codes.Unavailable, "router draining; resume from your cursor")
		case <-woken:
		case <-t.C:
		}
		t.Stop()
	}
}

// scope authorizes a stream's or list's scope (one repo, an org by name, or every org) and
// returns the query for it. readers lets a repo's readers have the repo; without it, a repo
// needs an admin of its org. probe asks the store whether the caller may read every org: it
// is called with an empty range, so it reads nothing.
func (s eventServer) scope(ctx context.Context, repoScope *gitv1.Repository, orgScope *string, readers bool,
	probe func(context.Context, EventQuery) error) (context.Context, EventQuery, error) {
	r := s.r
	ctx, p, err := r.apiAuthenticate(ctx)
	if err != nil {
		return ctx, EventQuery{}, err
	}
	q := EventQuery{Actor: p, Limit: eventPage}
	orgAdmin := func(org int64) (bool, error) {
		if p.OrgLimit != 0 && p.OrgLimit != org {
			return false, nil
		}
		admin, err := r.cfg.Store.OrgAdmin(ctx, p, org)
		if err != nil {
			return false, r.apiInternal(ctx, "org admin", err)
		}
		return admin, nil
	}
	switch {
	case repoScope != nil:
		ctx, repo, err := r.apiRepo(ctx, p, repoScope, auth.Read)
		if err != nil {
			return ctx, q, err
		}
		if !readers {
			admin, err := orgAdmin(repo.Org)
			if err != nil {
				return ctx, q, err
			}
			if !admin {
				return ctx, q, status.Error(codes.PermissionDenied, "a repository's git access needs an admin of its org")
			}
		}
		q.Org, q.Repo = repo.Org, repo.ID
	case orgScope != nil:
		if p == nil {
			return ctx, q, apiHidden(p, "org")
		}
		org, err := r.cfg.Store.OrgByName(ctx, *orgScope)
		if errors.Is(err, ErrNotFound) {
			return ctx, q, apiHidden(p, "org")
		}
		if err != nil {
			return ctx, q, r.apiInternal(ctx, "resolve org", err)
		}
		admin, err := orgAdmin(org)
		if err != nil {
			return ctx, q, err
		}
		if !admin {
			return ctx, q, apiHidden(p, "org")
		}
		q.Org = org
	default:
		if p == nil {
			return ctx, q, status.Error(codes.Unauthenticated, "credentials required")
		}
		// The store checks for a site admin before it reads; an empty range asks it now,
		// before the first response.
		err := probe(ctx, EventQuery{Actor: p, Limit: 1})
		if p.OrgLimit != 0 || errors.Is(err, ErrForbidden) {
			return ctx, q, status.Error(codes.PermissionDenied, "every org's events need a site admin")
		}
		if err != nil {
			return ctx, q, r.apiInternal(ctx, "every org's events", err)
		}
	}
	return ctx, q, nil
}

// apiErr maps an error from a call made mid-stream: the client going away is not ours.
func (r *Router) apiErr(ctx context.Context, what string, err error) error {
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	return r.apiInternal(ctx, what, err)
}

// refEvent converts a row, keeping the updates under prefixes; nil when none is left.
func refEvent(e RefEvent, prefixes []string) *gitv1.RefEvent {
	ev := &gitv1.RefEvent{
		RepositoryId: int64(e.Repo), OrgId: e.Org, Generation: int64(e.Generation),
		PrincipalId: e.Principal, ActingForPrincipalId: e.ActingFor, AuthMethod: e.AuthMethod, CommittedAt: timestamppb.New(e.CommittedAt),
		TransactionId: e.TxID, Via: e.Via, IdempotencyKey: e.IdempotencyKey,
	}
	for _, u := range e.Updates {
		switch {
		case u.IsHead():
			// A HEAD change (SetHead) passes any prefix filter: it moves the default branch.
			ev.Head = u.Head
		case hasPrefix(u.Name, prefixes):
			ev.Updates = append(ev.Updates, &gitv1.RefUpdate{Name: u.Name, OldTarget: u.Old, NewTarget: u.New})
		}
	}
	if len(ev.Updates) == 0 && ev.Head == "" {
		return nil
	}
	return ev
}
