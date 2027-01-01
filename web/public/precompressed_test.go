package public

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/gin-gonic/gin"
)

func gzipMust(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAcceptsGzipEncoding(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		header string
		want   bool
	}{
		{"", false},
		{"br, deflate", false},
		{"gzip, deflate, br", true},
		{"br, gzip;q=0.8", true},
		{"gzip;q=0", false},
		{"gzip;q=0.0, br", false},
	}
	for _, tt := range tests {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		req := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
		if tt.header != "" {
			req.Header.Set("Accept-Encoding", tt.header)
		}
		c.Request = req
		if got := acceptsGzipEncoding(c); got != tt.want {
			t.Fatalf("acceptsGzipEncoding(%q) = %v, want %v", tt.header, got, tt.want)
		}
	}
}

func TestLocalThemePrecompressedAssetServing(t *testing.T) {
	t.Chdir(t.TempDir())
	themeDir := filepath.Join(DataDir, ThemesDir, "gzip-test", "dist", "assets")
	if err := os.MkdirAll(themeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw := []byte("console.log('hello precompressed asset');")
	gz := gzipMust(t, raw)
	if err := os.WriteFile(filepath.Join(themeDir, "app.js.gz"), gz, 0o644); err != nil {
		t.Fatal(err)
	}

	gotGz, mimeType, isGz, varyGz, ok := localThemeFileAsset("gzip-test", "dist/assets/app.js", true)
	if !ok || !isGz || !varyGz || !bytes.Equal(gotGz, gz) {
		t.Fatalf("preferGzip read failed: ok=%v isGz=%v vary=%v mime=%q len=%d", ok, isGz, varyGz, mimeType, len(gotGz))
	}

	gotRaw, mimeType, isGz, varyRaw, ok := localThemeFileAsset("gzip-test", "dist/assets/app.js", false)
	if !ok || isGz || !varyRaw || !bytes.Equal(gotRaw, raw) {
		t.Fatalf("fallback gunzip read failed: ok=%v isGz=%v vary=%v mime=%q body=%q", ok, isGz, varyRaw, mimeType, string(gotRaw))
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/themes/:id/*path", func(c *gin.Context) {
		serveThemeFile(c, c.Param("id"), c.Param("path"))
	})

	recGz := httptest.NewRecorder()
	reqGz := httptest.NewRequest(http.MethodGet, "/themes/gzip-test/dist/assets/app.js", nil)
	reqGz.Header.Set("Accept-Encoding", "gzip, br")
	r.ServeHTTP(recGz, reqGz)
	if recGz.Code != http.StatusOK || recGz.Header().Get("Content-Encoding") != "gzip" || recGz.Header().Get("Vary") != "Accept-Encoding" || !bytes.Equal(recGz.Body.Bytes(), gz) {
		t.Fatalf("gzip response mismatch: code=%d encoding=%q vary=%q", recGz.Code, recGz.Header().Get("Content-Encoding"), recGz.Header().Get("Vary"))
	}

	recPlain := httptest.NewRecorder()
	reqPlain := httptest.NewRequest(http.MethodGet, "/themes/gzip-test/dist/assets/app.js", nil)
	r.ServeHTTP(recPlain, reqPlain)
	if recPlain.Code != http.StatusOK || recPlain.Header().Get("Content-Encoding") != "" || recPlain.Header().Get("Vary") != "Accept-Encoding" || !bytes.Equal(recPlain.Body.Bytes(), raw) {
		t.Fatalf("plain response mismatch: code=%d encoding=%q vary=%q body=%q", recPlain.Code, recPlain.Header().Get("Content-Encoding"), recPlain.Header().Get("Vary"), recPlain.Body.String())
	}
	if recPlain.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header: %q", recPlain.Header().Get("X-Content-Type-Options"))
	}

	// Third-party theme SVG must be served with sandbox CSP + nosniff.
	svgBody := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	if err := os.WriteFile(filepath.Join(themeDir, "icon.svg"), svgBody, 0o644); err != nil {
		t.Fatal(err)
	}
	recSVG := httptest.NewRecorder()
	reqSVG := httptest.NewRequest(http.MethodGet, "/themes/gzip-test/dist/assets/icon.svg", nil)
	r.ServeHTTP(recSVG, reqSVG)
	if recSVG.Code != http.StatusOK {
		t.Fatalf("svg response status = %d", recSVG.Code)
	}
	if recSVG.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("svg missing nosniff")
	}
	if got := recSVG.Header().Get("Content-Security-Policy"); got != "default-src 'none'; style-src 'unsafe-inline'; sandbox" {
		t.Fatalf("svg CSP = %q", got)
	}

	// Backslash traversal must be rejected.
	recTrav := httptest.NewRecorder()
	reqTrav := httptest.NewRequest(http.MethodGet, "/themes/gzip-test/dist/assets/..%5C..%5CLite-theme.json", nil)
	r.ServeHTTP(recTrav, reqTrav)
	if recTrav.Code != http.StatusNotFound {
		t.Fatalf("backslash traversal status = %d, want 404", recTrav.Code)
	}

	// localThemePlainFilePath shares the same validation and path resolution.
	plainPath, plainMIME, ok := localThemePlainFilePath("gzip-test", "dist/assets/icon.svg")
	if !ok || filepath.Base(plainPath) != "icon.svg" || plainMIME == "" {
		t.Fatalf("localThemePlainFilePath valid failed: ok=%v path=%q mime=%q", ok, plainPath, plainMIME)
	}
	if _, _, ok := localThemePlainFilePath("../escape", "dist/assets/icon.svg"); ok {
		t.Fatal("localThemePlainFilePath must reject invalid theme ID")
	}
	if _, _, ok := localThemePlainFilePath("gzip-test", "dist/assets"); ok {
		t.Fatal("localThemePlainFilePath must reject directories")
	}
	if _, _, ok := localThemePlainFilePath("gzip-test", `dist\assets\icon.svg`); ok {
		t.Fatal("localThemePlainFilePath must reject backslash traversal")
	}
}

func TestLocalThemeHardeningRejectsDotIDsHiddenCacheAndSymlinkEscapes(t *testing.T) {
	t.Chdir(t.TempDir())

	// Create sensitive file outside the theme directories (simulating ./data/lite-instance.key).
	secretPath := filepath.Join(DataDir, "lite-instance.key")
	if err := os.MkdirAll(filepath.Join(DataDir, ThemesDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretPath, []byte("SUPER_SECRET_INSTANCE_KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	secretGzPath := filepath.Join(DataDir, "secret.gz")
	if err := os.WriteFile(secretGzPath, gzipMust(t, []byte("GZIPPED_SECRET_KEY")), 0o600); err != nil {
		t.Fatal(err)
	}

	// (a) Dot-prefixed theme IDs and control characters must be rejected.
	if err := os.MkdirAll(filepath.Join(DataDir, ThemesDir, ".stage-foo", "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(DataDir, ThemesDir, ".stage-foo", "Lite-theme.json"), []byte(`{"short":".stage-foo"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(DataDir, ThemesDir, ".stage-foo", "dist", "index.html"), []byte("staged"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, badID := range []string{"", "   ", ".", "..", ".stage-foo", ".deleted-1", ".previous-x", "glass.", "glass ", " glass", "glass\t", "bad/id", `bad\id`, "bad\x00id", "bad\nid", "bad:id"} {
		if validThemeID(badID) {
			t.Fatalf("validThemeID(%q) = true, want false", badID)
		}
		if IsLocalThemeUsable(badID) {
			t.Fatalf("IsLocalThemeUsable(%q) = true, want false", badID)
		}
	}

	// Set up legitimate Lite-theme.json and Komari komari-theme.json themes.
	writeTheme := func(id, manifestName string) string {
		base := filepath.Join(DataDir, ThemesDir, id)
		if err := os.MkdirAll(filepath.Join(base, DistDir, "assets"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, manifestName), []byte(`{"short":"`+id+`","preview":"preview.png"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, DistDir, IndexFile), []byte("<html>"+id+"</html>"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, DistDir, "assets", "app.js"), []byte("console.log('"+id+"');"), 0o644); err != nil {
			t.Fatal(err)
		}
		return base
	}
	liteBase := writeTheme("lite-valid", "Lite-theme.json")
	komariBase := writeTheme("komari_valid", "komari-theme.json")

	// Seed hidden internal cache files under .lite and .komari.
	for _, dirName := range []string{themePreviewCardDirName, legacyThemePreviewCardDirName} {
		cacheDir := filepath.Join(liteBase, dirName)
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cacheDir, "preview-card.jpg"), []byte("jpg"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cacheDir, "preview-card.jpg.src"), []byte("preview.png|1|2"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/themes/:id/*path", func(c *gin.Context) {
		serveThemeFile(c, c.Param("id"), c.Param("path"))
	})

	// (a) HTTP requests to dot-prefixed theme IDs must return 404.
	for _, reqPath := range []string{
		"/themes/./dist/index.html",
		"/themes/.stage-foo/dist/index.html",
		"/themes/.stage-foo/Lite-theme.json",
	} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, reqPath, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status=%d, want 404", reqPath, rec.Code)
		}
	}

	// (b) Internal preview cache files (.lite / .komari) must return 404.
	for _, reqPath := range []string{
		"/themes/lite-valid/.lite/preview-card.jpg.src",
		"/themes/lite-valid/.lite/preview-card.jpg",
		"/themes/lite-valid/.komari/preview-card.jpg",
		"/themes/lite-valid/.LITE/preview-card.jpg.src",
	} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, reqPath, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status=%d, want 404", reqPath, rec.Code)
		}
	}

	// (d) Legitimate Lite-theme.json and komari-theme.json themes must serve cleanly.
	for _, tc := range []struct {
		id       string
		manifest string
	}{
		{"lite-valid", "Lite-theme.json"},
		{"komari_valid", "komari-theme.json"},
	} {
		if !IsLocalThemeUsable(tc.id) {
			t.Fatalf("IsLocalThemeUsable(%q) = false, want true", tc.id)
		}
		for _, sub := range []string{tc.manifest, "dist/assets/app.js"} {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/themes/"+tc.id+"/"+sub, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /themes/%s/%s status=%d, want 200", tc.id, sub, rec.Code)
			}
		}
	}

	// (c) Symlinks pointing outside the theme directory must be rejected.
	absSecret, err := filepath.Abs(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	absSecretGz, err := filepath.Abs(secretGzPath)
	if err != nil {
		t.Fatal(err)
	}
	absCacheMeta, err := filepath.Abs(filepath.Join(liteBase, themePreviewCardDirName, "preview-card.jpg.src"))
	if err != nil {
		t.Fatal(err)
	}

	assertRejectedEscapePaths := func(t *testing.T, plainRel, gzRel, cacheRel string) {
		t.Helper()
		if _, _, _, _, ok := localThemeFileAsset("lite-valid", plainRel, false); ok {
			t.Fatalf("localThemeFileAsset served %s escaping theme dir", plainRel)
		}
		if _, _, ok := localThemePlainFilePath("lite-valid", plainRel); ok {
			t.Fatalf("localThemePlainFilePath served %s escaping theme dir", plainRel)
		}
		if _, _, _, _, ok := localThemeFileAsset("lite-valid", gzRel, true); ok {
			t.Fatalf("localThemeFileAsset served .gz %s escaping theme dir (gzip)", gzRel)
		}
		if _, _, _, _, ok := localThemeFileAsset("lite-valid", gzRel, false); ok {
			t.Fatalf("localThemeFileAsset gunzipped .gz %s escaping theme dir", gzRel)
		}
		if cacheRel != "" {
			if _, _, _, _, ok := localThemeFileAsset("lite-valid", cacheRel, false); ok {
				t.Fatalf("localThemeFileAsset served %s pointing into internal .lite cache", cacheRel)
			}
		}
		for _, tc := range []struct {
			path string
			gzip bool
		}{
			{"/themes/lite-valid/" + plainRel, false},
			{"/themes/lite-valid/" + gzRel, true},
			{"/themes/lite-valid/" + gzRel, false},
		} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.gzip {
				req.Header.Set("Accept-Encoding", "gzip")
			}
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("GET %s (gzip=%v) status=%d body=%q, want 404", tc.path, tc.gzip, rec.Code, rec.Body.String())
			}
		}
	}

	// Deterministic realpath containment verification across all platforms (including
	// unprivileged Windows where os.Symlink requires SeCreateSymbolicLinkPrivilege).
	t.Run("realpath-containment-file-gz-and-cache-escape", func(t *testing.T) {
		fakePlain := filepath.Join(liteBase, DistDir, "assets", "sim-leak.js")
		fakeGz := filepath.Join(liteBase, DistDir, "assets", "sim-leak-gz.js.gz")
		fakeCache := filepath.Join(liteBase, DistDir, "assets", "sim-leak-cache.txt")
		for _, p := range []string{fakePlain, fakeGz, fakeCache} {
			if err := os.WriteFile(p, []byte("placeholder"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		absFakePlain, _ := filepath.EvalSymlinks(mustAbs(t, fakePlain))
		absFakeGz, _ := filepath.EvalSymlinks(mustAbs(t, fakeGz))
		absFakeCache, _ := filepath.EvalSymlinks(mustAbs(t, fakeCache))
		realSecret, _ := filepath.EvalSymlinks(absSecret)
		realSecretGz, _ := filepath.EvalSymlinks(absSecretGz)
		realCacheMeta, _ := filepath.EvalSymlinks(absCacheMeta)

		origEval := evalSymlinksFn
		t.Cleanup(func() { evalSymlinksFn = origEval })
		evalSymlinksFn = func(p string) (string, error) {
			resolved, err := origEval(p)
			if err != nil {
				return "", err
			}
			switch resolved {
			case absFakePlain:
				return realSecret, nil
			case absFakeGz:
				return realSecretGz, nil
			case absFakeCache:
				return realCacheMeta, nil
			default:
				return resolved, nil
			}
		}
		assertRejectedEscapePaths(t, "dist/assets/sim-leak.js", "dist/assets/sim-leak-gz.js", "dist/assets/sim-leak-cache.txt")
	})

	// Real OS symlink / Windows NTFS junction escape test.
	t.Run("os-symlink-or-junction-escape", func(t *testing.T) {
		plainLink := filepath.Join(liteBase, DistDir, "assets", "leak.js")
		if err := os.Symlink(absSecret, plainLink); err == nil {
			gzLink := filepath.Join(liteBase, DistDir, "assets", "leak-gz.js.gz")
			if err := os.Symlink(absSecretGz, gzLink); err != nil {
				t.Fatal(err)
			}
			cacheLink := filepath.Join(liteBase, DistDir, "assets", "leak-cache.txt")
			if err := os.Symlink(absCacheMeta, cacheLink); err != nil {
				t.Fatal(err)
			}
			assertRejectedEscapePaths(t, "dist/assets/leak.js", "dist/assets/leak-gz.js", "dist/assets/leak-cache.txt")

			outsideThemeDir := filepath.Join(t.TempDir(), "outside-theme")
			if err := os.MkdirAll(filepath.Join(outsideThemeDir, DistDir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(outsideThemeDir, "Lite-theme.json"), []byte(`{"short":"escaped-theme"}`), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(outsideThemeDir, DistDir, IndexFile), []byte("outside"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outsideThemeDir, filepath.Join(DataDir, ThemesDir, "escaped-theme")); err != nil {
				t.Fatal(err)
			}
			if IsLocalThemeUsable("escaped-theme") {
				t.Fatal("IsLocalThemeUsable accepted symlinked theme directory outside ./data/theme")
			}
			recEsc := httptest.NewRecorder()
			r.ServeHTTP(recEsc, httptest.NewRequest(http.MethodGet, "/themes/escaped-theme/dist/index.html", nil))
			if recEsc.Code != http.StatusNotFound {
				t.Fatalf("GET symlinked theme dir status=%d, want 404", recEsc.Code)
			}
			return
		}
		if runtime.GOOS != "windows" {
			t.Fatalf("os.Symlink failed on %s", runtime.GOOS)
		}
		// On unprivileged Windows, NTFS directory junctions work without elevation
		// and exercise real OS filepath.EvalSymlinks containment.
		absDataDir := mustAbs(t, DataDir)
		junctionAssets := filepath.Join(liteBase, DistDir, "escaped-data")
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", junctionAssets, absDataDir).CombinedOutput(); err != nil {
			t.Skipf("NTFS junction unavailable: %v (%s)", err, string(out))
		}
		assertRejectedEscapePaths(t, "dist/escaped-data/lite-instance.key", "dist/escaped-data/secret", "")

		outsideThemeDir := filepath.Join(t.TempDir(), "outside-theme")
		if err := os.MkdirAll(filepath.Join(outsideThemeDir, DistDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outsideThemeDir, "Lite-theme.json"), []byte(`{"short":"escaped-theme"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outsideThemeDir, DistDir, IndexFile), []byte("outside"), 0o644); err != nil {
			t.Fatal(err)
		}
		themeJunction := filepath.Join(DataDir, ThemesDir, "escaped-theme")
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", themeJunction, outsideThemeDir).CombinedOutput(); err != nil {
			t.Fatalf("mklink /J theme dir: %v (%s)", err, string(out))
		}
		if IsLocalThemeUsable("escaped-theme") {
			t.Fatal("IsLocalThemeUsable accepted junctioned theme directory outside ./data/theme")
		}
		recEsc := httptest.NewRecorder()
		r.ServeHTTP(recEsc, httptest.NewRequest(http.MethodGet, "/themes/escaped-theme/dist/index.html", nil))
		if recEsc.Code != http.StatusNotFound {
			t.Fatalf("GET junctioned theme dir status=%d, want 404", recEsc.Code)
		}
	})

	// Suppress unused warning while keeping komariBase verified.
	if _, err := os.Stat(filepath.Join(komariBase, "komari-theme.json")); err != nil {
		t.Fatal(err)
	}
}

func mustAbs(t *testing.T, p string) string {
	t.Helper()
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}
