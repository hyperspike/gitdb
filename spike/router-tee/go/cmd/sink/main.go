// Command sink is a stand-in for gitdb-node's Prepare/Apply. It is shared by
// both routers so the router is the only variable in the spike.
package main

import (
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"

	"context"

	pb "github.com/hyperspike/gitdb/spike/routertee/sinkpb"
	"google.golang.org/grpc"
)

const window = 64 << 20

type server struct {
	pb.UnimplementedSinkServer
	dir  string
	keep bool
}

func (s *server) Prepare(stream grpc.ClientStreamingServer[pb.PrepareRequest, pb.PrepareResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	hdr := first.GetHeader()
	if hdr == nil {
		return errors.New("first message must be a header")
	}

	h := sha256.New()
	var w io.Writer = h
	var f *os.File
	if hdr.Mode != pb.Mode_MODE_DISCARD {
		f, err = os.Create(filepath.Join(s.dir, hdr.Txid+".pack"))
		if err != nil {
			return err
		}
		defer f.Close()
		if !s.keep {
			defer os.Remove(f.Name())
		}
		w = io.MultiWriter(h, f)
	}

	var n uint64
	for {
		req, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		c := req.GetChunk()
		if _, err := w.Write(c); err != nil {
			return err
		}
		n += uint64(len(c))
	}

	if hdr.Mode == pb.Mode_MODE_FSYNC {
		if err := f.Sync(); err != nil {
			return err
		}
		if err := syncDir(s.dir); err != nil {
			return err
		}
	}
	return stream.SendAndClose(&pb.PrepareResponse{Sha256: h.Sum(nil), Bytes: n})
}

func (s *server) Apply(_ context.Context, req *pb.ApplyRequest) (*pb.ApplyResponse, error) {
	// Deliberately trivial: we are measuring transport/router queueing, not
	// update-ref or PostgreSQL.
	return &pb.ApplyResponse{Generation: req.Generation}, nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func main() {
	addr := flag.String("addr", "127.0.0.1:9001", "listen address")
	dir := flag.String("dir", "", "incoming directory (required)")
	keep := flag.Bool("keep", false, "keep pack files after Prepare (default: delete to save disk)")
	flag.Parse()
	if *dir == "" {
		log.Fatal("-dir is required")
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		log.Fatal(err)
	}

	lis, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	srv := grpc.NewServer(
		grpc.InitialWindowSize(window),
		grpc.InitialConnWindowSize(window),
		grpc.MaxRecvMsgSize(8<<20),
	)
	pb.RegisterSinkServer(srv, &server{dir: *dir, keep: *keep})
	fmt.Fprintf(os.Stderr, "sink listening on %s, dir %s\n", *addr, *dir)
	log.Fatal(srv.Serve(lis))
}
