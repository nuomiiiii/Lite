//go:build linux

package dbcore

import (
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func detectEffectiveMemoryBytes() int64 {
	memoryBytes := linuxPhysicalMemoryBytes()
	for _, limitPath := range cgroupMemoryLimitCandidates() {
		if limit := readPositiveMemoryLimit(limitPath); limit > 0 && (memoryBytes <= 0 || limit < memoryBytes) {
			memoryBytes = limit
		}
	}
	return memoryBytes
}

func cgroupMemoryLimitCandidates() []string {
	candidates := make([]string, 0, 8)
	seen := make(map[string]struct{})
	add := func(p string) {
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			candidates = append(candidates, p)
		}
	}
	addAncestors := func(root, rel, filename string) {
		for cur := rel; ; {
			add(filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(cur, "/")), filename))
			if cur == "/" || cur == "." {
				break
			}
			cur = path.Dir(cur)
		}
	}
	if data, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.SplitN(strings.TrimSpace(line), ":", 3)
			if len(fields) != 3 {
				continue
			}
			rel := path.Clean("/" + strings.TrimSpace(fields[2]))
			if fields[0] == "0" && fields[1] == "" {
				addAncestors("/sys/fs/cgroup", rel, "memory.max")
			} else {
				for _, ctrl := range strings.Split(fields[1], ",") {
					if ctrl == "memory" {
						addAncestors("/sys/fs/cgroup/memory", rel, "memory.limit_in_bytes")
						break
					}
				}
			}
		}
	}
	add("/sys/fs/cgroup/memory.max")
	add("/sys/fs/cgroup/memory/memory.limit_in_bytes")
	return candidates
}

func linuxPhysicalMemoryBytes() int64 {
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		return 0
	}
	return int64(info.Totalram) * int64(info.Unit)
}

func readPositiveMemoryLimit(path string) int64 {
	content, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	value := strings.TrimSpace(string(content))
	if value == "" || value == "max" {
		return 0
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n <= 0 || n >= 1<<60 {
		return 0
	}
	return n
}
