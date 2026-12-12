package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"

	"golang.org/x/sync/errgroup"

	"github.com/hyperspike/gitdb/internal/config"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/store/db"
	"github.com/hyperspike/gitdb/internal/telemetry"
	"github.com/hyperspike/gitdb/internal/transport"
	tgrpc "github.com/hyperspike/gitdb/internal/transport/grpc"
)

// NodeDeps are the node's extra dependencies.
type NodeDeps struct {
	Deps
	// Handler serves the node API; nil runs the real node (node.Node).
	Handler transport.NodeServer
	// Control and Bulk are the node's listeners; nil listens on the configured addresses.
	Control, Bulk net.Listener
}

// RunNode runs gitdb-node until ctx ends (design §3, §7.1, §10.1): it registers in the nodes
// table, heartbeats, and serves the control and bulk listeners.
func RunNode(ctx context.Context, cfg config.Node, d NodeDeps) error {
	instance := instanceName(cfg.Common, cfg.NodeID)
	d.defaults("gitdb-node", instance, cfg.Common)
	log := d.Log
	ctl, bulk := d.Control, d.Bulk
	var err error
	if ctl == nil {
		if ctl, err = net.Listen("tcp", cfg.ControlListen); err != nil {
			return fmt.Errorf("listen control: %w", err)
		}
	}
	if bulk == nil {
		if bulk, err = net.Listen("tcp", cfg.BulkListen); err != nil {
			_ = ctl.Close()
			return fmt.Errorf("listen bulk: %w", err)
		}
	}
	if fs, err := node.FSType(cfg.DataDir); err == nil && fs != "xfs" {
		log.WarnContext(ctx, "data_dir is not on XFS; production nodes should use XFS (design §3)",
			"data_dir", cfg.DataDir, "fs", fs)
	}
	advertise := func(configured string, l net.Listener) string {
		if configured != "" {
			return configured
		}
		return l.Addr().String()
	}

	pool, err := openStore(ctx, cfg.Common, log)
	if err != nil {
		_, _ = ctl.Close(), bulk.Close()
		return err
	}
	defer pool.Close()

	rpc := telemetry.NewRPCMetrics(d.Registry, "server")
	opts := tgrpc.ServerOptions{
		BulkStreamWindow: int32Size(cfg.BulkStreamWindow), BulkConnWindow: int32Size(cfg.BulkConnWindow),
		Options: rpc.ServerOptions(),
	}
	if files := tlsFiles(cfg.TLS); !files.Empty() {
		if opts.TLS, err = tgrpc.ServerTLS(files); err != nil {
			_, _ = ctl.Close(), bulk.Close()
			return err
		}
	}
	load := func() (int32, int32) { return 0, 0 }
	if d.Handler == nil {
		git, err := gitexec.New(ctx, gitexec.Options{Home: filepath.Join(cfg.DataDir, "home"), Nice: true})
		if err != nil {
			_, _ = ctl.Close(), bulk.Close()
			return err
		}
		n, err := node.New(node.Config{
			ID: transport.NodeID(cfg.NodeID), DataDir: cfg.DataDir, Git: git, Log: log,
			Store:          NewNodeStore(db.New(pool), cfg.NodeID),
			PrepareWorkers: cfg.PrepareWorkersPerDisk, MaxInputSize: int64(cfg.MaxPackInputSize),
		})
		if err != nil {
			_, _ = ctl.Close(), bulk.Close()
			return err
		}
		v := git.Version()
		log.InfoContext(ctx, "git ready", "version", fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]))
		d.Handler, load = n, n.Load
	}
	srv := tgrpc.NewServer(d.Handler, opts)

	hb := &node.Heartbeater{
		ID: cfg.NodeID, ControlAddr: advertise(cfg.ControlAdvertise, ctl), BulkAddr: advertise(cfg.BulkAdvertise, bulk),
		Store: db.New(pool), Clock: d.Clock, Interval: cfg.HeartbeatInterval.D(), Log: log,
		Load: func() (node.Load, error) {
			l, err := node.DiskLoad(cfg.DataDir)
			l.ActiveUploadPacks, l.BulkQueueLen = load()
			return l, err
		},
	}
	state, err := hb.Register(ctx)
	if err != nil {
		_, _ = ctl.Close(), bulk.Close()
		return err
	}
	log.InfoContext(ctx, "node registered", "node_id", cfg.NodeID, "state", state,
		"control_addr", hb.ControlAddr, "bulk_addr", hb.BulkAddr)

	h := &health{}
	g, gctx := errgroup.WithContext(ctx)
	if err := common(gctx, g, "gitdb-node", instance, cfg.Common, d.Deps, h); err != nil {
		_, _ = ctl.Close(), bulk.Close()
		return err
	}
	g.Go(func() error { return srv.Serve(ctl, bulk) })
	g.Go(func() error {
		<-gctx.Done()
		if errors.Is(context.Cause(ctx), ErrKilled) {
			srv.Stop() // a crash: drop connections, no drain
		} else {
			srv.GracefulStop()
		}
		return nil
	})
	g.Go(func() error { return hb.Run(gctx) })
	h.ready.Store(true)
	d.Ready()
	err = g.Wait()
	log.InfoContext(context.WithoutCancel(ctx), "node stopped", "err", err)
	if ctx.Err() != nil {
		return nil // a requested stop
	}
	return err
}
