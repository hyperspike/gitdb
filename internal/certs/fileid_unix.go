//go:build unix

package certs

import (
	"io/fs"
	"syscall"
)

// fileID is the file's inode: a file renamed over another has a new one.
func fileID(fi fs.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Ino) //nolint:unconvert // Ino is uint32 on some platforms
	}
	return 0
}
