package public

import (
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// SHA-256 over sorted paths, a NUL and each file's binary SHA-256 for
// upstream Lite-theme v1.3.1. Preview sidecars and the site-specific PWA
// manifest are intentionally excluded and continue to be served locally.
const officialLiteThemeDigest = "1dfa740623a053d2c5142531fb3db7ba272f5a0fcca9ffbc9f12adaecc37024f"

var adaptedTheme = sync.OnceValue(func() bool {
	index, _, ok := embeddedFileContent("bundledThemes/Lite-theme", "dist/index.html")
	return ok && strings.Contains(string(index), "lite-guest-visibility") && embeddedThemeVersion("bundledThemes/Lite-theme") == "1.3.1"
})

var themeDigestCache struct {
	sync.Mutex
	stamp  string
	digest string
}

func themeDigest(root string) string {
	var names []string
	var stamp strings.Builder
	stamp.WriteString(root)
	err := filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		if entry.IsDir() {
			if name == ".lite" {
				return filepath.SkipDir
			}
			return nil
		}
		if name == "dist/manifest.json" {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fs.ErrInvalid
		}
		fmt.Fprintf(&stamp, "\x00%s:%d:%d", name, info.Size(), info.ModTime().UnixNano())
		names = append(names, name)
		return nil
	})
	if err != nil {
		return ""
	}
	themeDigestCache.Lock()
	defer themeDigestCache.Unlock()
	if themeDigestCache.stamp == stamp.String() {
		return themeDigestCache.digest
	}
	sum := sha256.New()
	for _, name := range names {
		file, err := os.Open(filepath.Join(root, filepath.FromSlash(name)))
		if err != nil {
			return ""
		}
		hash := sha256.New()
		_, err = io.Copy(hash, file)
		file.Close()
		if err != nil {
			return ""
		}
		sum.Write([]byte(name + "\x00"))
		sum.Write(hash.Sum(nil))
	}
	themeDigestCache.stamp = stamp.String()
	themeDigestCache.digest = fmt.Sprintf("%x", sum.Sum(nil))
	return themeDigestCache.digest
}

func useAdaptedTheme(themeID, relative string) bool {
	relative = filepath.ToSlash(filepath.Clean(relative))
	if themeID != DefaultTheme || !strings.HasPrefix(relative, "dist/") || relative == "dist/manifest.json" || !adaptedTheme() {
		return false
	}
	root := filepath.Join(DataDir, ThemesDir, themeID)
	// The unmodified release index is 4203 bytes. Skip the tree walk for
	// the bundled application itself and other non-matching installations.
	if info, err := os.Stat(filepath.Join(root, DistDir, IndexFile)); err != nil || info.Size() != 4203 {
		return false
	}
	return themeDigest(root) == officialLiteThemeDigest
}
