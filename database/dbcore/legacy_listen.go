package dbcore

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/nuomiiiii/lite/cmd/flags"
	"github.com/nuomiiiii/lite/pkg/config"
)

const (
	legacyHTTPListenMarker  = ".legacy-http-listen"
	defaultLegacyHTTPListen = "0.0.0.0:25774"
	defaultLiteHTTPListen   = "0.0.0.0:27777"
	defaultLegacyHTTPSPort  = ":35938"
)

func normalizeDataDir(dataDir string) string {
	if strings.TrimSpace(dataDir) != "" {
		return dataDir
	}
	if strings.TrimSpace(flags.DatabaseFile) != "" {
		dir := filepath.Dir(flags.DatabaseFile)
		if dir != "" && dir != "." {
			return dir
		}
	}
	return filepath.Join(".", "data")
}

// KeepLegacyHTTPListen reports whether this data directory carries a legacy
// HTTP listen marker from an earlier Komari / Komari Lite upgrade so in-place
// Lite upgrades stay on the existing listen port instead of jumping to 27777.
func KeepLegacyHTTPListen(dataDir string) bool {
	dataDir = normalizeDataDir(dataDir)
	_, err := os.Stat(filepath.Join(dataDir, legacyHTTPListenMarker))
	return err == nil
}

// ResolveDefaultHTTPListen returns the HTTP listen address when neither -l nor
// LITE_LISTEN / KOMARI_LISTEN is set. Directories with .legacy-http-listen keep
// their recorded address (or 0.0.0.0:25774); new installs use 0.0.0.0:27777.
func ResolveDefaultHTTPListen(dataDir string) string {
	dataDir = normalizeDataDir(dataDir)
	content, err := os.ReadFile(filepath.Join(dataDir, legacyHTTPListenMarker))
	if err != nil {
		return defaultLiteHTTPListen
	}
	addr, err := normalizeHTTPListenAddr(string(content))
	if err != nil {
		return defaultLegacyHTTPListen
	}
	return addr
}

func normalizeHTTPListenAddr(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("empty listen address")
	}
	if !strings.Contains(s, ":") {
		s = "0.0.0.0:" + s
	} else if strings.HasPrefix(s, ":") {
		s = "0.0.0.0" + s
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return "", err
	}
	if _, err := net.LookupPort("tcp", port); err != nil {
		return "", err
	}
	if host == "" {
		host = "0.0.0.0"
	}
	return net.JoinHostPort(host, port), nil
}

// preserveLegacyHTTPSListen keeps the previous HTTPS listen port (:35938) for
// data directories carrying .legacy-http-listen when https_listen is unset.
func preserveLegacyHTTPSListen() error {
	if instance == nil {
		return nil
	}
	if !KeepLegacyHTTPListen(filepath.Dir(resolveDatabaseFile())) {
		return nil
	}
	var count int64
	if err := instance.Model(&config.ConfigItem{}).Where("key = ?", config.HTTPSListenKey).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	return config.Set(config.HTTPSListenKey, defaultLegacyHTTPSPort)
}
