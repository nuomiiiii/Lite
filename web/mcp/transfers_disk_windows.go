//go:build windows

package mcp

import (
	"math"

	"golang.org/x/sys/windows"
)

func availableDiskBytes(dir string) (int64, bool) {
	ptr, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, false
	}
	var freeBytesAvailable uint64
	var totalBytes uint64
	var totalFreeBytes uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &freeBytesAvailable, &totalBytes, &totalFreeBytes); err != nil {
		return 0, false
	}
	if freeBytesAvailable > uint64(math.MaxInt64) {
		return math.MaxInt64, true
	}
	return int64(freeBytesAvailable), true
}
