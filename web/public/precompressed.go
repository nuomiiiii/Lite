package public

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	maxDecompressedAssetBytes    = 16 << 20
	maxConcurrentGunzipFallbacks = 4
	gunzipFallbackWaitTimeout    = 2 * time.Second
	maxGunzipCacheBytes          = 8 << 20
	maxGunzipCacheEntryBytes     = 2 << 20
)

var (
	gunzipFallbackSem = make(chan struct{}, maxConcurrentGunzipFallbacks)

	gunzipCacheMu    sync.RWMutex
	gunzipCache      = make(map[string][]byte)
	gunzipCacheBytes int
)

func acceptsGzipEncoding(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	header := c.GetHeader("Accept-Encoding")
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		segments := strings.Split(part, ";")
		coding := strings.ToLower(strings.TrimSpace(segments[0]))
		if coding != "gzip" {
			continue
		}
		allowed := true
		for _, param := range segments[1:] {
			kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
			if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), "q") {
				if q, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64); err == nil && q <= 0 {
					allowed = false
				}
			}
		}
		if allowed {
			return true
		}
	}
	return false
}

func gunzipAssetFromReader(ctx context.Context, cacheKey string, openFn func() (io.ReadCloser, error)) ([]byte, error) {
	if cacheKey != "" {
		gunzipCacheMu.RLock()
		if cached, ok := gunzipCache[cacheKey]; ok {
			gunzipCacheMu.RUnlock()
			return cached, nil
		}
		gunzipCacheMu.RUnlock()
	}
	if ctx == nil {
		ctx = context.Background()
	}

	timer := time.NewTimer(gunzipFallbackWaitTimeout)
	select {
	case gunzipFallbackSem <- struct{}{}:
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		defer func() { <-gunzipFallbackSem }()
	case <-ctx.Done():
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		return nil, ctx.Err()
	case <-timer.C:
		return nil, context.DeadlineExceeded
	}

	if cacheKey != "" {
		gunzipCacheMu.RLock()
		if cached, ok := gunzipCache[cacheKey]; ok {
			gunzipCacheMu.RUnlock()
			return cached, nil
		}
		gunzipCacheMu.RUnlock()
	}

	rc, err := openFn()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	zr, err := gzip.NewReader(io.LimitReader(rc, maxDecompressedAssetBytes+1))
	if err != nil {
		return nil, err
	}
	defer zr.Close()

	data, err := io.ReadAll(io.LimitReader(zr, maxDecompressedAssetBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDecompressedAssetBytes {
		return nil, io.ErrShortBuffer
	}

	if cacheKey != "" && len(data) <= maxGunzipCacheEntryBytes {
		gunzipCacheMu.Lock()
		if _, exists := gunzipCache[cacheKey]; !exists {
			if gunzipCacheBytes+len(data) > maxGunzipCacheBytes {
				clear(gunzipCache)
				gunzipCacheBytes = 0
			}
			gunzipCache[cacheKey] = data
			gunzipCacheBytes += len(data)
		}
		gunzipCacheMu.Unlock()
	}
	return data, nil
}

func cleanAssetSubpath(relativePath string) (string, bool) {
	if strings.Contains(relativePath, `\`) {
		return "", false
	}
	trimmed := strings.TrimPrefix(relativePath, "/")
	if trimmed == "" {
		return "", false
	}
	cleanPath := path.Clean(trimmed)
	if cleanPath == "." || cleanPath == ".." || strings.HasPrefix(cleanPath, "../") || strings.HasPrefix(cleanPath, "/") {
		return "", false
	}
	return cleanPath, true
}

func embeddedFileAsset(root, relativePath string, preferGzip bool) ([]byte, string, bool, bool, bool) {
	return embeddedFileAssetWithContext(context.Background(), root, relativePath, preferGzip)
}

func embeddedFileAssetWithContext(ctx context.Context, root, relativePath string, preferGzip bool) ([]byte, string, bool, bool, bool) {
	cleanPath, ok := cleanAssetSubpath(relativePath)
	if !ok {
		return nil, "", false, false, false
	}
	fullPath := path.Join(root, cleanPath)
	mimeType := contentTypeForPath(cleanPath)
	canGzip := !strings.HasSuffix(strings.ToLower(cleanPath), ".gz")
	if preferGzip && canGzip {
		if gz, err := fs.ReadFile(PublicFS, fullPath+".gz"); err == nil {
			return gz, mimeType, true, true, true
		}
	}
	if raw, err := fs.ReadFile(PublicFS, fullPath); err == nil {
		hasGz := false
		if canGzip {
			if _, statErr := fs.Stat(PublicFS, fullPath+".gz"); statErr == nil {
				hasGz = true
			}
		}
		return raw, mimeType, false, hasGz, true
	}
	if canGzip {
		if _, statErr := fs.Stat(PublicFS, fullPath+".gz"); statErr == nil {
			raw, err := gunzipAssetFromReader(ctx, "emb:"+fullPath+".gz", func() (io.ReadCloser, error) {
				return PublicFS.Open(fullPath + ".gz")
			})
			if err == nil {
				return raw, mimeType, false, true, true
			}
		}
	}
	return nil, "", false, false, false
}

func localThemeFileAsset(themeID, relativePath string, preferGzip bool) ([]byte, string, bool, bool, bool) {
	return localThemeFileAssetWithContext(context.Background(), themeID, relativePath, preferGzip)
}

var evalSymlinksFn = filepath.EvalSymlinks

func isInternalThemeCachePath(cleanSlash string) bool {
	first, _, _ := strings.Cut(cleanSlash, "/")
	return strings.EqualFold(first, themePreviewCardDirName) ||
		strings.EqualFold(first, legacyThemePreviewCardDirName)
}

func resolveContainedRealPath(realBaseDir, candidatePath string) (absTarget, relSlash string, ok bool) {
	absBase, err := filepath.Abs(realBaseDir)
	if err != nil {
		return "", "", false
	}
	canonBase, err := evalSymlinksFn(absBase)
	if err != nil {
		return "", "", false
	}
	absCand, err := filepath.Abs(candidatePath)
	if err != nil {
		return "", "", false
	}
	canonTarget, err := evalSymlinksFn(absCand)
	if err != nil {
		return "", "", false
	}
	rel, err := filepath.Rel(canonBase, canonTarget)
	if err != nil {
		return "", "", false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", "", false
	}
	if !isSafePath(canonBase, rel) {
		return "", "", false
	}
	return canonTarget, filepath.ToSlash(rel), true
}

func resolveLocalThemeBaseDir(themeID string) (string, bool) {
	if !validThemeID(themeID) {
		return "", false
	}
	themesRoot := filepath.Join(DataDir, ThemesDir)
	if !isSafePath(themesRoot, themeID) {
		return "", false
	}
	themeBasePath := filepath.Join(themesRoot, themeID)
	realBaseDir, _, ok := resolveContainedRealPath(themesRoot, themeBasePath)
	if !ok {
		return "", false
	}
	info, err := os.Stat(realBaseDir)
	if err != nil || !info.IsDir() {
		return "", false
	}
	return realBaseDir, true
}

func resolveLocalThemeRegularFile(realBaseDir, candidatePath string) (string, os.FileInfo, bool) {
	realTarget, relSlash, ok := resolveContainedRealPath(realBaseDir, candidatePath)
	if !ok || isInternalThemeCachePath(relSlash) {
		return "", nil, false
	}
	info, err := os.Stat(realTarget)
	if err != nil || !info.Mode().IsRegular() {
		return "", nil, false
	}
	return realTarget, info, true
}

func resolveLocalThemeFilePath(themeID, relativePath string) (localPath, realBaseDir, cleanSlash, mimeType string, ok bool) {
	if !validThemeID(themeID) {
		return "", "", "", "", false
	}
	cleanSlash, ok = cleanAssetSubpath(relativePath)
	if !ok || isInternalThemeCachePath(cleanSlash) {
		return "", "", "", "", false
	}
	realBaseDir, ok = resolveLocalThemeBaseDir(themeID)
	if !ok {
		return "", "", "", "", false
	}
	cleanPath := filepath.FromSlash(cleanSlash)
	if !isSafePath(realBaseDir, cleanPath) {
		return "", "", "", "", false
	}
	localPath = filepath.Join(realBaseDir, cleanPath)
	return localPath, realBaseDir, cleanSlash, contentTypeForPath(localPath), true
}

func localThemeFileAssetWithContext(ctx context.Context, themeID, relativePath string, preferGzip bool) ([]byte, string, bool, bool, bool) {
	localPath, realBaseDir, cleanSlash, mimeType, ok := resolveLocalThemeFilePath(themeID, relativePath)
	if !ok {
		return nil, "", false, false, false
	}
	gzPath := localPath + ".gz"
	canGzip := !strings.HasSuffix(strings.ToLower(cleanSlash), ".gz")

	if preferGzip && canGzip {
		if realGzPath, info, gzOK := resolveLocalThemeRegularFile(realBaseDir, gzPath); gzOK && info.Size() <= maxDecompressedAssetBytes {
			if gz, err := os.ReadFile(realGzPath); err == nil {
				return gz, mimeType, true, true, true
			}
		}
	}
	if realLocalPath, info, localOK := resolveLocalThemeRegularFile(realBaseDir, localPath); localOK && info.Size() <= maxDecompressedAssetBytes {
		if raw, err := os.ReadFile(realLocalPath); err == nil {
			hasGz := false
			if canGzip {
				if _, gzInfo, gzOK := resolveLocalThemeRegularFile(realBaseDir, gzPath); gzOK && gzInfo.Size() <= maxDecompressedAssetBytes {
					hasGz = true
				}
			}
			return raw, mimeType, false, hasGz, true
		}
	}
	if canGzip {
		if realGzPath, info, gzOK := resolveLocalThemeRegularFile(realBaseDir, gzPath); gzOK && info.Size() <= maxDecompressedAssetBytes {
			cacheKey := fmt.Sprintf("local:%s:%d:%d", realGzPath, info.ModTime().UnixNano(), info.Size())
			raw, err := gunzipAssetFromReader(ctx, cacheKey, func() (io.ReadCloser, error) {
				return os.Open(realGzPath)
			})
			if err == nil {
				return raw, mimeType, false, true, true
			}
		}
	}
	return nil, "", false, false, false
}

func localThemePlainFilePath(themeID, relativePath string) (string, string, bool) {
	localPath, realBaseDir, _, mimeType, ok := resolveLocalThemeFilePath(themeID, relativePath)
	if !ok {
		return "", "", false
	}
	realLocalPath, _, ok := resolveLocalThemeRegularFile(realBaseDir, localPath)
	if !ok {
		return "", "", false
	}
	return realLocalPath, mimeType, true
}

func applyStaticAssetSecurityHeaders(c *gin.Context, mimeType string) {
	c.Header("X-Content-Type-Options", "nosniff")
	lower := strings.ToLower(strings.TrimSpace(mimeType))
	if idx := strings.Index(lower, ";"); idx >= 0 {
		lower = strings.TrimSpace(lower[:idx])
	}
	if strings.HasSuffix(lower, "+xml") ||
		lower == "application/xml" ||
		lower == "text/xml" ||
		lower == "text/xsl" ||
		lower == "text/mathml" ||
		lower == "multipart/related" ||
		lower == "message/rfc822" {
		c.Header("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	}
}

func applyThemePreviewSecurityHeaders(c *gin.Context, mimeType string) {
	applyStaticAssetSecurityHeaders(c, mimeType)
	lower := strings.ToLower(strings.TrimSpace(mimeType))
	if idx := strings.Index(lower, ";"); idx >= 0 {
		lower = strings.TrimSpace(lower[:idx])
	}
	if lower == "text/html" {
		c.Header("Content-Security-Policy", "default-src 'none'; sandbox")
		return
	}
	if c.Writer.Header().Get("Content-Security-Policy") == "" {
		c.Header("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	}
}

func writeStaticAssetResponse(c *gin.Context, mimeType string, content []byte, isGzip, varyEncoding bool) {
	applyStaticAssetSecurityHeaders(c, mimeType)
	if isGzip {
		c.Header("Content-Encoding", "gzip")
	}
	if isGzip || varyEncoding {
		appendVaryHeader(c, "Accept-Encoding")
	}
	c.Data(http.StatusOK, mimeType, content)
}

func appendVaryHeader(c *gin.Context, value string) {
	existing := c.Writer.Header().Get("Vary")
	if existing == "" {
		c.Header("Vary", value)
		return
	}
	for _, part := range strings.Split(existing, ",") {
		if strings.EqualFold(strings.TrimSpace(part), value) {
			return
		}
	}
	c.Header("Vary", existing+", "+value)
}
