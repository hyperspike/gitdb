package node

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// DiskLoad reports the capacity and usage of the filesystem holding dir. M0 reports the whole
// filesystem; per-repo accounting comes with real repos.
func DiskLoad(dir string) (Load, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return Load{}, fmt.Errorf("node: statfs %s: %w", dir, err)
	}
	bs := uint64(st.Bsize) // #nosec G115 -- block size is positive
	return Load{
		CapacityBytes: int64(st.Blocks * bs),              // #nosec G115 -- fits: filesystem sizes are < 2^63
		UsedBytes:     int64((st.Blocks - st.Bfree) * bs), // #nosec G115 -- as above
	}, nil
}
