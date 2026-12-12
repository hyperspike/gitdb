//go:build linux

package gitexec

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// useCgroup starts the process directly in a cgroup v2 directory, so it is never briefly
// outside it. The returned func closes the directory once the process has started.
func useCgroup(attr *syscall.SysProcAttr, dir string) (func(), error) {
	if dir == "" {
		return func() {}, nil
	}
	f, err := os.Open(dir) // #nosec G304 -- operator-configured cgroup path
	if err != nil {
		return nil, fmt.Errorf("gitexec: cgroup %s: %w", dir, err)
	}
	attr.UseCgroupFD = true
	attr.CgroupFD = int(f.Fd()) // #nosec G115 -- file descriptors fit in int
	return func() { _ = f.Close() }, nil
}

// wrapNice runs git under nice and, when present, ionice (idle-ish best effort).
func wrapNice(git string, args []string) (string, []string) {
	nice, err := exec.LookPath("nice")
	if err != nil {
		return git, args
	}
	pre := []string{"-n", "10"}
	if ionice, err := exec.LookPath("ionice"); err == nil {
		pre = append(pre, ionice, "-c", "2", "-n", "7")
	}
	return nice, append(append(pre, git), args...)
}

// CgroupsAvailable reports whether cgroup v2 is mounted and dir can take new processes
// (delegation). Nodes log a warning and use nice/ionice when it can't.
func CgroupsAvailable(dir string) bool {
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		return false
	}
	f, err := os.OpenFile(dir+"/cgroup.procs", os.O_WRONLY, 0) // #nosec G304 -- operator-configured cgroup path
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}
