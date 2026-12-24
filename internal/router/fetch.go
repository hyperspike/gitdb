package router

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"slices"
	"strconv"
	"time"

	"github.com/hyperspike/gitdb/internal/transport"
)

// errNoReplica means no live replica can serve the repo.
var errNoReplica = errors.New("router: no replica available")

// pickReplica chooses where to serve a read (design §6 steps 1–2). It waits up to read_wait
// for a current replica, then falls back to the live replica with the highest generation and
// counts a freshness violation. The returned generation is the one the node must be at.
//
// read_wait and the poll are latency bounds, so they use real time; the injected clock is for
// TTLs and grace periods, which tests move by hand.
func (r *Router) pickReplica(ctx context.Context, repo Repo, skip map[transport.NodeID]bool) (transport.NodeID, transport.Generation, error) {
	deadline := time.Now().Add(r.cfg.ReadWait)
	for {
		gen, reps, err := r.cfg.Store.Replicas(ctx, repo)
		if err != nil {
			return "", 0, err
		}
		reps = slices.DeleteFunc(reps, func(rep Replica) bool { return skip[rep.Node] })
		if cur := r.currentReplicas(reps, gen); len(cur) > 0 {
			return r.choose(repo.ID, cur), gen, nil
		}
		if !time.Now().Before(deadline) {
			var best *Replica
			for i := range reps {
				rep := &reps[i]
				if rep.State == "healthy" && r.live(*rep) && (best == nil || rep.Applied > best.Applied) {
					best = rep
				}
			}
			if best == nil {
				return "", 0, errNoReplica
			}
			r.m.freshness.Inc()
			r.cfg.Log.WarnContext(ctx, "serving a read behind repos.generation", "node", best.Node,
				"applied", best.Applied, "generation", gen)
			return best.Node, best.Applied, nil
		}
		select {
		case <-ctx.Done():
			return "", 0, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// choose takes the repo's hash replica for page-cache locality unless it is more than
// read_locality_slack busier than the least loaded one (design §6 step 1).
func (r *Router) choose(repo transport.RepoID, cur []Replica) transport.NodeID {
	slices.SortFunc(cur, func(a, b Replica) int {
		if a.Node < b.Node {
			return -1
		}
		if a.Node > b.Node {
			return 1
		}
		return 0
	})
	h := fnv.New32a()
	_, _ = h.Write([]byte(strconv.FormatInt(int64(repo), 10)))
	pick := cur[h.Sum32()%uint32(len(cur))] // #nosec G115 -- len is small and positive
	r.mu.Lock()
	defer r.mu.Unlock()
	load := func(rep Replica) int {
		return max(r.inflight[rep.Node], int(rep.ActiveUploadPacks)) + int(rep.BulkQueueDepth)
	}
	least := pick
	for _, rep := range cur {
		if load(rep) < load(least) {
			least = rep
		}
	}
	if load(pick) > load(least)+r.cfg.LocalitySlack {
		return least.Node
	}
	return pick.Node
}

func (r *Router) track(node transport.NodeID, d int) {
	r.mu.Lock()
	r.inflight[node] += d
	r.mu.Unlock()
}

// uploadPack runs one stateless upload-pack exchange on a chosen replica: in is the request
// body (nil for the advertisement), out the response.
//
// If the chosen node can't be reached when the stream opens, nothing has been sent yet, so
// the read moves to another replica (M2.L2); that failure also counts towards the node's
// circuit breaker.
func (r *Router) uploadPack(ctx context.Context, repo Repo, gitProtocol string, advertise bool, in io.Reader, out io.Writer) error {
	_, err := r.uploadPackAny(ctx, repo, transport.UploadPackHeader{GitProtocol: gitProtocol, AdvertiseRefs: advertise}, in, out)
	return err
}

// uploadPackAny runs one upload-pack exchange on a replica it picks, moving to another if the
// first can't be opened, and returns the replica and generation it used. hdr's Repo and
// MinGeneration are filled in.
func (r *Router) uploadPackAny(ctx context.Context, repo Repo, hdr transport.UploadPackHeader, in io.Reader, out io.Writer) (p pinned, err error) {
	kind := "fetch"
	if hdr.AdvertiseRefs {
		kind = "advertise"
	}
	op, in, out := r.beginRead(ctx, kind, repo, hdr.GitProtocol, in, out)
	ctx = op.ctx
	defer func() { r.endRead(op, p.node, p.gen, err) }()
	skip := map[transport.NodeID]bool{}
	for {
		node, gen, err := r.pickReplica(ctx, repo, skip)
		if err != nil {
			if len(skip) > 0 && errors.Is(err, errNoReplica) {
				return pinned{}, fmt.Errorf("%w: every replica failed", transport.ErrUnavailable)
			}
			return pinned{}, err
		}
		hdr.Repo, hdr.MinGeneration = repo.ID, gen
		err = r.uploadPackOn(ctx, node, hdr, in, out)
		if errors.Is(err, errOpen) && countsAgainstNode(err) && ctx.Err() == nil {
			r.cfg.Log.WarnContext(ctx, "read failed to open on a replica; trying another", "node", node, "err", err)
			skip[node] = true
			r.m.retries.Inc()
			continue
		}
		return pinned{node: node, gen: gen}, err
	}
}

// pinned is the replica an SSH session reads from for its whole life (M3.S1).
type pinned struct {
	node transport.NodeID
	gen  transport.Generation
}

// errOpen marks a failure before any byte of the response was written.
var errOpen = errors.New("router: upload-pack did not open")

// With hdr.Stateful the input is a live connection that stays open after git upload-pack is
// done with it, so the exchange ends with the output and the input copy is abandoned; the
// caller's closing of in ends it.
func (r *Router) uploadPackOn(ctx context.Context, node transport.NodeID, hdr transport.UploadPackHeader, in io.Reader, out io.Writer) error {
	cl, err := r.cfg.Nodes.Get(node)
	if err != nil {
		return fmt.Errorf("%w: %w", errOpen, err)
	}
	r.track(node, 1)
	defer r.track(node, -1)
	rw, err := cl.UploadPack(ctx, hdr)
	if err != nil {
		return fmt.Errorf("%w: %w", errOpen, err)
	}
	errc := make(chan error, 1)
	go func() {
		var err error
		if in != nil {
			_, err = io.Copy(rw, in)
		}
		errc <- errors.Join(err, rw.Close())
	}()
	_, cerr := io.Copy(out, rw)
	if hdr.Stateful {
		_ = rw.Close()
		return cerr
	}
	if werr := <-errc; cerr == nil {
		cerr = werr
	}
	return cerr
}

// readOutcome classes a read's error: ok, unavailable or error.
func readOutcome(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, transport.ErrUnavailable) || errors.Is(err, errNoReplica):
		return "unavailable"
	default:
		return "error"
	}
}

// observeRead records one upload-pack exchange for the read-path metrics.
func (r *Router) observeRead(kind string, start time.Time, err error) {
	r.m.reads.WithLabelValues(kind, readOutcome(err)).Inc()
	r.m.readTime.WithLabelValues(kind).Observe(r.cfg.Clock.Since(start).Seconds())
}
