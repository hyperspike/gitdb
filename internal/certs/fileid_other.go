//go:build !unix

package certs

import "io/fs"

// fileID is 0 where there is no inode: size and modification time alone
// tell a file's versions apart.
func fileID(fs.FileInfo) uint64 { return 0 }
