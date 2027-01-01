package dbcore

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestZipDirectoryExcludesTransientTransferDirs(t *testing.T) {
	dataDir := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dataDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("theme/custom/index.html", "<h1>ok</h1>")
	mustWrite(".mcp_transfers/tr_1234567890ab.part", "large transient transfer")
	mustWrite(".uploading/session-1/chunk-0", "transient upload chunk")

	archivePath := filepath.Join(t.TempDir(), "backup.zip")
	if err := zipDirectoryExcluding(dataDir, archivePath, nil); err != nil {
		t.Fatalf("zipDirectoryExcluding: %v", err)
	}

	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	defer reader.Close()

	seenTheme := false
	for _, entry := range reader.File {
		if strings.HasPrefix(entry.Name, ".mcp_transfers") || strings.HasPrefix(entry.Name, ".uploading") {
			t.Fatalf("transient directory leaked into backup archive: %s", entry.Name)
		}
		if entry.Name == "theme/custom/index.html" {
			seenTheme = true
		}
	}
	if !seenTheme {
		t.Fatal("expected normal data file theme/custom/index.html in backup archive")
	}
}
