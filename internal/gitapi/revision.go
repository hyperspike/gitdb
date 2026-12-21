package gitapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"

	"github.com/hyperspike/gitdb/internal/transport"
)

// isOID reports whether s is a full lowercase hex object id of either format.
func isOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// validRefName applies git check-ref-format's rules, and refuses everything git would read as
// a revision expression, so a name can never mean more than a ref.
func validRefName(name string) bool {
	if name == "" || len(name) > 1024 || name == "@" || name[0] == '-' || name[0] == '/' ||
		strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") || strings.HasSuffix(name, ".lock") ||
		strings.Contains(name, "..") || strings.Contains(name, "@{") || strings.Contains(name, "//") {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x20 || c == 0x7f || strings.IndexByte(" ~^:?*[\\", c) >= 0 {
			return false
		}
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

// candidates are the full names a revision may mean, in the order git's DWIM tries the ones
// gitdb allows: a branch before a tag. An id is itself; "" and "HEAD" are the repo's HEAD.
func candidates(r *repo, rev string) ([]string, bool, error) {
	switch {
	case rev == "" || rev == "HEAD":
		return []string{r.head}, false, nil
	case isOID(rev):
		if len(rev) != len(r.zero()) {
			return nil, false, invalid("%q is not a %s object id", rev, r.format)
		}
		return []string{rev}, true, nil
	case !validRefName(rev):
		return nil, false, invalid("bad revision %q: give a branch, tag, full ref name or full object id", rev)
	case strings.HasPrefix(rev, "refs/"):
		return []string{rev}, false, nil
	}
	return []string{"refs/heads/" + rev, "refs/tags/" + rev}, false, nil
}

// resolved is the outcome of resolving revisions: commit ids in the order asked (empty for one
// that resolved to nothing when optional), and the ids the caller gave directly, which must
// pass checkReachable once the pin is released.
type resolved struct {
	ids []string
	raw []string
}

// resolveCommits resolves revisions to commits with one cat-file --batch-check. Call it
// inside Pin. A revision that names no commit is NOT_FOUND unless optional.
func (s *Server) resolveCommits(ctx context.Context, r *repo, revs []string, optional bool) (resolved, error) {
	var in strings.Builder
	cands := make([][]string, len(revs))
	var res resolved
	for i, rev := range revs {
		c, raw, err := candidates(r, rev)
		if err != nil {
			return res, err
		}
		if raw {
			res.raw = append(res.raw, rev)
		}
		cands[i] = c
		for _, name := range c {
			in.WriteString(name + "^{commit}\n")
		}
	}
	if in.Len() == 0 {
		return res, nil
	}
	out, err := s.run(ctx, r, in.String(), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return res, err
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	res.ids = make([]string, len(revs))
	for i := range revs {
		for range cands[i] {
			if !sc.Scan() {
				return res, invalid("cat-file ended early")
			}
			oid, typ, _ := strings.Cut(sc.Text(), " ")
			if res.ids[i] == "" && typ == "commit" && isOID(oid) {
				res.ids[i] = oid
			}
		}
		if res.ids[i] == "" && !optional {
			return res, notFound("revision %q", revs[i]) // #nosec G602 -- i ranges over revs
		}
	}
	return res, sc.Err()
}

// checkReachable refuses ids no ref reaches (F5), as NOT_FOUND so it says nothing about
// whether the object exists.
func (s *Server) checkReachable(ctx context.Context, r *repo, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	bad, err := s.cfg.Git.UnreachableWant(ctx, r.dir, ids)
	if err != nil {
		return err
	}
	if bad != "" {
		return notFound("revision %s", bad)
	}
	return nil
}

// pageToken is what a list's next page needs: the generation and ids the first page
// resolved, and how far it got. It is opaque to callers, and every id in it passes
// checkReachable again, so a forged token reads nothing a revision couldn't.
type pageToken struct {
	Gen    int64    `json:"g"`
	IDs    []string `json:"c,omitempty"`
	Exc    []string `json:"x,omitempty"`
	Offset int      `json:"o"`
}

func (t pageToken) encode() string {
	b, _ := json.Marshal(t)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeToken(s string) (*pageToken, error) {
	if s == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, invalid("bad page token")
	}
	var t pageToken
	if err := json.Unmarshal(b, &t); err != nil || t.Offset < 0 || t.Gen < 0 {
		return nil, invalid("bad page token")
	}
	for _, id := range append(append([]string(nil), t.IDs...), t.Exc...) {
		if !isOID(id) {
			return nil, invalid("bad page token")
		}
	}
	return &t, nil
}

// pageSize applies Page.size's default and cap.
func pageSize(n int32) int {
	switch {
	case n <= 0:
		return 100
	case n > 1000:
		return 1000
	}
	return int(n)
}

// atToken makes the response's generation the token's: the page answers for it.
func (r *repo) atToken(t *pageToken) {
	if t != nil {
		r.gen = transport.Generation(t.Gen)
	}
}
