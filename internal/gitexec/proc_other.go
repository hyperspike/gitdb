//go:build !linux

package gitexec

import (
	"errors"
	"os/exec"
	"syscall"
)

func useCgroup(_ *syscall.SysProcAttr, dir string) (func(), error) {
	if dir != "" {
		return nil, errors.New("gitexec: cgroups need Linux")
	}
	return func() {}, nil
}

func wrapNice(git string, args []string, maint bool) (string, []string) {
	nice, err := exec.LookPath("nice")
	if err != nil {
		return git, args
	}
	n := "10"
	if maint {
		n = "19"
	}
	return nice, append([]string{"-n", n, git}, args...)
}

// CgroupsAvailable is false off Linux.
func CgroupsAvailable(string) bool { return false }
