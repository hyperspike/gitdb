package gitapi

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
)

type blameServer struct {
	gitv1.UnimplementedBlameServiceServer
	s *Server
}

// maxBlameLines caps one Blame call.
const maxBlameLines = 5000

// blameLine is one line of git blame --porcelain.
type blameLine struct {
	commit         string
	orig, final    int
	origPath, text []byte
}

// unquotePath decodes a path git printed C-quoted, as it does for one with unusual bytes
// (non-ASCII, control characters, quotes, backslashes) under core.quotePath. Git's escapes
// (\ooo octal, \a \b \t \n \v \f \r \" \\) are a subset of Go's, so strconv.Unquote decodes them
// to the path's exact bytes, UTF-8 or not.
func unquotePath(b []byte) ([]byte, error) {
	if len(b) < 2 || b[0] != '"' {
		return append([]byte(nil), b...), nil
	}
	s, err := strconv.Unquote(string(b))
	if err != nil {
		return nil, fmt.Errorf("gitapi: blame: bad quoted path %q: %w", b, err)
	}
	return []byte(s), nil
}

// parsePorcelain parses git blame --porcelain. Each line has a header "<id> <orig> <final>
// [<count>]", then, the first time a commit or a group appears, key-value lines (only
// "filename" is used: commit details are read from the objects), then "\t<content>".
func parsePorcelain(out []byte) ([]blameLine, error) {
	var lines []blameLine
	paths := map[string][]byte{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64<<10), 64<<20)
	var cur blameLine
	inHeader := false
	for sc.Scan() {
		l := sc.Bytes()
		switch {
		case len(l) > 0 && l[0] == '\t':
			cur.text = append([]byte(nil), l[1:]...)
			if cur.origPath == nil {
				cur.origPath = paths[cur.commit]
			}
			lines = append(lines, cur)
			inHeader = false
		case !inHeader:
			f := strings.Fields(string(l))
			if len(f) < 3 || !isOID(f[0]) {
				return nil, errors.New("gitapi: blame: bad header")
			}
			cur = blameLine{commit: f[0], orig: atoi(f[1]), final: atoi(f[2])}
			inHeader = true
		case bytes.HasPrefix(l, []byte("filename ")):
			p, err := unquotePath(l[len("filename "):])
			if err != nil {
				return nil, err
			}
			cur.origPath = p
			paths[cur.commit] = cur.origPath
		}
	}
	return lines, sc.Err()
}

// blameRanges joins consecutive lines from one commit with consecutive line numbers.
func blameRanges(lines []blameLine) []*gitv1.BlameRange {
	var out []*gitv1.BlameRange
	for _, l := range lines {
		if n := len(out); n > 0 {
			last := out[n-1]
			if last.GetCommitId() == l.commit && int(last.GetFirstLine()+last.GetCount()) == l.final &&
				int(last.GetOrigFirstLine()+last.GetCount()) == l.orig && bytes.Equal(last.GetOrigPath(), l.origPath) {
				last.Count++
				last.Lines = append(last.Lines, l.text)
				continue
			}
		}
		out = append(out, &gitv1.BlameRange{CommitId: l.commit, FirstLine: int32(l.final), Count: 1, // #nosec G115 -- capped at maxBlameLines
			OrigPath: l.origPath, OrigFirstLine: int32(l.orig), Lines: [][]byte{l.text}}) // #nosec G115
	}
	return out
}

func (b blameServer) Blame(req *gitv1.BlameRequest, stream grpc.ServerStreamingServer[gitv1.BlameResponse]) error {
	first, last := int(req.GetFirstLine()), int(req.GetLastLine())
	if first < 0 || last < 0 || (last > 0 && last < first) {
		return status.Error(codes.InvalidArgument, "bad line range")
	}
	if first == 0 {
		first = 1
	}
	ctx, done, err := b.s.begin(stream.Context())
	if err != nil {
		return err
	}
	defer done()
	r, commit, e, err := b.s.commitAndPath(ctx, req.GetHeader(), req.GetRevision(), req.GetPath())
	if err != nil {
		return err
	}
	if !isBlob(e) {
		return status.Errorf(codes.InvalidArgument, "%q is not a file", req.GetPath())
	}
	// git blame refuses a range past the end, so count the lines first.
	var lc lineCount
	if err := b.s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Stdout: &lc, Args: []string{"cat-file", "blob", e.GetId()}}); err != nil {
		return toStatus(err)
	}
	total := lc.lines()
	if last == 0 || last > total {
		last = total
	}
	truncated := false
	if last-first+1 > maxBlameLines {
		last, truncated = first+maxBlameLines-1, true
	}
	if total == 0 || first > total {
		return stream.Send(&gitv1.BlameResponse{Header: r.header(), Truncated: truncated})
	}
	args := []string{"blame", "--porcelain", "-L", strconv.Itoa(first) + "," + strconv.Itoa(last)}
	if until := req.GetReverseUntil(); until != "" {
		_, ids, err := b.s.commits(ctx, req.GetHeader(), []string{until}, false)
		if err != nil {
			return err
		}
		if err := b.s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Args: []string{"merge-base", "--is-ancestor", commit, ids[0]}}); gitexec.IsExit(err, 1) {
			return status.Error(codes.InvalidArgument, "reverse_until must descend from revision")
		} else if err != nil {
			return toStatus(err)
		}
		args = append(args, "--reverse", commit+".."+ids[0]) // ids: no --end-of-options, which blame takes for "--"
	} else {
		args = append(args, commit)
	}
	out, err := b.s.run(ctx, r, "", append(args, "--", string(req.GetPath()))...)
	if err != nil {
		return toStatus(err)
	}
	lines, err := parsePorcelain(out)
	if err != nil {
		return toStatus(err)
	}
	ranges := blameRanges(lines)
	var ids []string
	seen := map[string]bool{}
	for _, rg := range ranges {
		if !seen[rg.GetCommitId()] {
			seen[rg.GetCommitId()] = true
			ids = append(ids, rg.GetCommitId())
		}
	}
	cs, err := b.s.readCommits(ctx, r, ids)
	if err != nil {
		return toStatus(err)
	}
	byID := make(map[string]*gitv1.Commit, len(cs))
	for _, c := range cs {
		byID[c.GetId()] = c
	}
	sent := map[string]bool{}
	msg := &gitv1.BlameResponse{Header: r.header()}
	count := 0
	for i, rg := range ranges {
		msg.Ranges = append(msg.Ranges, rg)
		if id := rg.GetCommitId(); !sent[id] && byID[id] != nil {
			sent[id] = true
			msg.Commits = append(msg.Commits, byID[id])
		}
		count += int(rg.GetCount())
		if count >= 500 || i == len(ranges)-1 {
			msg.Truncated = truncated && i == len(ranges)-1
			if err := stream.Send(msg); err != nil {
				return err
			}
			msg, count = &gitv1.BlameResponse{}, 0
		}
	}
	return nil
}

// lineCount counts lines as git does: a last line without a newline counts too.
type lineCount struct {
	newlines int64
	last     byte
	any      bool
}

func (l *lineCount) Write(p []byte) (int, error) {
	if len(p) > 0 {
		l.newlines += int64(bytes.Count(p, []byte("\n")))
		l.last, l.any = p[len(p)-1], true
	}
	return len(p), nil
}

func (l *lineCount) lines() int {
	if l.any && l.last != '\n' {
		return int(l.newlines) + 1
	}
	return int(l.newlines)
}
