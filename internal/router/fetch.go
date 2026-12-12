package router

import (
	"context"
	"errors"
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
func (r *Router) pickReplica(ctx context.Context, repo Repo) (transport.NodeID, transport.Generation, error) {
	deadline := time.Now().Add(r.cfg.ReadWait)
	for {
		gen, reps, err := r.cfg.Store.Replicas(ctx, repo)
		if err != nil {
			return "", 0, err
		}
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
func (r *Router) uploadPack(ctx context.Context, repo Repo, gitProtocol string, advertise bool, in io.Reader, out io.Writer) error {
	node, gen, err := r.pickReplica(ctx, repo)
	if err != nil {
		return err
	}
	cl, err := r.cfg.Nodes.Get(node)
	if err != nil {
		return err
	}
	r.track(node, 1)
	defer r.track(node, -1)
	rw, err := cl.UploadPack(ctx, transport.UploadPackHeader{Repo: repo.ID, GitProtocol: gitProtocol, MinGeneration: gen, AdvertiseRefs: advertise})
	if err != nil {
		return err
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
	if werr := <-errc; cerr == nil {
		cerr = werr
	}
	return cerr
}
