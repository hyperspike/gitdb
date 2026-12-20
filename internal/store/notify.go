package store

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/failpoint"
)

// AuthzChannel is the channel 0008_authz_notify notifies on.
const AuthzChannel = "gitdb_authz"

// AuthzListener keeps one connection LISTENing on gitdb_authz and hands each event to
// OnEvent (design §11.4). Every time it (re)connects it calls OnConnect first: anything that
// changed while it wasn't listening was missed, so callers flush their caches (F31).
type AuthzListener struct {
	Pool      *pgxpool.Pool
	Log       *slog.Logger
	OnEvent   func(auth.AuthzEvent)
	OnConnect func()
	// MaxBackoff caps the wait between reconnects; 0 means 5s.
	MaxBackoff time.Duration
}

// Run listens until ctx ends.
func (l *AuthzListener) Run(ctx context.Context) error {
	return listenLoop(ctx, l.Pool, l.Log, AuthzChannel, l.MaxBackoff, "authz listener: connection lost; caches flush on reconnect",
		func(ctx context.Context) error { return failpoint.Inject(ctx, failpoint.RouterAuthzListen) },
		l.OnConnect, func(payload string) { l.OnEvent(auth.ParseAuthzEvent(payload)) })
}

// RefLogListener LISTENs on gitdb_ref_log and calls Wake for each notification, and on
// every (re)connect, since commits may have been missed while it wasn't listening (M5.E1).
type RefLogListener struct {
	Pool *pgxpool.Pool
	Log  *slog.Logger
	Wake func()
}

// Run listens until ctx ends.
func (l *RefLogListener) Run(ctx context.Context) error {
	return listenLoop(ctx, l.Pool, l.Log, RefLogChannel, 0, "ref_log listener: connection lost; event streams poll until it is back",
		nil, l.Wake, func(string) { l.Wake() })
}

// listenLoop keeps one connection LISTENing on channel, reconnecting with backoff up to
// maxWait (0: 5s). before runs ahead of every connect; onConnect after each LISTEN.
func listenLoop(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, channel string, maxWait time.Duration, lost string,
	before func(context.Context) error, onConnect func(), onPayload func(string)) error {
	if maxWait <= 0 {
		maxWait = 5 * time.Second
	}
	wait := 100 * time.Millisecond
	for ctx.Err() == nil {
		err := listenOnce(ctx, pool, channel, before, onConnect, onPayload)
		if ctx.Err() != nil {
			return nil
		}
		log.WarnContext(ctx, lost, "err", err, "retry_in", wait)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		wait = min(2*wait, maxWait)
	}
	return nil
}

func listenOnce(ctx context.Context, pool *pgxpool.Pool, channel string, before func(context.Context) error, onConnect func(), onPayload func(string)) error {
	if before != nil {
		if err := before(ctx); err != nil {
			return err
		}
	}
	pc, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	// The connection is ours for good; it never goes back to the pool with LISTEN on it.
	conn := pc.Hijack()
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	if _, err := conn.Exec(ctx, "LISTEN "+channel); err != nil {
		return err
	}
	if onConnect != nil {
		onConnect()
	}
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		onPayload(n.Payload)
	}
}
