package gitapi

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/mail"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/protobuf/types/known/timestamppb"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/transport"
)

// maxPatches caps an ApplyPatch series.
const maxPatches = 1000

// applyPatch applies an mbox patch series onto a branch (M6.W1), as git am would, but in the
// work's quarantine and its own index, with no work tree: git mailsplit and mailinfo take the
// series apart, and each patch goes through git apply --cached --3way onto the last commit.
func (o *op) applyPatch(ctx context.Context, gen transport.Generation, h *gitv1.ApplyPatchHeader) (*nodev1.ComputeResult, error) {
	_, committer, err := o.idents(nil, h.GetCommitter())
	if err != nil {
		return nil, err
	}
	ref, tip, _, err := o.base(ctx, gen, h.GetBranch(), h.GetExpectedTarget(), h.GetStartPoint(), false)
	if err != nil {
		return nil, err
	}
	series := filepath.Join(o.w.tmp, "series")
	if err := writeFile(series, o.contents.next()); err != nil {
		return nil, err
	}
	split := filepath.Join(o.w.tmp, "split")
	if err := os.Mkdir(split, 0o700); err != nil {
		return nil, err
	}
	if _, err := o.w.git(ctx, nil, false, "mailsplit", "-o"+split, series); err != nil {
		return nil, invalid("the series isn't mbox text: %v", err)
	}
	ents, err := os.ReadDir(split)
	if err != nil {
		return nil, err
	}
	var mails []string
	for _, e := range ents {
		mails = append(mails, filepath.Join(split, e.Name()))
	}
	sort.Strings(mails)
	switch {
	case len(mails) == 0:
		return nil, invalid("the series has no patches")
	case len(mails) > maxPatches:
		return nil, invalid("the series has over %d patches", maxPatches)
	}
	cur := tip
	res := &nodev1.ComputeResult{}
	for i, m := range mails {
		p, err := o.mailInfo(ctx, m, i)
		if err != nil {
			return nil, err
		}
		if _, err := o.w.git(ctx, nil, true, "read-tree", cur); err != nil {
			return nil, err
		}
		if _, err := o.w.git(ctx, nil, true, "apply", "--cached", "--3way", "--whitespace=nowarn", p.patch); err != nil {
			conflicts, cerr := o.unmerged(ctx, fmt.Sprintf("patch %d (%s) conflicts", i+1, p.subject))
			if cerr != nil {
				return nil, cerr
			}
			if len(conflicts) > 0 {
				return &nodev1.ComputeResult{Conflicts: conflicts}, nil
			}
			return nil, precondition("patch %d (%s) does not apply: %v", i+1, p.subject, err)
		}
		tree, err := o.w.oid(ctx, nil, true, "write-tree")
		if err != nil {
			return nil, err
		}
		if cur, err = o.w.commit(ctx, tree, []string{cur}, p.author, committer, p.msg); err != nil {
			return nil, err
		}
		res.CommitIds = append(res.CommitIds, cur)
	}
	res.CommitId, res.Changes = cur, change(ref, h.GetExpectedTarget(), cur)
	return res, nil
}

// patchMail is one mail of a series, taken apart by git mailinfo.
type patchMail struct {
	author, subject string
	msg             []byte
	patch           string // the file holding the diff
}

func (o *op) mailInfo(ctx context.Context, mailFile string, i int) (patchMail, error) {
	msgFile := filepath.Join(o.w.tmp, fmt.Sprintf("msg-%d", i))
	p := patchMail{patch: filepath.Join(o.w.tmp, fmt.Sprintf("patch-%d", i))}
	f, err := os.Open(mailFile) // #nosec G304 -- mailsplit's output, in the work dir
	if err != nil {
		return p, err
	}
	defer func() { _ = f.Close() }()
	out, err := o.w.git(ctx, f, false, "mailinfo", "--encoding=UTF-8", msgFile, p.patch)
	if err != nil {
		return p, invalid("patch %d: %v", i+1, err)
	}
	hdr := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), ": "); ok {
			hdr[k] = v
		}
	}
	sig := &gitv1.Signature{Name: []byte(hdr["Author"]), Email: []byte(hdr["Email"])}
	if d := hdr["Date"]; d != "" {
		t, err := mail.ParseDate(d)
		if err != nil {
			return p, invalid("patch %d: bad date %q", i+1, d)
		}
		sig.When, sig.Timezone = timestamppb.New(t), t.Format("-0700")
	}
	if p.author, err = ident(sig, o.now); err != nil {
		return p, invalid("patch %d: author: %v", i+1, err)
	}
	if fi, err := os.Stat(p.patch); err != nil || fi.Size() == 0 {
		return p, precondition("patch %d (%s) is empty", i+1, hdr["Subject"])
	}
	body, err := os.ReadFile(msgFile) // #nosec G304 -- mailinfo's output, in the work dir
	if err != nil {
		return p, err
	}
	p.subject = hdr["Subject"]
	p.msg = []byte(p.subject + "\n")
	if b := bytes.TrimSpace(body); len(b) > 0 {
		p.msg = append(append(append(p.msg, '\n'), b...), '\n')
	}
	return p, nil
}

// unmerged reads the work index's conflicted paths, as merge-tree's are reported.
func (o *op) unmerged(ctx context.Context, msg string) ([]*gitv1.Conflict, error) {
	out, err := o.w.git(ctx, nil, true, "ls-files", "-u", "-z")
	if err != nil {
		return nil, err
	}
	byPath := map[string]*gitv1.Conflict{}
	var cs []*gitv1.Conflict
	for _, rec := range bytes.Split(out, []byte{0}) {
		meta, path, ok := bytes.Cut(rec, []byte("\t"))
		f := strings.Fields(string(meta))
		if !ok || len(f) != 3 {
			continue
		}
		mode, _ := strconv.ParseInt(f[0], 8, 32)
		side := &gitv1.ConflictSide{Id: f[1], Mode: int32(mode)}
		c := byPath[string(path)]
		if c == nil {
			c = &gitv1.Conflict{Path: bytes.Clone(path), Base: &gitv1.ConflictSide{}, Ours: &gitv1.ConflictSide{}, Theirs: &gitv1.ConflictSide{},
				Message: []byte(msg)}
			byPath[string(path)] = c
			cs = append(cs, c)
		}
		switch f[2] {
		case "1":
			c.Base = side
		case "2":
			c.Ours = side
		case "3":
			c.Theirs = side
		}
	}
	for _, c := range cs {
		switch {
		case c.GetBase().GetId() == "":
			c.Type = gitv1.Conflict_TYPE_ADD_ADD
		case c.GetOurs().GetId() == "" || c.GetTheirs().GetId() == "":
			c.Type = gitv1.Conflict_TYPE_MODIFY_DELETE
		default:
			c.Type = gitv1.Conflict_TYPE_CONTENT
		}
	}
	return cs, nil
}

// writeFile copies r to a new file at path.
func writeFile(path string, r io.Reader) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- in the work dir
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
