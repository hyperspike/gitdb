package node

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hyperspike/gitdb/internal/transport"
)

// Repo incarnations (migration 0048, docs/ops/repo-incarnation.md). A repo directory is named
// by repos.id only, and an id can name a different repo than the directory holds: a fresh
// database on an old disk, or an id point-in-time recovery handed out again. Every directory
// the node creates records its repo's incarnation in incarnationFile, and restart recovery
// compares it with PostgreSQL's before the directory is first used. One that doesn't match is
// moved to quarantine/repos, never served and never deleted by the node.

// incarnationFile is a repo directory's record of the repos.incarnation it was created for.
const incarnationFile = "gitdb-incarnation"

func readIncarnation(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, incarnationFile)) // #nosec G304 -- a path under the node's data directory
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(b)), err
}

func writeIncarnation(dir, incarnation string) error {
	if incarnation == "" {
		return errors.New("node: a repo without an incarnation")
	}
	return writeFileSync(filepath.Join(dir, incarnationFile), []byte(incarnation+"\n"))
}

// quarantineRoot is where directories that belong to no repo of this database go.
func (n *Node) quarantineRoot() string { return filepath.Join(n.cfg.DataDir, "quarantine", "repos") }

// quarantineRepo moves repo's directory out of repos/, so nothing opens it as the repo again,
// and forgets that restart recovery checked it. The caller holds the repo lock.
func (n *Node) quarantineRepo(ctx context.Context, repo transport.RepoID, dir, why string) error {
	root := n.quarantineRoot()
	if err := os.MkdirAll(root, 0o750); err != nil {
		return fmt.Errorf("node: %w", err)
	}
	dst := filepath.Join(root, fmt.Sprintf("%d-%d.git", repo, time.Now().UnixNano()))
	if err := os.Rename(dir, dst); err != nil {
		return fmt.Errorf("node: quarantine repo %d: %w", repo, err)
	}
	if err := syncDir(filepath.Dir(dir)); err != nil {
		return err
	}
	if err := syncDir(root); err != nil {
		return err
	}
	n.recovered.Delete(repo)
	n.cfg.Log.ErrorContext(ctx, "quarantined a repo directory that isn't this repo's; it is not served (docs/ops/repo-incarnation.md)",
		"repo", int64(repo), "why", why, "moved_to", dst)
	return nil
}

// Quarantined is how many directories quarantine/repos holds, for gitdb_node_quarantined_repos.
func (n *Node) Quarantined() int {
	names, err := readNames(n.quarantineRoot(), -1)
	if err != nil {
		return -1
	}
	return len(names)
}

// checkIncarnation runs in restart recovery, before repoDir is used. It reports whether
// repoDir is still the repo's: a directory stamped with snap's incarnation is; an unstamped
// one (made before 0048) is adopted, and stamped, when its refs are PostgreSQL's at applied or
// at snap's generation; anything else is quarantined. An empty repo is then recreated at once.
// A repo with refs stays missing for the heal loop to reseed, and the replica check reports it
// lost until then. The caller holds the repo lock.
func (n *Node) checkIncarnation(ctx context.Context, repo transport.RepoID, repoDir string, snap Snapshot, applied transport.Generation, have map[string]string) (bool, error) {
	stamp, err := readIncarnation(repoDir)
	if err != nil {
		return false, err
	}
	if stamp == snap.Incarnation {
		return true, nil
	}
	why := "stamped with incarnation " + stamp + ", PostgreSQL has " + snap.Incarnation
	if stamp == "" {
		want, err := n.rewind(ctx, repo, snap, applied)
		if err != nil {
			return false, err
		}
		if maps.Equal(have, want) || maps.Equal(have, snap.Refs) {
			if err := writeIncarnation(repoDir, snap.Incarnation); err != nil {
				return false, err
			}
			n.cfg.Log.InfoContext(ctx, "adopted a repo directory from before incarnations: its refs are PostgreSQL's",
				"repo", int64(repo), "incarnation", snap.Incarnation)
			return true, nil
		}
		why = "unstamped, and its refs aren't PostgreSQL's"
	}
	if err := n.quarantineRepo(ctx, repo, repoDir, why); err != nil {
		return false, err
	}
	if len(snap.Refs) == 0 {
		if err := n.createLocked(ctx, repo, snap.ObjectFormat, snap.Incarnation); err != nil {
			return false, err
		}
		if err := n.convergeHead(ctx, n.RepoDir(repo), snap.Head); err != nil {
			return false, err
		}
	}
	return false, nil
}
