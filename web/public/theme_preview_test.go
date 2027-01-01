package public

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPreviewCardJPEGShrinksLargeImages(t *testing.T) {
	src := makeOpaquePNG(t, 1600, 900)
	card, err := PreviewCardJPEG(src)
	if err != nil {
		t.Fatalf("PreviewCardJPEG() error = %v", err)
	}
	if len(card) == 0 {
		t.Fatal("PreviewCardJPEG() returned empty card")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(card))
	if err != nil {
		t.Fatalf("decode card: %v", err)
	}
	if cfg.Width > themePreviewCardMaxEdge || cfg.Height > themePreviewCardMaxEdge {
		t.Fatalf("card size %dx%d exceeds %d", cfg.Width, cfg.Height, themePreviewCardMaxEdge)
	}
}

func TestEnsureThemePreviewCardWritesSidecar(t *testing.T) {
	t.Chdir(t.TempDir())
	themeDir := filepath.Join(DataDir, ThemesDir, "glass")
	if err := os.MkdirAll(themeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	previewPath := filepath.Join(themeDir, "preview.png")
	if err := os.WriteFile(previewPath, makeOpaquePNG(t, 1280, 720), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureThemePreviewCard("glass", "preview.png"); err != nil {
		t.Fatalf("EnsureThemePreviewCard() error = %v", err)
	}
	cardPath := filepath.Join(themeDir, themePreviewCardDirName, themePreviewCardFileName)
	info, err := os.Stat(cardPath)
	if err != nil {
		t.Fatalf("card sidecar missing: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("card sidecar is empty")
	}
}

func TestEnsureThemePreviewCardMigratesLegacyKomariDir(t *testing.T) {
	t.Chdir(t.TempDir())
	themeDir := filepath.Join(DataDir, ThemesDir, "glass")
	legacyDir := filepath.Join(themeDir, legacyThemePreviewCardDirName)
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	previewPath := filepath.Join(themeDir, "preview.png")
	if err := os.WriteFile(previewPath, makeOpaquePNG(t, 1280, 720), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, themePreviewCardFileName), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureThemePreviewCard("glass", "preview.png"); err != nil {
		t.Fatalf("EnsureThemePreviewCard() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(themeDir, themePreviewCardDirName, themePreviewCardFileName)); err != nil {
		t.Fatalf(".lite card missing: %v", err)
	}
	if _, err := os.Stat(legacyDir); !os.IsNotExist(err) {
		t.Fatal("legacy .komari cache should have been migrated")
	}
}

func TestEnsureThemePreviewCardRejectsSymlinkEscape(t *testing.T) {
	t.Chdir(t.TempDir())
	outsideDir := t.TempDir()
	outsidePNG := filepath.Join(outsideDir, "outside.png")
	if err := os.WriteFile(outsidePNG, makeOpaquePNG(t, 1280, 720), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("realpath-containment-preview-source-escape", func(t *testing.T) {
		themeDir := filepath.Join(DataDir, ThemesDir, "sim-sym-preview")
		if err := os.MkdirAll(themeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		previewPath := filepath.Join(themeDir, "preview.png")
		if err := os.WriteFile(previewPath, makeOpaquePNG(t, 1280, 720), 0o644); err != nil {
			t.Fatal(err)
		}
		realPreview, _ := filepath.EvalSymlinks(mustAbs(t, previewPath))
		realOutside, _ := filepath.EvalSymlinks(mustAbs(t, outsidePNG))
		origEval := evalSymlinksFn
		t.Cleanup(func() { evalSymlinksFn = origEval })
		evalSymlinksFn = func(p string) (string, error) {
			resolved, err := origEval(p)
			if err != nil {
				return "", err
			}
			if resolved == realPreview {
				return realOutside, nil
			}
			return resolved, nil
		}
		if err := EnsureThemePreviewCard("sim-sym-preview", "preview.png"); err == nil {
			t.Fatal("EnsureThemePreviewCard accepted preview resolving outside theme dir")
		}
		info, err := os.Stat(previewPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ensureThemePreviewCardFile("sim-sym-preview", "preview.png", info); err == nil {
			t.Fatal("ensureThemePreviewCardFile accepted preview resolving outside theme dir")
		}
		if _, err := os.Stat(filepath.Join(themeDir, themePreviewCardDirName, themePreviewCardFileName)); !os.IsNotExist(err) {
			t.Fatalf("preview card should not have been generated for escaped preview: err=%v", err)
		}
	})

	t.Run("os-symlink-or-junction-escape", func(t *testing.T) {
		themeDir := filepath.Join(DataDir, ThemesDir, "sym-preview")
		if err := os.MkdirAll(themeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(themeDir, "preview.png")
		if err := os.Symlink(outsidePNG, linkPath); err == nil {
			if err := EnsureThemePreviewCard("sym-preview", "preview.png"); err == nil {
				t.Fatal("EnsureThemePreviewCard accepted preview symlink pointing outside theme dir")
			}
			info, err := os.Stat(linkPath)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ensureThemePreviewCardFile("sym-preview", "preview.png", info); err == nil {
				t.Fatal("ensureThemePreviewCardFile accepted preview symlink pointing outside theme dir")
			}
			if _, err := os.Stat(filepath.Join(themeDir, themePreviewCardDirName, themePreviewCardFileName)); !os.IsNotExist(err) {
				t.Fatalf("preview card should not have been generated for symlink escape: err=%v", err)
			}
		} else if runtime.GOOS == "windows" {
			escapedDir := filepath.Join(themeDir, "escaped")
			if out, jErr := exec.Command("cmd", "/c", "mklink", "/J", escapedDir, outsideDir).CombinedOutput(); jErr != nil {
				t.Skipf("NTFS junction unavailable: %v (%s)", jErr, string(out))
			}
			if err := EnsureThemePreviewCard("sym-preview", "escaped/outside.png"); err == nil {
				t.Fatal("EnsureThemePreviewCard accepted preview inside junction pointing outside theme dir")
			}
			info, err := os.Stat(filepath.Join(escapedDir, "outside.png"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ensureThemePreviewCardFile("sym-preview", filepath.Join("escaped", "outside.png"), info); err == nil {
				t.Fatal("ensureThemePreviewCardFile accepted preview inside junction pointing outside theme dir")
			}
		} else {
			t.Fatalf("os.Symlink failed on %s: %v", runtime.GOOS, err)
		}

		// Symlinked/junctioned .lite cache directory must also be rejected.
		cacheThemeDir := filepath.Join(DataDir, ThemesDir, "sym-cache")
		if err := os.MkdirAll(cacheThemeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cacheThemeDir, "preview.png"), makeOpaquePNG(t, 1280, 720), 0o644); err != nil {
			t.Fatal(err)
		}
		outsideCacheDir := t.TempDir()
		cacheLink := filepath.Join(cacheThemeDir, themePreviewCardDirName)
		if err := os.Symlink(outsideCacheDir, cacheLink); err != nil {
			if runtime.GOOS != "windows" {
				t.Fatal(err)
			}
			if out, jErr := exec.Command("cmd", "/c", "mklink", "/J", cacheLink, outsideCacheDir).CombinedOutput(); jErr != nil {
				t.Skipf("NTFS junction unavailable: %v (%s)", jErr, string(out))
			}
		}
		if err := EnsureThemePreviewCard("sym-cache", "preview.png"); err == nil {
			t.Fatal("EnsureThemePreviewCard wrote into symlinked/junctioned .lite cache dir")
		}
		if _, err := os.Stat(filepath.Join(outsideCacheDir, themePreviewCardFileName)); !os.IsNotExist(err) {
			t.Fatalf("card leaked into outside symlinked/junctioned cache dir: err=%v", err)
		}
	})
}

func TestEnsureThemePreviewCardUsesCanonicalLockKeyAndRejectsMissingTheme(t *testing.T) {
	t.Chdir(t.TempDir())
	themePreviewCardLocks.Range(func(key, _ any) bool {
		themePreviewCardLocks.Delete(key)
		return true
	})

	themeDir := filepath.Join(DataDir, ThemesDir, "glass")
	if err := os.MkdirAll(themeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	previewPath := filepath.Join(themeDir, "preview.png")
	if err := os.WriteFile(previewPath, makeOpaquePNG(t, 1280, 720), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(previewPath)
	if err != nil {
		t.Fatal(err)
	}

	// Non-existent and invalid theme IDs must fail before inserting any lock entry.
	for _, badID := range []string{"nonexistent-theme", "glass.", "glass ", " glass"} {
		if _, err := ensureThemePreviewCardFile(badID, "preview.png", info); err == nil {
			t.Fatalf("ensureThemePreviewCardFile(%q) unexpectedly succeeded", badID)
		}
	}
	var lockKeys []string
	themePreviewCardLocks.Range(func(key, _ any) bool {
		lockKeys = append(lockKeys, key.(string))
		return true
	})
	if len(lockKeys) != 0 {
		t.Fatalf("invalid/missing theme IDs polluted themePreviewCardLocks: %v", lockKeys)
	}

	// Real theme ID must key the lock map by canonical resolved base directory.
	realBaseDir, ok := resolveLocalThemeBaseDir("glass")
	if !ok {
		t.Fatal("resolveLocalThemeBaseDir(glass) failed")
	}
	if _, err := ensureThemePreviewCardFile("glass", "preview.png", info); err != nil {
		t.Fatalf("ensureThemePreviewCardFile(glass) error = %v", err)
	}
	if runtime.GOOS == "windows" {
		// Case-variant alias on Windows must reuse the exact same canonical key.
		if _, err := ensureThemePreviewCardFile("GLASS", "preview.png", info); err != nil {
			t.Fatalf("ensureThemePreviewCardFile(GLASS) error = %v", err)
		}
	}
	themePreviewCardLocks.Range(func(key, _ any) bool {
		lockKeys = append(lockKeys, key.(string))
		return true
	})
	if len(lockKeys) != 1 || lockKeys[0] != realBaseDir {
		t.Fatalf("themePreviewCardLocks keys = %v, want [%q]", lockKeys, realBaseDir)
	}
}

func makeOpaquePNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 80, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
