package dbcore

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nuomiiiii/lite/cmd/flags"
	"github.com/nuomiiiii/lite/pkg/config"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestResolveDefaultHTTPListenPreservesLegacyMarker(t *testing.T) {
	newDir := t.TempDir()
	if got := ResolveDefaultHTTPListen(newDir); got != defaultLiteHTTPListen {
		t.Fatalf("new install listen = %q, want %q", got, defaultLiteHTTPListen)
	}

	markerDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(markerDir, legacyHTTPListenMarker), []byte("0.0.0.0:18080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ResolveDefaultHTTPListen(markerDir); got != "0.0.0.0:18080" {
		t.Fatalf("marker listen = %q, want 0.0.0.0:18080", got)
	}

	if err := os.WriteFile(filepath.Join(markerDir, legacyHTTPListenMarker), []byte(":25774\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ResolveDefaultHTTPListen(markerDir); got != defaultLegacyHTTPListen {
		t.Fatalf("short marker listen = %q, want %q", got, defaultLegacyHTTPListen)
	}

	if err := os.WriteFile(filepath.Join(markerDir, legacyHTTPListenMarker), []byte("not-a-valid-addr\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ResolveDefaultHTTPListen(markerDir); got != defaultLegacyHTTPListen {
		t.Fatalf("corrupt marker fallback = %q, want %q", got, defaultLegacyHTTPListen)
	}
}

func TestPreserveLegacyHTTPSListenFillsMissingKeyOnlyForLegacyDir(t *testing.T) {
	dir := t.TempDir()
	previousDB := flags.DatabaseFile
	previousInstance := instance
	t.Cleanup(func() {
		flags.DatabaseFile = previousDB
		instance = previousInstance
	})
	flags.DatabaseFile = filepath.Join(dir, "lite.db")

	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&config.ConfigItem{}); err != nil {
		t.Fatal(err)
	}
	instance = db
	config.SetDb(db)

	// New install without marker must not pre-fill https_listen.
	if err := preserveLegacyHTTPSListen(); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := db.Model(&config.ConfigItem{}).Where("key = ?", config.HTTPSListenKey).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("new install must not pre-fill HTTPS listen")
	}

	// Legacy directory with marker fills missing https_listen with :35938.
	if err := os.WriteFile(filepath.Join(dir, legacyHTTPListenMarker), []byte("0.0.0.0:25774\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := preserveLegacyHTTPSListen(); err != nil {
		t.Fatal(err)
	}
	got, err := config.GetAs[string](config.HTTPSListenKey)
	if err != nil {
		t.Fatal(err)
	}
	if got != defaultLegacyHTTPSPort {
		t.Fatalf("missing HTTPS listen filled with %q, want %q", got, defaultLegacyHTTPSPort)
	}

	// Existing explicit https_listen must not be overwritten.
	if err := config.Set(config.HTTPSListenKey, ":36888"); err != nil {
		t.Fatal(err)
	}
	if err := preserveLegacyHTTPSListen(); err != nil {
		t.Fatal(err)
	}
	got, err = config.GetAs[string](config.HTTPSListenKey)
	if err != nil {
		t.Fatal(err)
	}
	if got != ":36888" {
		t.Fatalf("existing HTTPS listen overwritten: %q", got)
	}
}
