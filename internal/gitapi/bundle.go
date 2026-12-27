package gitapi

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"path/filepath"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/transport"
)

// ImportBundle (Hagane's org import): FetchMirror with import_history, except that the
// pack and the ref list come from a bundle the router streams here instead of from a remote.
// The bundle's pack is indexed into a scratch repo that borrows the replica's objects, as a
// fetch's is, and the answer is the same: the ref changes, and the objects they need that
// the replica lacks, which the router lands through the push path.

// maxBundleLine bounds one line of a bundle's header.
const maxBundleLine = 64 << 10

// bundleRef is one "<oid> <refname>" line of a bundle's header.
type bundleRef struct{ oid, name string }

// readBundleHeader reads a v2 or v3 bundle's header from br, up to and including the blank
// line before the pack: its refs, in the bundle's order. format is the repo's object format,
// which the bundle's must be.
func readBundleHeader(br *bufio.Reader, format string) ([]bundleRef, error) {
	line := func() (string, error) {
		b, err := br.ReadSlice('\n')
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			return "", invalid("bundle: a header line is over %d bytes", maxBundleLine)
		case errors.Is(err, io.EOF):
			return "", io.ErrUnexpectedEOF
		case err != nil:
			return "", err
		}
		return string(b[:len(b)-1]), nil
	}
	sig, err := line()
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, invalid("not a v2 or v3 git bundle")
	}
	if err != nil {
		return nil, err
	}
	var v3 bool
	switch sig {
	case "# v2 git bundle":
	case "# v3 git bundle":
		v3 = true
	default:
		return nil, invalid("not a v2 or v3 git bundle")
	}
	bundleFormat := "sha1"
	var refs []bundleRef
	for {
		l, err := line()
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, invalid("bundle: the header ends before its blank line")
		}
		if err != nil {
			return nil, err
		}
		switch {
		case l == "":
			if bundleFormat != format {
				return nil, precondition("the bundle's objects are %s, the repository's %s", bundleFormat, format)
			}
			return refs, nil
		case strings.HasPrefix(l, "@"):
			if !v3 || len(refs) > 0 {
				return nil, invalid("bundle: a capability line out of place")
			}
			key, value, _ := strings.Cut(l[1:], "=")
			switch key {
			case "object-format":
				if value != "sha1" && value != "sha256" {
					return nil, invalid("bundle: object-format %q", value)
				}
				bundleFormat = value
			case "filter":
				return nil, precondition("the bundle is filtered: an import needs every object")
			default:
				return nil, invalid("bundle: unknown capability %q", key)
			}
		case strings.HasPrefix(l, "-"):
			return nil, precondition("the bundle has prerequisites: an import starts from nothing, so it needs a complete bundle")
		default:
			oid, name, ok := strings.Cut(l, " ")
			if !ok || !isOID(oid) || name == "" {
				return nil, invalid("bundle: a header line is not <oid> <refname>")
			}
			if len(refs) >= maxMirrorChanges {
				return nil, precondition("the bundle holds over %d refs", maxMirrorChanges)
			}
			refs = append(refs, bundleRef{oid: oid, name: name})
		}
	}
}

// bundleInput reads a bundle from the request's content, counting it against max, and
// keeps the first error it meets: git's own failure is only what that error caused.
type bundleInput struct {
	r   io.Reader
	n   int64
	max int64
	err error
}

func (b *bundleInput) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	n, err := b.r.Read(p)
	if b.n += int64(n); b.n > b.max {
		b.err = status.Errorf(codes.ResourceExhausted, "the bundle is over %d bytes (mirror_max_input_size)", b.max)
		return 0, b.err
	}
	if err != nil && !errors.Is(err, io.EOF) {
		b.err = err
	}
	return n, err
}

// importBundle reads the bundle that follows the header into a scratch repo and answers
// with the ref changes, as mirrorFetch does.
func (o *op) importBundle(ctx context.Context, gen transport.Generation, _ *gitv1.ImportBundleRequest) (*nodev1.ComputeResult, error) {
	limit := o.s.cfg.MirrorMaxInputSize
	if limit <= 0 {
		limit = math.MaxInt64
	}
	o.contents.limit = math.MaxInt64 // counted here, against mirror_max_input_size
	in := &bundleInput{r: o.contents.next(), max: limit}
	br := bufio.NewReaderSize(in, maxBundleLine)
	refs, err := readBundleHeader(br, o.r.format)
	if err != nil {
		return nil, keepFirst(in, err)
	}
	var local map[string]string
	err = o.s.cfg.Repos.Pin(ctx, o.r.id, gen, func(dir string, g transport.Generation) error {
		o.r.dir, o.r.gen = dir, g
		local, err = o.s.refsUnder(ctx, dir, nil, []string{"refs/*"})
		return err
	})
	if err != nil {
		return nil, err
	}
	res := &nodev1.ComputeResult{}
	seen := map[string]bool{}
	var tips []string
	for _, ref := range refs {
		switch {
		case seen[ref.name]:
			return nil, invalid("bundle: %s is in the header twice", ref.name)
		case len(ref.oid) != len(o.r.zero()):
			return nil, invalid("bundle: %s's target is not a %s object id", ref.name, o.r.format)
		}
		seen[ref.name] = true
		switch {
		case ref.name == "HEAD":
			res.Rejected = append(res.Rejected, &gitv1.MirrorRefStatus{Name: ref.name, Status: gitv1.MirrorRefStatus_STATUS_REJECTED,
				Reason: "HEAD is set with SetHead"})
			continue
		case !strings.HasPrefix(ref.name, "refs/") || !validRefName(ref.name):
			res.Rejected = append(res.Rejected, &gitv1.MirrorRefStatus{Name: ref.name, Status: gitv1.MirrorRefStatus_STATUS_REJECTED,
				Reason: "not a full ref name"})
			continue
		case local[ref.name] == ref.oid:
			continue
		}
		res.Changes = append(res.Changes, &gitv1.RefChange{Name: ref.name, OldTarget: local[ref.name], NewTarget: ref.oid})
		tips = append(tips, ref.oid)
	}
	slices.SortFunc(res.Changes, func(a, b *gitv1.RefChange) int { return strings.Compare(a.GetName(), b.GetName()) })
	if n := proto.Size(res); n > maxMirrorResult {
		return nil, precondition("the bundle changes %d refs, too many for one call: split it", len(res.Changes))
	}
	if len(tips) == 0 {
		// Up to date (a retry, say): the pack is read only to the end of the request.
		if _, err := io.Copy(io.Discard, br); err != nil {
			return nil, err
		}
		return res, nil
	}
	w, err := o.s.newWork(o.r)
	if err != nil {
		return nil, err
	}
	o.w = w
	sc, err := w.scratch(ctx)
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	err = o.s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: sc, Class: gitexec.Bulk, Stdin: br, Stdout: io.Discard, Stderr: &stderr,
		Args: []string{"index-pack", "--strict", "--stdin"}})
	if err != nil {
		return nil, keepFirst(in, gitInvalid(ctx, err, "bundle: its pack", stderr.String()))
	}
	// index-pack reads to the end of the pack; anything after it (which index-pack may
	// already have read and ignored) is still read, to the end of the request.
	if _, err := io.Copy(io.Discard, br); err != nil {
		return nil, err
	}
	// The objects the new targets need that the replica's refs don't reach; a bundle that
	// lacks one fails here.
	stderr.Reset()
	out, err := o.s.cfg.Git.Output(ctx, gitexec.Cmd{Dir: sc, Class: gitexec.Bulk, Stderr: &stderr,
		Stdin: strings.NewReader(strings.Join(tips, "\n") + "\n"),
		Args:  []string{"rev-list", "--objects", "--no-object-names", "--stdin", "--not", "--alternate-refs"}})
	if err != nil {
		return nil, gitInvalid(ctx, err, "bundle: its refs need objects it doesn't hold", stderr.String())
	}
	w.copied = strings.Fields(string(out))
	w.q.Alternates = append(w.q.Alternates, filepath.Join(sc, "objects"))
	return res, nil
}

// keepFirst prefers the input's own error (the limit, the stream's end) to what it caused.
func keepFirst(in *bundleInput, err error) error {
	if in.err != nil {
		return in.err
	}
	return err
}

// gitInvalid makes git refusing the caller's input INVALID_ARGUMENT, with git's message.
func gitInvalid(ctx context.Context, err error, what, stderr string) error {
	var ge *gitexec.Error
	if ctx.Err() != nil || !errors.As(err, &ge) || ge.ExitCode <= 0 {
		return err
	}
	msg := strings.TrimSpace(stderr)
	if msg == "" {
		msg = strings.TrimSpace(ge.Stderr)
	}
	if i := strings.LastIndex(msg, "fatal: "); i >= 0 {
		msg = msg[i+len("fatal: "):]
	}
	if len(msg) > 512 {
		msg = msg[:512]
	}
	if msg == "" {
		return invalid("%s", what)
	}
	return invalid("%s: %s", what, msg)
}
