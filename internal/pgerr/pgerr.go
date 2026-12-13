// Package pgerr classifies PostgreSQL errors for callers that answer clients.
package pgerr

import (
	"context"
	"errors"
	"net"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Unavailable reports whether err means PostgreSQL could not be reached or could not take
// writes for now: no connection, a connection lost, a server shutting down, or a standby
// that is not yet the primary. During a failover (F12) these last as long as the failover,
// and a client should be told to retry (plan §8), not that something is broken.
func Unavailable(err error) bool {
	if err == nil {
		return false
	}
	var ce *pgconn.ConnectError
	if errors.As(err, &ce) || pgconn.SafeToRetry(err) || pgconn.Timeout(err) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch {
		case strings.HasPrefix(pe.Code, "08"): // connection exception
			return true
		case pe.Code == "57P01", pe.Code == "57P02", pe.Code == "57P03": // shutdown, crash, starting up
			return true
		case pe.Code == "25006": // read-only transaction: a standby
			return true
		}
		return false
	}
	var ne net.Error
	return errors.As(err, &ne)
}
