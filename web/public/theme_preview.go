package public

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/pkg/thememanifest"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	themePreviewCardMaxEdge       = 720
	themePreviewCardQuality       = 76
	themePreviewCardDirName       = ".lite"
	legacyThemePreviewCardDirName = ".komari"
	themePreviewCardFileName      = "preview-card.jpg"
	themePreviewMaxPixels         = 40_000_000
	maxThemePreviewReadBytes      = 16 << 20
)

var themePreviewCardLocks sync.Map

func lockThemePreviewCard(themeID string) func() {
	val, _ := themePreviewCardLocks.LoadOrStore(themeID, &sync.Mutex{})
	mu := val.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func isDeclaredThemePreviewPath(themeID, cleanSlash string) bool {
	if isInternalThemeCachePath(cleanSlash) {
		return false
	}
	realBaseDir, ok := resolveLocalThemeBaseDir(themeID)
	if !ok {
		return false
	}
	manifestPath, ok := thememanifest.FindInDir(realBaseDir)
	if !ok {
		return false
	}
	realManifest, _, ok := resolveLocalThemeRegularFile(realBaseDir, manifestPath)
	if !ok {
		return false
	}
	raw, err := os.ReadFile(realManifest)
	if err != nil {
		return false
	}
	var manifest struct {
		Preview string `json:"preview"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return false
	}
	previewRel, ok := cleanAssetSubpath(manifest.Preview)
	if !ok || isInternalThemeCachePath(previewRel) {
		return false
	}
	return previewRel == cleanSlash
}

func isPreviewImagePath(relativePath string) bool {
	switch strings.ToLower(filepath.Ext(relativePath)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		return true
	default:
		return false
	}
}

func setThemeStaticCacheHeaders(c *gin.Context, requestPath string) {
	switch strings.ToLower(filepath.Ext(requestPath)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".svg", ".ico":
		c.Header("Cache-Control", "public, max-age=86400")
	case ".js", ".css", ".woff", ".woff2":
		c.Header("Cache-Control", "public, max-age=31536000")
	default:
		c.Header("Cache-Control", "public, max-age=120")
	}
}

func serveThemeFile(c *gin.Context, themeID, relativePath string) {
	if !validThemeID(themeID) {
		c.Status(http.StatusNotFound)
		return
	}
	cleanSlash, ok := cleanAssetSubpath(relativePath)
	if !ok || isInternalThemeCachePath(cleanSlash) {
		c.Status(http.StatusNotFound)
		return
	}
	cleanPath := filepath.FromSlash(cleanSlash)
	isPreviewCard := c.Query("card") == "1" && isPreviewImagePath(cleanPath) && isDeclaredThemePreviewPath(themeID, cleanSlash)
	if !isPreviewCard {
		if content, mimeType, isGzip, varyEncoding, found := localThemeFileAssetWithContext(c.Request.Context(), themeID, cleanSlash, acceptsGzipEncoding(c)); found {
			setThemeStaticCacheHeaders(c, cleanPath)
			applyThemeScriptWorkerPolicy(c, "/"+cleanSlash, mimeType)
			applyThemePreviewSecurityHeaders(c, mimeType)
			writeStaticAssetResponse(c, mimeType, content, isGzip, varyEncoding)
			return
		}
	}

	localPath, serveMime, found := localThemePlainFilePath(themeID, cleanSlash)
	if !found {
		c.Status(http.StatusNotFound)
		return
	}
	servePath := localPath
	if isPreviewCard {
		if info, err := os.Stat(localPath); err == nil && !info.IsDir() {
			if cardPath, err := ensureThemePreviewCardFile(themeID, cleanPath, info); err == nil && cardPath != "" {
				servePath = cardPath
				serveMime = contentTypeForPath(servePath)
			}
		}
	}

	setThemeStaticCacheHeaders(c, servePath)
	applyThemeScriptWorkerPolicy(c, "/"+cleanSlash, serveMime)
	applyThemePreviewSecurityHeaders(c, serveMime)
	c.Header("Content-Type", serveMime)
	c.File(servePath)
}

// EnsureThemePreviewCard generates a card-sized JPEG for an installed theme
// preview so later admin requests can avoid transferring the original screenshot.
func EnsureThemePreviewCard(themeID, previewRelativePath string) error {
	if !validThemeID(themeID) || strings.TrimSpace(previewRelativePath) == "" {
		return nil
	}
	cleanSlash, ok := cleanAssetSubpath(previewRelativePath)
	if !ok || isInternalThemeCachePath(cleanSlash) || !isPreviewImagePath(cleanSlash) {
		return nil
	}
	realBaseDir, ok := resolveLocalThemeBaseDir(themeID)
	if !ok {
		return os.ErrNotExist
	}
	cleanPath := filepath.FromSlash(cleanSlash)
	if !isSafePath(realBaseDir, cleanPath) {
		return nil
	}
	_, info, ok := resolveLocalThemeRegularFile(realBaseDir, filepath.Join(realBaseDir, cleanPath))
	if !ok {
		return os.ErrNotExist
	}
	_, err := ensureThemePreviewCardFile(themeID, cleanPath, info)
	return err
}

func ensureThemePreviewCardFile(themeID, cleanPath string, source os.FileInfo) (string, error) {
	realBaseDir, ok := resolveLocalThemeBaseDir(themeID)
	if !ok {
		return "", fmt.Errorf("theme directory is unavailable")
	}

	unlock := lockThemePreviewCard(realBaseDir)
	defer unlock()

	realBaseDir, ok = resolveLocalThemeBaseDir(themeID)
	if !ok {
		return "", fmt.Errorf("theme directory is unavailable")
	}
	cleanSlash, ok := cleanAssetSubpath(filepath.ToSlash(cleanPath))
	if !ok || isInternalThemeCachePath(cleanSlash) {
		return "", fmt.Errorf("invalid preview image path")
	}
	cleanPath = filepath.FromSlash(cleanSlash)
	realSourcePath, _, ok := resolveLocalThemeRegularFile(realBaseDir, filepath.Join(realBaseDir, cleanPath))
	if !ok {
		return "", fmt.Errorf("preview image escapes theme directory")
	}
	if err := rejectSymlinkPreviewCacheDirs(realBaseDir); err != nil {
		return "", err
	}
	if err := migrateLegacyThemePreviewCardDir(realBaseDir); err != nil {
		return "", err
	}
	if err := rejectSymlinkPreviewCacheDirs(realBaseDir); err != nil {
		return "", err
	}
	cardDir := filepath.Join(realBaseDir, themePreviewCardDirName)
	cardPath := filepath.Join(cardDir, themePreviewCardFileName)
	metaPath := cardPath + ".src"

	expected := sourceFingerprint(cleanPath, source)
	if realMetaPath, _, metaOK := resolveContainedRealPath(realBaseDir, metaPath); metaOK {
		if current, err := os.ReadFile(realMetaPath); err == nil && string(current) == expected {
			if realCardPath, _, cardOK := resolveContainedRealPath(realBaseDir, cardPath); cardOK {
				if info, err := os.Stat(realCardPath); err == nil && info.Mode().IsRegular() {
					_ = os.RemoveAll(filepath.Join(realBaseDir, legacyThemePreviewCardDirName))
					return realCardPath, nil
				}
			}
		}
	}

	card, err := previewCardJPEGFromFile(realSourcePath)
	if err != nil {
		return "", err
	}
	if card == nil {
		return "", nil
	}
	if err := os.MkdirAll(cardDir, 0o755); err != nil {
		return "", err
	}
	if err := rejectSymlinkPreviewCacheDirs(realBaseDir); err != nil {
		return "", err
	}
	if err := writeFileAtomic(cardDir, cardPath, card, 0o644); err != nil {
		return "", err
	}
	if err := writeFileAtomic(cardDir, metaPath, []byte(expected), 0o644); err != nil {
		return "", err
	}
	_ = os.RemoveAll(filepath.Join(realBaseDir, legacyThemePreviewCardDirName))
	return cardPath, nil
}

func rejectSymlinkPreviewCacheDirs(realBaseDir string) error {
	for _, dirName := range []string{themePreviewCardDirName, legacyThemePreviewCardDirName} {
		dirPath := filepath.Join(realBaseDir, dirName)
		info, err := os.Lstat(dirPath)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !info.IsDir() {
			return fmt.Errorf("preview cache path %s is not a real directory", dirName)
		}
		if _, _, ok := resolveContainedRealPath(realBaseDir, dirPath); !ok {
			return fmt.Errorf("preview cache path %s escapes theme directory", dirName)
		}
	}
	return nil
}

func writeFileAtomic(dir, targetPath string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(dir, ".preview-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func migrateLegacyThemePreviewCardDir(themeBasePath string) error {
	current := filepath.Join(themeBasePath, themePreviewCardDirName)
	legacy := filepath.Join(themeBasePath, legacyThemePreviewCardDirName)
	_, currentErr := os.Stat(current)
	_, legacyErr := os.Stat(legacy)
	switch {
	case os.IsNotExist(legacyErr):
		return nil
	case legacyErr != nil:
		return legacyErr
	case os.IsNotExist(currentErr):
		return os.Rename(legacy, current)
	case currentErr != nil:
		return currentErr
	default:
		return nil
	}
}

func sourceFingerprint(relativePath string, info os.FileInfo) string {
	return relativePath + "|" + strconv.FormatInt(info.Size(), 10) + "|" + strconv.FormatInt(info.ModTime().UnixNano(), 10)
}

func previewCardJPEGFromFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, maxThemePreviewReadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(content) > maxThemePreviewReadBytes {
		return nil, fmt.Errorf("preview image exceeds %d bytes", maxThemePreviewReadBytes)
	}
	return PreviewCardJPEG(content)
}

// PreviewCardJPEG returns a resized JPEG suitable for admin theme cards.
// A nil slice means the original is already small enough to serve as-is.
func PreviewCardJPEG(src []byte) ([]byte, error) {
	if len(src) == 0 {
		return nil, fmt.Errorf("empty image")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(src))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, fmt.Errorf("invalid image size")
	}
	if cfg.Width > themePreviewMaxPixels/cfg.Height {
		return nil, fmt.Errorf("image is too large to preview")
	}

	maxEdge := cfg.Width
	if cfg.Height > maxEdge {
		maxEdge = cfg.Height
	}
	if maxEdge <= themePreviewCardMaxEdge && len(src) <= 80*1024 {
		return nil, nil
	}

	img, _, err := image.Decode(bytes.NewReader(src))
	if err != nil {
		return nil, err
	}
	bounds := img.Bounds()
	width := bounds.Dx()
	height := bounds.Dy()
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("invalid decoded image")
	}
	if width <= themePreviewCardMaxEdge && height <= themePreviewCardMaxEdge && len(src) <= 80*1024 {
		return nil, nil
	}

	scale := float64(themePreviewCardMaxEdge) / float64(width)
	if height > width {
		scale = float64(themePreviewCardMaxEdge) / float64(height)
	}
	if scale > 1 {
		scale = 1
	}
	targetW := int(float64(width)*scale + 0.5)
	targetH := int(float64(height)*scale + 0.5)
	if targetW < 1 {
		targetW = 1
	}
	if targetH < 1 {
		targetH = 1
	}

	dst := image.NewRGBA(image.Rect(0, 0, targetW, targetH))
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, bounds, draw.Over, nil)

	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: themePreviewCardQuality}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
