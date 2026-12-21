package gitapi

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
)

// object is one object read by readObjects. data holds at most the limit asked; size is the
// whole object's.
type object struct {
	id, typ string
	size    int64
	data    []byte
}

// maxBatchBytes caps what one readObjects call holds in memory.
const maxBatchBytes = 64 << 20

// readObjects reads objects with one cat-file --batch, in the order asked, keeping at most
// limit bytes of each (0: all of it). A missing object comes back with an empty type. The
// bytes kept in one call are capped at maxBatchBytes.
func (s *Server) readObjects(ctx context.Context, r *repo, ids []string, limit int64) ([]object, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Stdout: pw,
			Stdin: strings.NewReader(strings.Join(ids, "\n") + "\n"), Args: []string{"cat-file", "--batch"}})
		_ = pw.CloseWithError(err)
		done <- err
	}()
	br := bufio.NewReaderSize(pr, 64<<10)
	out := make([]object, 0, len(ids))
	var total int64
	var err error
	for range ids {
		var line string
		if line, err = br.ReadString('\n'); err != nil {
			break
		}
		f := strings.Fields(line)
		if len(f) == 2 && f[1] == "missing" {
			out = append(out, object{id: f[0]})
			continue
		}
		if len(f) != 3 {
			err = fmt.Errorf("gitapi: cat-file: bad header %q", strings.TrimSpace(line))
			break
		}
		var size int64
		if size, err = strconv.ParseInt(f[2], 10, 64); err != nil {
			break
		}
		keep := size
		if limit > 0 {
			keep = min(size, limit)
		}
		if total += keep; total > maxBatchBytes {
			err = fmt.Errorf("gitapi: objects over %d bytes in one batch", maxBatchBytes)
			break
		}
		data := make([]byte, keep)
		if _, err = io.ReadFull(br, data); err != nil {
			break
		}
		// The rest of the object, and the newline after it.
		if _, err = io.CopyN(io.Discard, br, size-keep+1); err != nil {
			break
		}
		out = append(out, object{id: f[0], typ: f[1], size: size, data: data})
	}
	cancel()
	_ = pr.Close()
	// git is cancelled once everything asked for was read; its error matters only if not.
	if gitErr := <-done; err == nil && len(out) < len(ids) {
		err = gitErr
	}
	return out, err
}

// readCommits reads commits by id, in order; a missing or non-commit id is left out.
func (s *Server) readCommits(ctx context.Context, r *repo, ids []string) ([]*gitv1.Commit, error) {
	return s.readCommitsSigned(ctx, r, ids, false)
}

// readCommitsSigned is readCommits, with each signed commit's signature and signed payload
// when sig is set.
func (s *Server) readCommitsSigned(ctx context.Context, r *repo, ids []string, sig bool) ([]*gitv1.Commit, error) {
	objs, err := s.readObjects(ctx, r, ids, 0)
	if err != nil {
		return nil, err
	}
	out := make([]*gitv1.Commit, 0, len(objs))
	for _, o := range objs {
		if o.typ == "commit" {
			c := parseCommit(o.id, o.data)
			if sig && c.Signed {
				c.Signature, c.SignedPayload = commitSignature(o.data, r.format == "sha256")
			}
			out = append(out, c)
		}
	}
	return out, nil
}

// commitSignature cuts a commit's signature out of its headers: the armored signature, its
// continuation lines unfolded, and the object without that header, which is what the
// signature signs (as git verify-commit takes it). sha256 prefers gpgsig-sha256, else gpgsig.
func commitSignature(data []byte, sha256 bool) (sig, payload []byte) {
	hdr, msg, found := bytes.Cut(data, []byte("\n\n"))
	lines := bytes.Split(hdr, []byte("\n"))
	want := []string{"gpgsig", "gpgsig-sha256"}
	if sha256 {
		want[0], want[1] = want[1], want[0]
	}
	for _, key := range want {
		prefix := []byte(key + " ")
		var p bytes.Buffer
		in, got := false, false
		for _, line := range lines {
			switch {
			case !got && bytes.HasPrefix(line, prefix):
				sig, in, got = append([]byte(nil), line[len(prefix):]...), true, true
				continue
			case in && len(line) > 0 && line[0] == ' ':
				sig = append(append(sig, '\n'), line[1:]...)
				continue
			}
			in = false
			p.Write(line)
			p.WriteByte('\n')
		}
		if !got {
			continue
		}
		if found {
			p.WriteByte('\n')
			p.Write(msg)
		}
		return append(sig, '\n'), p.Bytes()
	}
	return nil, nil
}

// maxBody caps Commit.body.
const maxBody = 64 << 10

// parseCommit parses a raw commit object.
func parseCommit(id string, data []byte) *gitv1.Commit {
	c := &gitv1.Commit{Id: id}
	hdr, msg, _ := bytes.Cut(data, []byte("\n\n"))
	for _, line := range bytes.Split(hdr, []byte("\n")) {
		if len(line) == 0 || line[0] == ' ' {
			continue // a continuation of a multi-line header (gpgsig, mergetag)
		}
		k, v, _ := bytes.Cut(line, []byte(" "))
		switch string(k) {
		case "tree":
			c.TreeId = string(v)
		case "parent":
			c.ParentIds = append(c.ParentIds, string(v))
		case "author":
			c.Author = parseSignature(v)
		case "committer":
			c.Committer = parseSignature(v)
		case "gpgsig", "gpgsig-sha256":
			c.Signed = true
		}
	}
	c.BodySize = int64(len(msg))
	c.Body = msg[:min(len(msg), maxBody)]
	c.Subject = subject(msg)
	c.Trailers = trailers(msg)
	return c
}

// parseSignature parses "Name <email> 1700000000 +0200".
func parseSignature(v []byte) *gitv1.Signature {
	s := &gitv1.Signature{}
	gt := bytes.LastIndexByte(v, '>')
	if gt < 0 {
		s.Name = bytes.TrimSpace(v)
		return s
	}
	lt := bytes.LastIndexByte(v[:gt], '<')
	if lt < 0 {
		s.Name = bytes.TrimSpace(v[:gt])
		return s
	}
	s.Name = bytes.TrimSpace(v[:lt])
	s.Email = v[lt+1 : gt]
	f := strings.Fields(string(v[gt+1:]))
	if len(f) >= 1 {
		if sec, err := strconv.ParseInt(f[0], 10, 64); err == nil {
			s.When = timestamppb.New(time.Unix(sec, 0))
		}
	}
	if len(f) >= 2 {
		s.Timezone = f[1]
	}
	return s
}

// subject is the message's first paragraph on one line, as git's %s.
func subject(msg []byte) []byte {
	para, _, _ := bytes.Cut(bytes.TrimLeft(msg, "\n"), []byte("\n\n"))
	lines := bytes.Split(bytes.TrimRight(para, "\n"), []byte("\n"))
	for i := range lines {
		lines[i] = bytes.TrimSpace(lines[i])
	}
	return bytes.Join(lines, []byte(" "))
}

// trailers are the message's last paragraph when every line in it is a "Key: value"
// trailer or a continuation of one, as git interpret-trailers reads them.
func trailers(msg []byte) []*gitv1.Trailer {
	paras := bytes.Split(bytes.TrimRight(msg, "\n \t"), []byte("\n\n"))
	if len(paras) < 2 {
		return nil
	}
	var out []*gitv1.Trailer
	for _, line := range bytes.Split(paras[len(paras)-1], []byte("\n")) {
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') && len(out) > 0 {
			t := out[len(out)-1]
			t.Value = append(append(t.Value, ' '), bytes.TrimSpace(line)...)
			continue
		}
		k, v, ok := bytes.Cut(line, []byte(":"))
		if !ok || !trailerKey(k) {
			return nil
		}
		out = append(out, &gitv1.Trailer{Key: k, Value: bytes.TrimSpace(v)})
	}
	return out
}

func trailerKey(k []byte) bool {
	if len(k) == 0 {
		return false
	}
	for _, c := range k {
		if c != '-' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

// parseTag parses a raw tag object.
func parseTag(data []byte) (tagger *gitv1.Signature, msg []byte, signed bool) {
	hdr, msg, _ := bytes.Cut(data, []byte("\n\n"))
	for _, line := range bytes.Split(hdr, []byte("\n")) {
		if k, v, _ := bytes.Cut(line, []byte(" ")); string(k) == "tagger" {
			tagger = parseSignature(v)
		}
	}
	if bytes.Contains(msg, []byte("-----BEGIN PGP SIGNATURE-----")) || bytes.Contains(msg, []byte("-----BEGIN SSH SIGNATURE-----")) {
		signed = true
	}
	return tagger, msg, signed
}

func objectType(t string) gitv1.ObjectType {
	switch t {
	case "commit":
		return gitv1.ObjectType_OBJECT_TYPE_COMMIT
	case "tree":
		return gitv1.ObjectType_OBJECT_TYPE_TREE
	case "blob":
		return gitv1.ObjectType_OBJECT_TYPE_BLOB
	case "tag":
		return gitv1.ObjectType_OBJECT_TYPE_TAG
	}
	return gitv1.ObjectType_OBJECT_TYPE_UNSPECIFIED
}
