// Package router owns admission, the push tee, quorum, commit, read routing and drain (design §2,
// §4). It depends on transport.NodeClient and store, never on gRPC or pgx types directly (design
// §10.2).
package router
