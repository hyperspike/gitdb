package gitexec

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Backup bundles (design §9.2). GitDB writes the bundle header itself rather than running
// git bundle create, so the bundle holds exactly the tips read under the repo lock: git bundle
// create takes ref names and would read them again, after Applies may have moved them.

// BundleHeader is a v2 bundle header: prerequisites (commits the bundle's pack needs and
// doesn't carry), then refs, then a blank line. The pack follows.
func BundleHeader(prereqs []string, refs []Ref) []byte {
	var b bytes.Buffer
	b.WriteString("# v2 git bundle\n")
	for _, p := range prereqs {
		fmt.Fprintf(&b, "-%s\n", p)
	}
	for _, r := range refs {
		fmt.Fprintf(&b, "%s %s\n", r.OID, r.Name)
	}
	b.WriteByte('\n')
	return b.Bytes()
}

// PeelCommits returns the commits oids peel to; objects that aren't commits or tags of
// commits are left out. They are a bundle's prerequisites: an incremental excludes everything
// the previous backup's tips reach, and a bundle names commits as what it needs.
func (r *Runner) PeelCommits(ctx context.Context, repo string, oids []string) ([]string, error) {
	if len(oids) == 0 {
		return nil, nil
	}
	var in strings.Builder
	for _, o := range oids {
		in.WriteString(o + "^{commit}\n")
	}
	out, err := r.Output(ctx, Cmd{Dir: repo, Stdin: strings.NewReader(in.String()), Class: Maintenance,
		Args: []string{"cat-file", "--batch-check=%(objectname) %(objecttype)"}})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var commits []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		oid, typ, _ := strings.Cut(sc.Text(), " ")
		if typ == "commit" && !seen[oid] {
			seen[oid] = true
			commits = append(commits, oid)
		}
	}
	return commits, sc.Err()
}

// PackObjects writes a pack of everything reachable from tips and not from exclude to out, at
// maintenance priority (backups are background work).
func (r *Runner) PackObjects(ctx context.Context, repo string, tips, exclude []string, out io.Writer) error {
	var in strings.Builder
	for _, t := range tips {
		in.WriteString(t + "\n")
	}
	for _, x := range exclude {
		in.WriteString("^" + x + "\n")
	}
	return r.Run(ctx, Cmd{Dir: repo, Stdin: strings.NewReader(in.String()), Stdout: out, Class: Maintenance,
		Args: r.threads("pack-objects", "--stdout", "--revs", "--delta-base-offset", "--quiet")})
}

// Unbundle indexes a bundle's pack (read from in, after the header) into repo, for restore
// and restore tests. It returns index-pack's pack hash.
func (r *Runner) Unbundle(ctx context.Context, repo string, in io.Reader) (string, error) {
	out, err := r.Output(ctx, Cmd{Dir: repo, Stdin: in, Class: Maintenance,
		Args: []string{"index-pack", "--stdin", "--fix-thin", "--strict"}})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(strings.TrimPrefix(string(out), "pack\t")), nil
}

// ReadBundleHeader reads a v2 or v3 bundle header from r, leaving r at the pack. It returns
// the prerequisites and the refs.
func ReadBundleHeader(r *bufio.Reader) (prereqs []string, refs []Ref, err error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, nil, fmt.Errorf("gitexec: bundle header: %w", err)
	}
	if line != "# v2 git bundle\n" && line != "# v3 git bundle\n" {
		return nil, nil, fmt.Errorf("gitexec: not a git bundle (%.40q)", line)
	}
	for n := 0; ; n++ {
		if n > 1<<20 {
			return nil, nil, errors.New("gitexec: bundle header too long")
		}
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, nil, fmt.Errorf("gitexec: bundle header: %w", err)
		}
		line = strings.TrimSuffix(line, "\n")
		switch {
		case line == "":
			return prereqs, refs, nil
		case strings.HasPrefix(line, "@"): // v3 capability
		case strings.HasPrefix(line, "-"):
			oid, _, _ := strings.Cut(line[1:], " ")
			prereqs = append(prereqs, oid)
		default:
			oid, name, ok := strings.Cut(line, " ")
			if !ok {
				return nil, nil, fmt.Errorf("gitexec: bad bundle header line %.80q", line)
			}
			refs = append(refs, Ref{Name: name, OID: oid})
		}
	}
}

// FsckConnectivity runs git fsck --connectivity-only on repo: every ref's history is complete.
func (r *Runner) FsckConnectivity(ctx context.Context, repo string) error {
	return r.Run(ctx, Cmd{Dir: repo, Class: Maintenance, Args: []string{"fsck", "--connectivity-only", "--no-dangling", "--no-progress"}})
}
