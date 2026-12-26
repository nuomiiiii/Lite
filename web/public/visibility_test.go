package public

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nuomiiiii/lite/pkg/config"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestVisibilityFrontendsEmbedded(t *testing.T) {
	for _, root := range []string{"systemUI", "bundledThemes/Lite-theme"} {
		content, _, ok := embeddedFileContent(root, "dist/index.html")
		if !ok || !strings.Contains(string(content), "lite-guest-visibility") {
			t.Fatalf("missing adapted %s, run bash scripts/build-frontend.sh before Go tests", root)
		}
	}
}

func TestVisibilityThemeDigestIncludesAssetsAndExcludesInstanceFiles(t *testing.T) {
	root := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("Lite-theme.json", `{"version":"1.3.1"}`)
	write("dist/index.html", "original")
	write("dist/assets/index.js", "source")
	digest := themeDigest(root)
	write("dist/manifest.json", "local PWA")
	write(".lite/preview-card.jpg", "local preview")
	if digest == "" || themeDigest(root) != digest {
		t.Fatal("instance files changed the theme fingerprint")
	}
	write("dist/assets/index.js", "custom JavaScript")
	if modified := themeDigest(root); modified == "" || modified == digest {
		t.Fatal("same-version JavaScript customization did not change the theme fingerprint")
	}
}

func TestVisibilityPreservesSameVersionCustomTheme(t *testing.T) {
	t.Chdir(t.TempDir())
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	config.SetDb(db)
	writeInstalledLiteTheme(t, "1.3.1", "custom-index")
	if err := config.SetMany(map[string]any{config.ThemeKey: DefaultTheme, themeBundleMigrationKey: 1}); err != nil {
		t.Fatal(err)
	}
	if err := EnsureBundledThemes(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(DataDir, ThemesDir, DefaultTheme, DistDir, IndexFile)
	if data, err := os.ReadFile(p); err != nil || string(data) != "custom-index" {
		t.Fatal("same-version custom theme was overwritten")
	}
	if key, _ := indexTemplateSourceIdentity(false, DefaultTheme, "dist/index.html"); !strings.HasPrefix(key, "local:") {
		t.Fatalf("custom index source %q", key)
	}
}
