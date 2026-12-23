// Package gitapi is the node's side of the public git API (M5.R2): the read services of
// gitdb.git.v1, run with git on a replica, served on the node's read listener.
//
// The router terminates the public API (M5.R1). It authenticates and authorizes the caller,
// picks a replica at the repo's generation (design §6) and forwards the request here with the
// header rewritten: the repository is always an id, and min_generation is the generation the
// router chose. Two more facts travel as metadata, because the router reads them from
// PostgreSQL with the repo: the repo's HEAD (MDHead) and object format (MDObjectFormat).
//
// Consistency (M5.R4). Every request resolves its revisions under the repo lock, together
// with the replica's applied generation (Repos.Pin), so the refs read are exactly
// PostgreSQL's refs at that generation (I2) and the response's generation names them. After
// that, git runs on object ids only, which never change, so Apply can move the refs on while
// a diff or blame runs. A page token carries the ids and the generation the first page
// resolved, so later pages answer for the same generation.
//
// What a caller can read (F5). Revisions are ref names or ids of commits some ref reaches;
// trees and blobs are addressed through a revision and a path. So the API serves nothing
// upload-pack wouldn't: not a force-pushed-away commit, nor another fork's objects in a
// shared pool (design §8.2).
package gitapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/egress"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Metadata the router sets on a forwarded request.
const (
	// MDHead is the repo's HEAD from PostgreSQL, e.g. "refs/heads/main".
	MDHead = "x-gitdb-head"
	// MDObjectFormat is "sha1" or "sha256".
	MDObjectFormat = "x-gitdb-object-format"
)

// Repos gives the API a replica's directory and generation.
type Repos interface {
	// Pin runs fn under the repo's lock with its directory and applied generation, after
	// checking that the generation is at least atLeast. A replica behind it is
	// transport.ErrConflict; one this node doesn't hold is transport.ErrRepoNotFound.
	Pin(ctx context.Context, repo transport.RepoID, atLeast transport.Generation, fn func(dir string, gen transport.Generation) error) error
}

// Config configures a Server.
type Config struct {
	Repos Repos
	Git   *gitexec.Runner
	Log   *slog.Logger
	// Concurrency bounds the requests running at once (read_concurrency); more wait, and
	// their deadlines bound the wait. 0 means 32.
	Concurrency int
	// Timeout bounds one request's git work when the caller's deadline is later; 0 means 60s.
	Timeout time.Duration
	// ArchiveDir caches archives (ArchiveService); empty caches none.
	ArchiveDir string
	// ArchiveCacheBytes caps the cache; 0 means 1 GiB.
	ArchiveCacheBytes int64
	// ScratchDir holds the scratch quarantines of writes and merge checks (M5.W1, W4),
	// each removed when its call ends; New empties it. Empty disables both.
	ScratchDir string
	// MaxFileBytes caps one file's content in CommitFiles and ResolveConflicts; 0 means
	// 100 MiB.
	MaxFileBytes int64
	// Scope is the failpoint scope, the node's id.
	Scope string
	// Signer signs the commits and tags writes make (M6.G1); nil writes them unsigned.
	Signer keys.Signer
	// SigningBestEffort writes a commit unsigned when Signer fails, calling OnUnsigned,
	// instead of failing the write with UNAVAILABLE (signing_mode best_effort).
	SigningBestEffort bool
	OnUnsigned        func()
	// SigningFormat is "ssh" (SSHSIG; the default) or "openpgp".
	SigningFormat string
	// Mirrors (M6.X1): MirrorConcurrency bounds the transfers running at once, apart from
	// the reads' admission (0 turns mirrors off); MirrorTimeout bounds one; Egress is where
	// they may dial; Secrets resolves credential references, only under SecretPrefix.
	MirrorConcurrency int
	MirrorTimeout     time.Duration
	// MirrorMaxTimeout caps the timeout a fetch may ask for, and MirrorMaxInputSize what an
	// import may receive (0: no limit).
	MirrorMaxTimeout   time.Duration
	MirrorMaxInputSize int64
	Egress             egress.Policy
	Secrets            keys.Secrets
	SecretPrefix       string
}

// Server serves the read services of gitdb.git.v1.
type Server struct {
	cfg       Config
	sem       *semaphore.Weighted
	mirrors   *semaphore.Weighted
	lfsWalks  *semaphore.Weighted
	archives  *archiveCache
	langs     *lruCache[[]*gitv1.Language]
	mergeable *lruCache[*gitv1.CheckMergeableResponse]
	// lastCommitCache holds lastCommitIDs' complete answers, by commit and paths.
	lastCommitCache *lruCache[[]string]
}

// New returns a Server.
func New(cfg Config) (*Server, error) {
	if cfg.Repos == nil || cfg.Git == nil {
		return nil, errors.New("gitapi: Repos and Git are required")
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 32
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 60 * time.Second
	}
	if cfg.ArchiveCacheBytes <= 0 {
		cfg.ArchiveCacheBytes = 1 << 30
	}
	if cfg.MaxFileBytes <= 0 {
		cfg.MaxFileBytes = 100 << 20
	}
	if cfg.ScratchDir != "" {
		// Left over from a crash: nothing outlives its call.
		if err := os.RemoveAll(cfg.ScratchDir); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(cfg.ScratchDir, 0o750); err != nil {
			return nil, err
		}
	}
	if cfg.MirrorTimeout <= 0 {
		cfg.MirrorTimeout = time.Hour
	}
	s := &Server{cfg: cfg, sem: semaphore.NewWeighted(int64(cfg.Concurrency)), mirrors: semaphore.NewWeighted(int64(max(cfg.MirrorConcurrency, 0))), lfsWalks: semaphore.NewWeighted(lfsWalks), langs: newLRU[[]*gitv1.Language](1024),
		mergeable: newLRU[*gitv1.CheckMergeableResponse](4096), lastCommitCache: newLRU[[]string](4096)}
	if cfg.ArchiveDir != "" {
		a, err := newArchiveCache(cfg.ArchiveDir, cfg.ArchiveCacheBytes)
		if err != nil {
			return nil, err
		}
		s.archives = a
	}
	return s, nil
}

// Register adds the read services to g. RefService and RepositoryService's Exists and
// ObjectFormat are the router's (from PostgreSQL), so a node answers them Unimplemented.
func (s *Server) Register(g grpc.ServiceRegistrar) {
	gitv1.RegisterRepositoryServiceServer(g, repositoryServer{s: s})
	gitv1.RegisterCommitServiceServer(g, commitServer{s: s})
	gitv1.RegisterTreeServiceServer(g, treeServer{s: s})
	gitv1.RegisterBlobServiceServer(g, blobServer{s: s})
	gitv1.RegisterDiffServiceServer(g, diffServer{s: s})
	gitv1.RegisterBlameServiceServer(g, blameServer{s: s})
	gitv1.RegisterArchiveServiceServer(g, archiveServer{s: s})
	gitv1.RegisterConflictServiceServer(g, conflictServer{s: s})
	gitv1.RegisterViewServiceServer(g, viewServer{s: s})
	nodev1.RegisterComputeServiceServer(g, computeServer{s: s})
}

// repo is one request's view of a replica: pinned at gen, with its revisions resolved.
type repo struct {
	id     transport.RepoID
	dir    string
	gen    transport.Generation
	head   string
	format string
	// org is the repo's org, for writes' signatures (M6.G1), and signingMode its mode
	// (required, best_effort, off; empty: the node's).
	org           int64
	signingMode   string
	signingFormat string
}

func (r *repo) header() *gitv1.ResponseHeader {
	return &gitv1.ResponseHeader{Generation: int64(r.gen), RepositoryId: int64(r.id)}
}

// zero is the repo's null object id.
func (r *repo) zero() string {
	if r.format == "sha256" {
		return strings.Repeat("0", 64)
	}
	return strings.Repeat("0", 40)
}

// emptyTree is the id of the empty tree.
func (r *repo) emptyTree() string {
	if r.format == "sha256" {
		return "6ef19b41225c5369f1c104d45d8d85efa9b057b53b14b4b9b939dd74decc5321"
	}
	return "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
}

// begin admits a request and bounds its time. Call the returned func when done.
// beginMirror admits a mirror transfer: its own limit, refused rather than queued, so an
// import can't hold the reads' admission or wait out a caller's deadline in line.
func (s *Server) beginMirror(ctx context.Context, timeout time.Duration) (context.Context, func(), error) {
	if s.cfg.MirrorConcurrency <= 0 {
		return nil, nil, status.Error(codes.Unimplemented, "mirrors are off on this node (mirror_concurrency)")
	}
	if !s.mirrors.TryAcquire(1) {
		return nil, nil, status.Error(codes.ResourceExhausted, "mirror admission: the node runs its most transfers; retry later")
	}
	if timeout <= 0 {
		timeout = s.cfg.MirrorTimeout
	} else if s.cfg.MirrorMaxTimeout > 0 {
		timeout = min(timeout, max(s.cfg.MirrorMaxTimeout, s.cfg.MirrorTimeout))
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	return ctx, func() { cancel(); s.mirrors.Release(1) }, nil
}

func (s *Server) begin(ctx context.Context) (context.Context, func(), error) {
	if err := s.sem.Acquire(ctx, 1); err != nil {
		return nil, nil, status.Error(codes.Unavailable, "read admission: "+err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	return ctx, func() { cancel(); s.sem.Release(1) }, nil
}

// open pins the request's repo and runs resolve under the pin (Repos.Pin). A page token's
// generation overrides the header's: the token's ids were resolved at it.
func (s *Server) open(ctx context.Context, h *gitv1.ReadHeader, resolve func(r *repo) error) (*repo, error) {
	if h == nil || h.GetRepository() == nil {
		return nil, status.Error(codes.InvalidArgument, "header.repository is required")
	}
	id := h.GetRepository().GetId()
	if id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "the node takes repository ids only; call the router")
	}
	r := &repo{id: transport.RepoID(id), format: "sha1", head: "refs/heads/main"}
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if v := md.Get(MDHead); len(v) == 1 && strings.HasPrefix(v[0], "refs/") {
			r.head = v[0]
		}
		if v := md.Get(MDObjectFormat); len(v) == 1 && v[0] == "sha256" {
			r.format = v[0]
		}
	}
	err := s.cfg.Repos.Pin(ctx, r.id, transport.Generation(h.GetMinGeneration()), func(dir string, gen transport.Generation) error {
		r.dir, r.gen = dir, gen
		if resolve == nil {
			return nil
		}
		return resolve(r)
	})
	if err != nil {
		return nil, toStatus(err)
	}
	return r, nil
}

// toStatus maps an error to its gRPC status (common.proto's list).
func toStatus(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case errors.Is(err, transport.ErrRepoNotFound):
		// The router named a replica PostgreSQL lists here, so the repo exists: this copy
		// is missing (being healed or moved), and another replica can answer.
		return status.Error(codes.Unavailable, "repository not on this node")
	case errors.Is(err, transport.ErrConflict), errors.Is(err, transport.ErrUnavailable):
		return status.Error(codes.Unavailable, err.Error())
	case errors.Is(err, errNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, errInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, errAborted):
		return status.Error(codes.Aborted, err.Error())
	case errors.Is(err, errPrecondition):
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return status.Error(codes.Internal, err.Error())
}

var (
	errNotFound     = errors.New("not found")
	errInvalid      = errors.New("invalid argument")
	errAborted      = errors.New("ref changed")
	errPrecondition = errors.New("failed precondition")
)

// aborted is a ref that isn't at the write's expected old target.
func aborted(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errAborted, fmt.Sprintf(format, a...))
}

// precondition is a write the repo's state doesn't allow.
func precondition(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errPrecondition, fmt.Sprintf(format, a...))
}

func notFound(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errNotFound, fmt.Sprintf(format, a...))
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errInvalid, fmt.Sprintf(format, a...))
}

// run runs a read-class git command in the repo.
func (s *Server) run(ctx context.Context, r *repo, stdin string, args ...string) ([]byte, error) {
	c := gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Args: args}
	if stdin != "" {
		c.Stdin = strings.NewReader(stdin)
	}
	return s.cfg.Git.Output(ctx, c)
}
