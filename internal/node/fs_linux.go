//go:build linux

package node

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// FSType names the filesystem holding dir. Nodes want XFS (design §3); anything else gets a
// warning at startup.
func FSType(dir string) (string, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return "", fmt.Errorf("node: statfs %s: %w", dir, err)
	}
	switch st.Type {
	case unix.XFS_SUPER_MAGIC:
		return "xfs", nil
	case unix.EXT4_SUPER_MAGIC:
		return "ext4", nil
	case unix.BTRFS_SUPER_MAGIC:
		return "btrfs", nil
	case unix.TMPFS_MAGIC:
		return "tmpfs", nil
	case unix.OVERLAYFS_SUPER_MAGIC:
		return "overlayfs", nil
	default:
		return fmt.Sprintf("0x%x", st.Type), nil
	}
}
