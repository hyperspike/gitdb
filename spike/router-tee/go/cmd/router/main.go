// Command router is the Go half of the router tee spike: accept a pack over
// HTTP, hash it, and tee it to N sinks over gRPC client streams with a bounded
// per-sink buffer. A sink whose buffer stays full for -drop-after is dropped
// (design §5.1 step 3). The push succeeds if at least -quorum sinks prepare
// with a matching hash.
//
// Endpoints:
//
//	POST /push?mode=fsync|write|discard   body = pack bytes
//	POST /apply                           fan out Apply to every sink (control RPC)
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/hyperspike/gitdb/spike/routertee/sinkpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

const (
	chunkSize = 1 << 20
	window    = 64 << 20
)

// ---- transport (design §10.2 shape, trimmed to what the spike exercises) ----

type PackWriter interface {
	// Offer hands over a chunk (the writer owns one reference until sent). It
	// blocks at most d when the buffer is full and reports false on timeout.
	Offer(c *chunk, t *time.Timer, d time.Duration) bool
	CloseAndVerify() (prepared, error)
	Drop()
}

type prepared struct {
	sha   []byte
	bytes uint64
}

type nodeClient struct {
	name string
	bulk pb.SinkClient // dedicated ClientConn: tuned windows
	ctrl pb.SinkClient // dedicated ClientConn: never queues behind bulk
}

func dial(addr string) (*nodeClient, error) {
	bulk, err := grpc.NewClient(addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithInitialWindowSize(window),
		grpc.WithInitialConnWindowSize(window),
		grpc.WithWriteBufferSize(1<<20),
		grpc.WithDefaultCallOptions(grpc.MaxCallSendMsgSize(8<<20)),
	)
	if err != nil {
		return nil, err
	}
	ctrl, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	return &nodeClient{name: addr, bulk: pb.NewSinkClient(bulk), ctrl: pb.NewSinkClient(ctrl)}, nil
}

func (n *nodeClient) Apply(ctx context.Context, repo string, gen uint64) error {
	_, err := n.ctrl.Apply(ctx, &pb.ApplyRequest{Repo: repo, Generation: gen})
	return err
}

// Prepare opens the client stream and starts a sender goroutine fed by a
// bounded channel of chunks.
func (n *nodeClient) Prepare(ctx context.Context, hdr *pb.PrepareHeader, bufChunks int) (PackWriter, error) {
	ctx, cancel := context.WithCancel(ctx)
	stream, err := n.bulk.Prepare(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	if err := stream.Send(&pb.PrepareRequest{Msg: &pb.PrepareRequest_Header{Header: hdr}}); err != nil {
		cancel()
		return nil, err
	}
	w := &grpcPackWriter{ch: make(chan *chunk, bufChunks), cancel: cancel, done: make(chan struct{})}
	go w.run(stream)
	return w, nil
}

type grpcPackWriter struct {
	ch     chan *chunk
	cancel context.CancelFunc
	done   chan struct{}
	res    prepared
	err    error
	closed bool
}

func (w *grpcPackWriter) run(stream grpc.ClientStreamingClient[pb.PrepareRequest, pb.PrepareResponse]) {
	defer close(w.done)
	var sendErr error
	msg := &pb.PrepareRequest{}
	body := &pb.PrepareRequest_Chunk{}
	msg.Msg = body
	for c := range w.ch {
		if sendErr == nil {
			body.Chunk = c.b
			sendErr = stream.Send(msg) // serialises synchronously; safe to release after
		}
		c.release()
	}
	if sendErr != nil {
		w.err = sendErr
		return
	}
	resp, err := stream.CloseAndRecv()
	if err != nil {
		w.err = err
		return
	}
	w.res = prepared{sha: resp.Sha256, bytes: resp.Bytes}
}

func (w *grpcPackWriter) Offer(c *chunk, t *time.Timer, d time.Duration) bool {
	select {
	case w.ch <- c:
		return true
	default:
	}
	t.Reset(d)
	select {
	case w.ch <- c:
		if !t.Stop() {
			<-t.C
		}
		return true
	case <-t.C:
		return false
	}
}

func (w *grpcPackWriter) CloseAndVerify() (prepared, error) {
	if !w.closed {
		w.closed = true
		close(w.ch)
	}
	<-w.done
	w.cancel()
	return w.res, w.err
}

func (w *grpcPackWriter) Drop() {
	w.cancel()
	if !w.closed {
		w.closed = true
		close(w.ch)
	}
}

// ---- pooled, ref-counted chunks: one read buffer shared by all sinks ----

type chunk struct {
	b    []byte
	refs atomic.Int32
	buf  *[]byte
}

var pool = sync.Pool{New: func() any { b := make([]byte, chunkSize); return &b }}

func (c *chunk) release() {
	if c.refs.Add(-1) == 0 {
		pool.Put(c.buf)
	}
}

// ---- router ----

type router struct {
	nodes     []*nodeClient
	quorum    int
	bufChunks int
	dropAfter time.Duration
	gen       atomic.Uint64
}

type pushResult struct {
	Bytes    uint64   `json:"bytes"`
	SHA256   string   `json:"sha256"`
	Prepared int      `json:"prepared"`
	Dropped  []string `json:"dropped,omitempty"`
	Failed   []string `json:"failed,omitempty"`
	Millis   int64    `json:"ms"`
}

func parseMode(s string) (pb.Mode, error) {
	switch s {
	case "", "fsync":
		return pb.Mode_MODE_FSYNC, nil
	case "write":
		return pb.Mode_MODE_WRITE, nil
	case "discard":
		return pb.Mode_MODE_DISCARD, nil
	}
	return 0, fmt.Errorf("bad mode %q", s)
}

func txid() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (rt *router) push(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	mode, err := parseMode(r.URL.Query().Get("mode"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	hdr := &pb.PrepareHeader{Txid: txid(), Repo: "spike", Mode: mode}

	type live struct {
		n  *nodeClient
		pw PackWriter
	}
	var sinks []live
	res := pushResult{}
	for _, n := range rt.nodes {
		pw, err := n.Prepare(r.Context(), hdr, rt.bufChunks)
		if err != nil {
			res.Failed = append(res.Failed, n.name+": "+err.Error())
			continue
		}
		sinks = append(sinks, live{n, pw})
	}

	h := sha256.New()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	var readErr error
	for {
		bp := pool.Get().(*[]byte)
		nr, err := io.ReadFull(r.Body, *bp)
		if nr > 0 {
			c := &chunk{b: (*bp)[:nr], buf: bp}
			h.Write(c.b)
			res.Bytes += uint64(nr)
			c.refs.Store(int32(len(sinks)) + 1) // +1 for us
			kept := sinks[:0]
			for _, s := range sinks {
				if s.pw.Offer(c, timer, rt.dropAfter) {
					kept = append(kept, s)
					continue
				}
				c.release() // this sink will never send it
				s.pw.Drop()
				res.Dropped = append(res.Dropped, s.n.name)
			}
			sinks = kept
			c.release()
		} else {
			pool.Put(bp)
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			readErr = err
			break
		}
		if len(sinks) < rt.quorum {
			readErr = errors.New("below quorum during tee")
			break
		}
	}
	if readErr != nil {
		for _, s := range sinks {
			s.pw.Drop()
		}
		http.Error(w, readErr.Error(), http.StatusServiceUnavailable)
		return
	}

	sum := h.Sum(nil)
	res.SHA256 = hex.EncodeToString(sum)
	type verdict struct {
		name string
		p    prepared
		err  error
	}
	vc := make(chan verdict, len(sinks))
	for _, s := range sinks {
		go func() { p, err := s.pw.CloseAndVerify(); vc <- verdict{s.n.name, p, err} }()
	}
	for range sinks {
		v := <-vc
		switch {
		case v.err != nil:
			res.Failed = append(res.Failed, v.name+": "+v.err.Error())
		case !bytes.Equal(v.p.sha, sum) || v.p.bytes != res.Bytes:
			res.Failed = append(res.Failed, v.name+": hash/size mismatch")
		default:
			res.Prepared++
		}
	}
	res.Millis = time.Since(start).Milliseconds()

	status := http.StatusOK
	if res.Prepared < rt.quorum {
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(res)
}

func (rt *router) apply(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	gen := rt.gen.Add(1)
	errc := make(chan error, len(rt.nodes))
	for _, n := range rt.nodes {
		go func() { errc <- n.Apply(ctx, "spike", gen) }()
	}
	var errs []error
	for range rt.nodes {
		if err := <-errc; err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "HTTP listen address")
	sinks := flag.String("sinks", "127.0.0.1:9001,127.0.0.1:9002,127.0.0.1:9003", "comma-separated sink addresses")
	quorum := flag.Int("quorum", 2, "sinks that must prepare")
	bufMiB := flag.Int("buf-mib", 64, "per-sink buffer, MiB")
	dropAfter := flag.Duration("drop-after", 5*time.Second, "drop a sink whose buffer stays full this long")
	flag.Parse()

	rt := &router{quorum: *quorum, bufChunks: *bufMiB * (1 << 20) / chunkSize, dropAfter: *dropAfter}
	for _, a := range strings.Split(*sinks, ",") {
		n, err := dial(a)
		if err != nil {
			log.Fatal(err)
		}
		rt.nodes = append(rt.nodes, n)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /push", rt.push)
	mux.HandleFunc("POST /apply", rt.apply)
	log.Printf("go router on %s -> %s", *addr, *sinks)
	log.Fatal(http.ListenAndServe(*addr, mux))
}
