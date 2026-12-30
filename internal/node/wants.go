package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/hyperspike/gitdb/internal/pktline"
)

// Protocol v2's upload-pack ignores uploadpack.allow*SHA1InWant and serves any object the
// repo holds (checked against git 2.54). Promoted objects of a push that never committed
// (F5), or that a pre-receive check rejected, sit in the repo until pruning, so a client that
// knows an id could fetch them. The node therefore checks a v2 fetch's wants before git sees
// them: ref tips pass, and any other want must be an object a ref reaches (design §6). A
// partial clone's lazy fetch asks for blobs and trees by id, so those pass too when a ref
// reaches them (Hagane's repo-mount design, B1).

// maxV2Request bounds a buffered v2 request. Haves dominate: about 50 bytes each.
const maxV2Request = 64 << 20

// errWantRefused is reported to the client as an ERR packet.
var errWantRefused = errors.New("upload-pack: not our ref")

// checkV2Fetch reads one v2 request from in and returns it whole, to be handed to git. A
// fetch whose wants aren't allowed gets errWantRefused.
func (n *Node) checkV2Fetch(ctx context.Context, repoDir string, in io.Reader) ([]byte, error) {
	var buf bytes.Buffer
	r := pktline.NewReader(io.TeeReader(io.LimitReader(in, maxV2Request+1), &buf))
	var command string
	var wants []string
	inArgs := false
	for {
		k, p, err := r.Read()
		if err != nil {
			if buf.Len() > maxV2Request {
				return nil, fmt.Errorf("%w: request over %d bytes", errWantRefused, maxV2Request)
			}
			return nil, err
		}
		if k == pktline.Flush {
			break
		}
		if k == pktline.Delim {
			inArgs = true
			continue
		}
		line := strings.TrimSuffix(string(p), "\n")
		switch {
		case !inArgs && strings.HasPrefix(line, "command="):
			command = strings.TrimPrefix(line, "command=")
		case inArgs && strings.HasPrefix(line, "want "):
			oid := strings.TrimPrefix(line, "want ")
			if !isOID(oid) {
				return nil, fmt.Errorf("%w: malformed want", errWantRefused)
			}
			wants = append(wants, oid)
		}
	}
	if command != "fetch" || len(wants) == 0 {
		return buf.Bytes(), nil
	}
	local, err := n.cfg.Git.ForEachRef(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	tips := make(map[string]bool, len(local))
	var heads []string
	for _, ref := range local {
		tips[ref.OID] = true
		if strings.HasPrefix(ref.Name, "refs/heads/") {
			heads = append(heads, ref.OID)
		}
	}
	var other []string
	for _, w := range wants {
		if !tips[w] {
			other = append(other, w)
		}
	}
	bad, err := n.cfg.Git.UnreachableObject(ctx, repoDir, other, heads)
	if err != nil {
		return nil, err
	}
	if bad != "" {
		return nil, fmt.Errorf("%w %s", errWantRefused, bad)
	}
	return buf.Bytes(), nil
}

func isOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
