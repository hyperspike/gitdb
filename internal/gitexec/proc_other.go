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

func wrapNice(git string, args []string) (string, []string) {
	nice, err := exec.LookPath("nice")
	if err != nil {
		return git, args
	}
	return nice, append([]string{"-n", "10", git}, args...)
}

// CgroupsAvailable is false off Linux.
func CgroupsAvailable(string) bool { return false }
