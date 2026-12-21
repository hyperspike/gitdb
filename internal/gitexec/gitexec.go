package gitexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// MinVersion is the oldest git a node runs (reftable and update-ref transactions).
var MinVersion = [3]int{2, 45, 0}

// Class is the resource class of a git process (design §10.1). Bulk and maintenance work runs
// at a lower CPU and IO weight than control work, so it can't starve Apply.
type Class int

const (
	// Control is short work on the control plane: update-ref, for-each-ref, config.
	Control Class = iota
	// Bulk is pack transfer: index-pack, upload-pack, connectivity checks.
	Bulk
	// Maintenance is repacking and pruning.
	Maintenance
	// Read is the public git API's reads (M5.R1): log, diff, blame, archive. It gets a cgroup
	// of its own (read_cgroup), so blame and archive load can't starve Apply or upload-pack;
	// without one it runs under nice like Bulk.
	Read
)

// pinned is config set with command scope on every invocation. It beats every config file and
// git's platform defaults; only an explicit -c could override it, and Run refuses that.
var pinned = [][2]string{
	{"core.fsync", "all"},
	{"core.fsyncMethod", "fsync"},
}

// callerEnv lists the variables a caller may set. Everything else in a git process's
// environment comes from the Runner.
var callerEnv = map[string]bool{
	"GIT_OBJECT_DIRECTORY":             true,
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	"GIT_PROTOCOL":                     true,
	"GIT_QUARANTINE_PATH":              true,
	// A scratch index, for building trees in a write's quarantine (M5.W1).
	"GIT_INDEX_FILE": true,
}

// Options configure a Runner.
type Options struct {
	// Git is the git binary; empty finds "git" on PATH.
	Git string
	// Home is a private directory used as HOME and XDG_CONFIG_HOME, so no user config is read.
	// Required.
	Home string
	// StderrLimit caps the captured stderr per process; 0 means 64 KiB.
	StderrLimit int
	// Cgroups maps a class to a cgroup v2 directory the process starts in (Linux only).
	// Classes without one fall back to nice/ionice when Nice is set.
	Cgroups map[Class]string
	// Nice runs Bulk and Maintenance processes under nice/ionice when they have no cgroup;
	// Maintenance lower than Bulk, so repacks yield to upload-pack (§8.1).
	Nice bool
	// MaintThreads caps the pack threads of each maintenance repack (maint_pack_threads);
	// 0 leaves git's default, one per CPU.
	MaintThreads int
	// Client is for git used as a client in tests (any version git still supports, e.g. 2.30):
	// New skips the server-side checks (MinVersion and reftable support).
	Client bool
}

// Runner runs git. It is safe for concurrent use.
type Runner struct {
	git         string
	env         []string
	stderrLimit int
	cgroups     map[Class]string
	nice        bool
	maintThread int
	version     [3]int
}

// New checks the git binary (version ≥ MinVersion, reftable support) and returns a Runner.
func New(ctx context.Context, o Options) (*Runner, error) {
	if o.Home == "" {
		return nil, errors.New("gitexec: Home is required")
	}
	if err := os.MkdirAll(o.Home, 0o700); err != nil {
		return nil, fmt.Errorf("gitexec: %w", err)
	}
	git := o.Git
	if git == "" {
		p, err := exec.LookPath("git")
		if err != nil {
			return nil, fmt.Errorf("gitexec: %w", err)
		}
		git = p
	}
	r := &Runner{git: git, stderrLimit: o.StderrLimit, cgroups: o.Cgroups, nice: o.Nice, maintThread: o.MaintThreads}
	if r.stderrLimit <= 0 {
		r.stderrLimit = 64 << 10
	}
	r.env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + o.Home,
		"XDG_CONFIG_HOME=" + filepath.Join(o.Home, ".config"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_REPLACE_OBJECTS=1",
		"LC_ALL=C",
		"GIT_CONFIG_COUNT=" + strconv.Itoa(len(pinned)),
	}
	for i, kv := range pinned {
		r.env = append(r.env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}

	out, err := r.Output(ctx, Cmd{Args: []string{"version"}})
	if err != nil {
		return nil, err
	}
	if r.version, err = parseVersion(string(out)); err != nil {
		return nil, err
	}
	if o.Client {
		return r, nil
	}
	if less(r.version, MinVersion) {
		return nil, fmt.Errorf("gitexec: git %d.%d.%d is older than the minimum %d.%d.%d",
			r.version[0], r.version[1], r.version[2], MinVersion[0], MinVersion[1], MinVersion[2])
	}
	probe, err := os.MkdirTemp(o.Home, "reftable-probe-")
	if err != nil {
		return nil, fmt.Errorf("gitexec: %w", err)
	}
	defer func() { _ = os.RemoveAll(probe) }()
	if err := r.Run(ctx, Cmd{Args: []string{"init", "-q", "--bare", "--ref-format=reftable", probe}}); err != nil {
		return nil, fmt.Errorf("gitexec: git lacks reftable support: %w", err)
	}
	return r, nil
}

// Version returns the git version found by New.
func (r *Runner) Version() [3]int { return r.version }

var versionRE = regexp.MustCompile(`git version (\d+)\.(\d+)(?:\.(\d+))?`)

func parseVersion(s string) ([3]int, error) {
	m := versionRE.FindStringSubmatch(s)
	if m == nil {
		return [3]int{}, fmt.Errorf("gitexec: can't parse %q", strings.TrimSpace(s))
	}
	var v [3]int
	for i := range 3 {
		if m[i+1] != "" {
			v[i], _ = strconv.Atoi(m[i+1])
		}
	}
	return v, nil
}

func less(a, b [3]int) bool {
	for i := range 3 {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// Cmd is one git invocation.
type Cmd struct {
	Args []string
	// Dir is the working directory (usually the bare repo).
	Dir string
	// Env holds extra variables, limited to callerEnv.
	Env    []string
	Stdin  io.Reader
	Stdout io.Writer
	// Stderr, when set, also receives stderr; the capped copy in Error is kept either way.
	Stderr io.Writer
	// Timeout bounds the process; 0 relies on ctx alone.
	Timeout time.Duration
	Class   Class
	// Config is config with command scope passed through the environment
	// (GIT_CONFIG_KEY_n), never in the arguments, which an Error carries into logs: for
	// secrets such as a mirror's http.extraHeader (M6.X1).
	Config [][2]string
}

// Error is a git process that failed.
type Error struct {
	Args     []string
	ExitCode int // -1 if the process didn't exit normally
	Stderr   string
	Err      error
}

func (e *Error) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		msg = e.Err.Error()
	}
	return fmt.Sprintf("git %s: exit %d: %s", strings.Join(e.Args, " "), e.ExitCode, msg)
}

func (e *Error) Unwrap() error { return e.Err }

// ErrPinnedConfig is returned for a -c that would override pinned config.
var ErrPinnedConfig = errors.New("gitexec: -c may not override pinned config")

func checkArgs(args []string) error {
	for i := 0; i < len(args); i++ {
		a := args[i]
		var kv string
		switch {
		case a == "-c" && i+1 < len(args):
			kv = args[i+1]
			i++
		case strings.HasPrefix(a, "-c") && len(a) > 2 && !strings.HasPrefix(a, "--"):
			kv = a[2:]
		case strings.HasPrefix(a, "--config-env="):
			kv = strings.TrimPrefix(a, "--config-env=")
		default:
			continue
		}
		if key := strings.ToLower(strings.SplitN(kv, "=", 2)[0]); strings.HasPrefix(key, "core.fsync") {
			return fmt.Errorf("%w: %s", ErrPinnedConfig, key)
		}
	}
	return nil
}

// Run runs git and waits for it. A failure is an *Error with the captured stderr.
func (r *Runner) Run(ctx context.Context, c Cmd) error {
	if err := checkArgs(c.Args); err != nil {
		return err
	}
	env := append([]string(nil), r.env...)
	for _, kv := range c.Env {
		k, _, _ := strings.Cut(kv, "=")
		if !callerEnv[k] {
			return fmt.Errorf("gitexec: caller may not set %s", k)
		}
		env = append(env, kv)
	}
	if len(c.Config) > 0 {
		n := len(pinned)
		for i, e := range env {
			if strings.HasPrefix(e, "GIT_CONFIG_COUNT=") {
				env[i] = "GIT_CONFIG_COUNT=" + strconv.Itoa(n+len(c.Config))
			}
		}
		for i, kv := range c.Config {
			if strings.HasPrefix(strings.ToLower(kv[0]), "core.fsync") {
				return fmt.Errorf("%w: %s", ErrPinnedConfig, kv[0])
			}
			env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", n+i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", n+i, kv[1]))
		}
	}
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	name, args := r.git, c.Args
	cgroup := r.cgroups[c.Class]
	if cgroup == "" && r.nice && c.Class != Control {
		name, args = wrapNice(r.git, args, c.Class == Maintenance)
	}
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- argv, never a shell; args are built by this package's callers
	cmd.Dir, cmd.Env, cmd.Stdout = c.Dir, env, c.Stdout
	// Feed stdin through our own OS pipe. os/exec waits for its stdin copier even after the
	// process is killed, so a caller reader that never returns (a stalled network stream)
	// would hang Run. Our copier is abandoned instead; it ends when the reader does.
	var stdinW *os.File
	switch in := c.Stdin.(type) {
	case nil:
	case *os.File:
		cmd.Stdin = in
	default:
		pr, pw, err := os.Pipe()
		if err != nil {
			return fmt.Errorf("gitexec: %w", err)
		}
		cmd.Stdin, stdinW = pr, pw
	}
	stderr := &limitedBuffer{limit: r.stderrLimit}
	cmd.Stderr = stderr
	if c.Stderr != nil {
		cmd.Stderr = io.MultiWriter(stderr, c.Stderr)
	}
	attr := &syscall.SysProcAttr{Setpgid: true}
	closeCg, err := useCgroup(attr, cgroup)
	if err != nil {
		return err
	}
	defer closeCg()
	cmd.SysProcAttr = attr
	// git forks helpers (pack-objects, index-pack threads); kill the whole group.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second

	if err := cmd.Start(); err != nil {
		if stdinW != nil {
			_, _ = stdinW.Close(), cmd.Stdin.(*os.File).Close()
		}
		return &Error{Args: c.Args, ExitCode: -1, Err: err}
	}
	copied := make(chan struct{})
	if stdinW != nil {
		_ = cmd.Stdin.(*os.File).Close() // the child has its copy; ours would keep writes blocking
		go func() {
			defer close(copied)
			_, _ = io.Copy(stdinW, c.Stdin) // EPIPE once git exits or stops reading
			_ = stdinW.Close()
		}()
	} else {
		close(copied)
	}
	err = cmd.Wait()
	// Once Run returns normally, stdin is never read again, so the caller may keep reading
	// it. Only when ctx ends is the copier abandoned (a stalled reader can't hang Run).
	select {
	case <-copied:
	case <-ctx.Done():
		// The copier may still be reading stdin, so the caller must not: never report
		// success here, even when git exited 0 (a race TestLinearizableNemesis found).
		select {
		case <-copied:
		default:
			if err == nil {
				return &Error{Args: c.Args, ExitCode: -1, Stderr: stderr.String(), Err: ctx.Err()}
			}
		}
	}
	if err != nil {
		code := -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		return &Error{Args: c.Args, ExitCode: code, Stderr: stderr.String(), Err: err}
	}
	return nil
}

// Output runs git and returns its stdout.
func (r *Runner) Output(ctx context.Context, c Cmd) ([]byte, error) {
	var out bytes.Buffer
	c.Stdout = &out
	err := r.Run(ctx, c)
	return out.Bytes(), err
}

// limitedBuffer keeps the first limit bytes written and notes that the rest was dropped.
type limitedBuffer struct {
	b         bytes.Buffer
	limit     int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	room := max(l.limit-l.b.Len(), 0)
	l.b.Write(p[:min(room, len(p))])
	if len(p) > room {
		l.truncated = true
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	if l.truncated {
		return l.b.String() + "\n[stderr truncated]"
	}
	return l.b.String()
}
