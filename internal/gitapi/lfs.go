package gitapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
)

const (
	// lfsWalks is how many histories a node walks for pointers at a time, apart from the
	// other reads, which these would hold up.
	lfsWalks = 2
	// lfsBudget bounds one walk.
	lfsBudget = 30 * time.Minute
	// lfsPointerMax is under what a pointer's size is, by the LFS specification.
	lfsPointerMax = 1024
	lfsBatch      = 500
)

// lfsMaxPointers is the most files one call lists; a test lowers it.
var lfsMaxPointers = 1000000

// lfsPointer is a pointer file: the version first, then keys in order, of which only ext-N
// comes before oid. hawser was git-lfs's first name.
var lfsPointer = regexp.MustCompile(`^version https://(?:git-lfs|hawser)\.github\.com/spec/v1\n(?:ext-[^\n]*\n)*oid sha256:([0-9a-f]{64})\nsize ([0-9]{1,18})\n?$`)

// ListLFSPointers implements gitv1.RepositoryServiceServer: rev-list names every blob under
// 1 KiB that a ref reaches, cat-file reads them, and only the pointers are kept.
func (rs repositoryServer) ListLFSPointers(req *gitv1.ListLFSPointersRequest, stream grpc.ServerStreamingServer[gitv1.ListLFSPointersResponse]) error {
	s := rs.s
	if !s.lfsWalks.TryAcquire(1) {
		return status.Error(codes.ResourceExhausted, "the node is walking its most histories for LFS files; retry later")
	}
	defer s.lfsWalks.Release(1)
	ctx, cancel := context.WithTimeout(stream.Context(), lfsBudget)
	defer cancel()
	r, err := s.open(ctx, req.GetHeader(), nil)
	if err != nil {
		return err
	}
	msg := &gitv1.ListLFSPointersResponse{Header: r.header()}
	seen := map[[32]byte]bool{}
	err = s.smallBlobs(ctx, r, func(path string, data []byte) error {
		m := lfsPointer.FindSubmatch(data)
		if m == nil {
			return nil
		}
		var oid [32]byte
		if _, err := hex.Decode(oid[:], m[1]); err != nil || seen[oid] {
			return err
		}
		if len(seen) == lfsMaxPointers {
			msg.Truncated = true
			return errStop
		}
		seen[oid] = true
		size, err := strconv.ParseInt(string(m[2]), 10, 64)
		if err != nil {
			return err
		}
		msg.Pointers = append(msg.Pointers, &gitv1.LFSPointer{Oid: string(m[1]), Size: size, Path: []byte(path)})
		if len(msg.Pointers) < lfsBatch {
			return nil
		}
		err = stream.Send(msg)
		msg = &gitv1.ListLFSPointersResponse{}
		return err
	})
	if err != nil && !errors.Is(err, errStop) {
		return toStatus(err)
	}
	return stream.Send(msg)
}

var errStop = errors.New("enough")

// smallBlobs calls each with every blob under lfsPointerMax bytes that a ref reaches, and a
// path it has. data is each's only for the call. An error of each's ends it.
func (s *Server) smallBlobs(ctx context.Context, r *repo, each func(path string, data []byte) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	idR, idW := io.Pipe()
	outR, outW := io.Pipe()
	walked, read := make(chan error, 1), make(chan error, 1)
	go func() {
		err := s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Stdout: idW, Args: []string{"rev-list", "--objects", "--all",
			fmt.Sprintf("--filter=combine:object:type=blob+blob:limit=%d", lfsPointerMax)}})
		_ = idW.CloseWithError(err)
		walked <- err
	}()
	go func() {
		// rev-list's lines are "<oid> <path>"; %(rest) is the path.
		err := s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Stdin: idR, Stdout: outW,
			Args: []string{"cat-file", "--batch=%(objectname) %(objecttype) %(objectsize) %(rest)"}})
		_ = idR.Close()
		_ = outW.CloseWithError(err)
		read <- err
	}()
	err := eachObject(outR, each)
	if err != nil {
		cancel()
	}
	_ = outR.Close()
	werr, rerr := <-walked, <-read
	// Once one fails, so do the others: the first is why.
	for _, e := range []error{err, werr, rerr} {
		if e != nil {
			return e
		}
	}
	return nil
}

func eachObject(from io.Reader, each func(path string, data []byte) error) error {
	br := bufio.NewReaderSize(from, 64<<10)
	var data bytes.Buffer
	for {
		line, err := br.ReadString('\n')
		if err == io.EOF && line == "" {
			return nil
		}
		if err != nil {
			return err
		}
		f := strings.SplitN(strings.TrimSuffix(line, "\n"), " ", 4)
		if len(f) < 3 {
			return fmt.Errorf("gitapi: cat-file: unexpected header %q", line)
		}
		size, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			return fmt.Errorf("gitapi: cat-file: bad size %q", f[2])
		}
		if f[1] != "blob" || size >= lfsPointerMax { // the filter lets through what a ref is at
			if _, err := io.CopyN(io.Discard, br, size+1); err != nil {
				return err
			}
			continue
		}
		data.Reset()
		if _, err := io.CopyN(&data, br, size+1); err != nil { // and the newline after it
			return err
		}
		path := ""
		if len(f) == 4 {
			path = f[3]
		}
		if err := each(path, data.Bytes()[:size]); err != nil {
			return err
		}
	}
}
