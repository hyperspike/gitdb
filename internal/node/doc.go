// Package node owns the storage node: quarantine, promote, apply, per-repo locks and the separate
// control and bulk listeners (design §3, §10.2). It depends on transport and store abstractions,
// never on gRPC or pgx types directly.
package node
