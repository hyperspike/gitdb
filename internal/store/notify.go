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
	maxWait := l.MaxBackoff
	if maxWait <= 0 {
		maxWait = 5 * time.Second
	}
	wait := 100 * time.Millisecond
	for ctx.Err() == nil {
		err := l.listen(ctx)
		if ctx.Err() != nil {
			return nil
		}
		l.Log.WarnContext(ctx, "authz listener: connection lost; caches flush on reconnect", "err", err, "retry_in", wait)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		wait = min(2*wait, maxWait)
	}
	return nil
}

func (l *AuthzListener) listen(ctx context.Context) error {
	if err := failpoint.Inject(ctx, failpoint.RouterAuthzListen); err != nil {
		return err
	}
	pc, err := l.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	// The connection is ours for good; it never goes back to the pool with LISTEN on it.
	conn := pc.Hijack()
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	if _, err := conn.Exec(ctx, "LISTEN "+AuthzChannel); err != nil {
		return err
	}
	if l.OnConnect != nil {
		l.OnConnect()
	}
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		l.OnEvent(auth.ParseAuthzEvent(n.Payload))
	}
}
