package app

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/hyperspike/gitdb/internal/config"
	"github.com/hyperspike/gitdb/internal/store/db"
	"github.com/hyperspike/gitdb/internal/telemetry"
	"github.com/hyperspike/gitdb/internal/transport"
	tgrpc "github.com/hyperspike/gitdb/internal/transport/grpc"
)

// RouterDeps are the router's extra dependencies.
type RouterDeps struct {
	Deps
	// Dialer connects to nodes; nil uses gRPC with the configured TLS. Tests wrap it with the
	// faulty transport.
	Dialer transport.Dialer
	// OnRegistry, when set, receives the router's node registry once it is populated.
	OnRegistry func(*transport.Registry)
}

// RouterDialer is the production dialer for a router or reconciler.
func RouterDialer(c config.Common, controlTimeout, reconnectMax time.Duration, stream, conn config.Size, rpc *telemetry.RPCMetrics) (transport.Dialer, error) {
	o := tgrpc.ClientOptions{
		ControlTimeout: controlTimeout, ReconnectMax: reconnectMax, BulkStreamWindow: int32Size(stream), BulkConnWindow: int32Size(conn),
		DialOptions: rpc.DialOptions(),
	}
	if files := tlsFiles(c.TLS); !files.Empty() {
		creds, err := tgrpc.ClientTLS(files)
		if err != nil {
			return nil, err
		}
		o.TLS = creds
	}
	return tgrpc.Dialer(o), nil
}

// NodeSource lists the nodes that aren't dead, from the nodes table.
func NodeSource(pool *pgxpool.Pool) transport.Source {
	q := db.New(pool)
	return func(ctx context.Context) ([]transport.NodeAddr, error) {
		rows, err := q.ListNodes(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]transport.NodeAddr, 0, len(rows))
		for _, r := range rows {
			if r.State == "dead" {
				continue
			}
			out = append(out, transport.NodeAddr{ID: transport.NodeID(r.ID), ControlAddr: r.ControlAddr, BulkAddr: r.BulkAddr})
		}
		return out, nil
	}
}

// registryRefresh is how often a router re-reads the nodes table. Address changes are rare;
// liveness comes from heartbeats and breakers, not from this.
func registryRefresh(heartbeatTTL time.Duration) time.Duration {
	return max(heartbeatTTL/6, time.Second)
}

// RunRouter runs gitdb-router until ctx ends. In M0 it connects to PostgreSQL, keeps a node
// registry, and serves health and metrics; the git front door arrives in M1.
func RunRouter(ctx context.Context, cfg config.Router, d RouterDeps) error {
	instance := instanceName(cfg.Common, "router")
	d.defaults("gitdb-router", instance, cfg.Common)
	log := d.Log

	pool, err := openStore(ctx, cfg.Common, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	if d.Dialer == nil {
		rpc := telemetry.NewRPCMetrics(d.Registry, "client")
		if d.Dialer, err = RouterDialer(cfg.Common, cfg.ControlRPCTimeout.D(), cfg.ReconnectMax.D(), cfg.BulkStreamWindow, cfg.BulkConnWindow, rpc); err != nil {
			return err
		}
	}
	reg := transport.NewRegistry(NodeSource(pool), d.Dialer)
	defer func() { _ = reg.Close() }()
	if err := reg.Refresh(ctx); err != nil {
		log.WarnContext(ctx, "node registry incomplete", "err", err)
	}
	if d.OnRegistry != nil {
		d.OnRegistry(reg)
	}

	h := &health{}
	g, gctx := errgroup.WithContext(ctx)
	if err := common(gctx, g, "gitdb-router", instance, cfg.Common, d.Deps, h); err != nil {
		return err
	}
	g.Go(func() error {
		t := d.Clock.NewTicker(registryRefresh(cfg.HeartbeatTTL.D()))
		defer t.Stop()
		for {
			select {
			case <-gctx.Done():
				return nil
			case <-t.Chan():
				if err := reg.Refresh(gctx); err != nil && gctx.Err() == nil {
					log.WarnContext(gctx, "node registry refresh", "err", err)
				}
			}
		}
	})
	h.ready.Store(true)
	d.Ready()
	err = g.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return err
}
