package gitexec

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
)

// ErrMissing is an object the repo and quarantine don't have.
var ErrMissing = errors.New("gitexec: object missing")

// ObjectReader reads objects through one long-running git cat-file --batch, the way hooks and
// the secret scanner read a quarantine (design §11.3, §11.9). It is not safe for concurrent use.
type ObjectReader struct {
	in     *io.PipeWriter
	out    *bufio.Reader
	outW   *io.PipeWriter
	done   chan error
	cancel context.CancelFunc
	body   *io.LimitedReader // the previous object's unread content
	closed sync.Once
}

// OpenObjectReader starts cat-file --batch over the repo, reading the quarantine first when q
// is set. Close stops it.
func (r *Runner) OpenObjectReader(ctx context.Context, repo string, q *Quarantine) *ObjectReader {
	ctx, cancel := context.WithCancel(ctx)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	o := &ObjectReader{in: inW, out: bufio.NewReaderSize(outR, 64<<10), outW: outW, done: make(chan error, 1), cancel: cancel}
	go func() {
		err := r.Run(ctx, Cmd{Dir: repo, Env: q.env(), Stdin: inR, Stdout: outW, Class: Bulk,
			Args: []string{"cat-file", "--batch"}})
		_ = outW.CloseWithError(errors.Join(err, io.ErrUnexpectedEOF))
		_ = inR.Close()
		o.done <- err
	}()
	return o
}

// Object is one object's header from ObjectReader.Read.
type Object struct {
	OID, Type string
	Size      int64
}

// Read returns oid's header and a reader over its content, valid until the next call. A
// missing object is ErrMissing.
func (o *ObjectReader) Read(oid string) (Object, io.Reader, error) {
	if err := o.skip(); err != nil {
		return Object{}, nil, err
	}
	if strings.ContainsAny(oid, " \n") || oid == "" {
		return Object{}, nil, fmt.Errorf("gitexec: bad object name %q", oid)
	}
	if _, err := io.WriteString(o.in, oid+"\n"); err != nil {
		return Object{}, nil, err
	}
	line, err := o.out.ReadString('\n')
	if err != nil {
		return Object{}, nil, err
	}
	f := strings.Fields(line)
	if len(f) == 2 && f[1] == "missing" {
		return Object{OID: oid}, nil, fmt.Errorf("%w: %s", ErrMissing, oid)
	}
	if len(f) != 3 {
		return Object{}, nil, fmt.Errorf("gitexec: cat-file: bad header %q", strings.TrimSpace(line))
	}
	size, err := strconv.ParseInt(f[2], 10, 64)
	if err != nil {
		return Object{}, nil, fmt.Errorf("gitexec: cat-file: bad size %q", f[2])
	}
	o.body = &io.LimitedReader{R: o.out, N: size}
	return Object{OID: f[0], Type: f[1], Size: size}, o.body, nil
}

// skip discards what's left of the previous object and its trailing newline.
func (o *ObjectReader) skip() error {
	if o.body == nil {
		return nil
	}
	if _, err := io.Copy(io.Discard, o.body); err != nil {
		return err
	}
	o.body = nil
	_, err := o.out.ReadByte()
	return err
}

// Close stops cat-file.
func (o *ObjectReader) Close() error {
	var err error
	o.closed.Do(func() {
		_ = o.in.Close()
		o.cancel()
		_ = o.outW.Close()
		err = <-o.done
		if errors.Is(err, context.Canceled) {
			err = nil
		}
	})
	return err
}

// NewObject is one object a push adds: in the quarantine and not reachable from the known
// tips. Path is the first path it was seen at, empty for commits and tags.
type NewObject struct {
	OID, Type, Path string
	Size            int64
}

// NewObjects lists the objects reachable from tips and not from exclude (or from no existing
// ref when exclude is nil), with their types and sizes: rev-list --objects piped through
// cat-file --batch-check (design §11.9).
func (r *Runner) NewObjects(ctx context.Context, repo string, q *Quarantine, tips, exclude []string) ([]NewObject, error) {
	if len(tips) == 0 {
		return nil, nil
	}
	var in strings.Builder
	for _, t := range tips {
		in.WriteString(t + "\n")
	}
	args := []string{"rev-list", "--objects", "--stdin"}
	if exclude == nil {
		args = append(args, "--not", "--all", "--alternate-refs")
	} else {
		in.WriteString("--not\n")
		for _, x := range exclude {
			in.WriteString(x + "\n")
		}
	}
	list, err := r.Output(ctx, Cmd{Dir: repo, Env: q.env(), Class: Bulk, Stdin: strings.NewReader(in.String()), Args: args})
	if err != nil {
		return nil, err
	}
	var objs []NewObject
	var oids bytes.Buffer
	sc := bufio.NewScanner(bytes.NewReader(list))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		oid, path, _ := strings.Cut(sc.Text(), " ")
		objs = append(objs, NewObject{OID: oid, Path: path})
		oids.WriteString(oid + "\n")
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(objs) == 0 {
		return nil, nil
	}
	info, err := r.Output(ctx, Cmd{Dir: repo, Env: q.env(), Class: Bulk, Stdin: &oids,
		Args: []string{"cat-file", "--batch-check=%(objecttype) %(objectsize)"}})
	if err != nil {
		return nil, err
	}
	sc = bufio.NewScanner(bytes.NewReader(info))
	for i := 0; sc.Scan(); i++ {
		if i >= len(objs) {
			return nil, errors.New("gitexec: cat-file --batch-check returned extra lines")
		}
		typ, size, _ := strings.Cut(sc.Text(), " ")
		objs[i].Type = typ
		objs[i].Size, _ = strconv.ParseInt(size, 10, 64)
	}
	return objs, sc.Err()
}

// CommitWithObject returns the newest commit reachable from tips but not exclude whose diff
// adds or removes oid (git log --find-object), or "" when none does. exclude nil means what
// any ref reaches, as for NewObjects. The secret scan uses it to attribute hits only.
func (r *Runner) CommitWithObject(ctx context.Context, repo string, q *Quarantine, oid string, tips, exclude []string) (string, error) {
	if len(tips) == 0 {
		return "", nil
	}
	var in strings.Builder
	for _, t := range tips {
		in.WriteString(t + "\n")
	}
	args := []string{"log", "--format=%H", "-n", "1", "--find-object=" + oid, "--stdin"}
	if exclude == nil {
		args = append(args, "--not", "--all", "--alternate-refs")
	} else {
		in.WriteString("--not\n")
		for _, x := range exclude {
			in.WriteString(x + "\n")
		}
	}
	out, err := r.Output(ctx, Cmd{Dir: repo, Env: q.env(), Class: Bulk, Stdin: strings.NewReader(in.String()), Args: args})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
