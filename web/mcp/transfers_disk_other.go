//go:build !unix && !windows

package mcp

func availableDiskBytes(string) (int64, bool) {
	return 0, false
}
