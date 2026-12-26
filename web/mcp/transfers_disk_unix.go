//go:build unix

package mcp

import (
	"math"

	"golang.org/x/sys/unix"
)

func availableDiskBytes(dir string) (int64, bool) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, false
	}
	if st.Bsize <= 0 || st.Bavail <= 0 {
		return 0, true
	}
	bsize := uint64(st.Bsize)
	bavail := uint64(st.Bavail)
	if bavail > uint64(math.MaxInt64)/bsize {
		return math.MaxInt64, true
	}
	return int64(bavail * bsize), true
}
