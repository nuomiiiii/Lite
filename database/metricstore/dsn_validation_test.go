package metricstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/nuomiiiii/lite/cmd/flags"
	"github.com/nuomiiiii/lite/pkg/metric"
)

func TestValidateMetricDBDSN(t *testing.T) {
	t.Chdir(t.TempDir())

	validCases := []struct {
		driver string
		dsn    string
	}{
		{"", ""},
		{"sqlite", "./data/metrics.db"},
		{"sqlite", "file:./data/sub/metrics.db?cache=shared"},
		{"sqlite", "file:./data/sub/metrics.db?mode=rwc"},
		{"sqlite", "file:./data/sub/metrics.db?mode=rw&immutable=0"},
		{"sqlite", "file:./data/sub/metrics.db?_query_only=0"},
		{"sqlite", "file:./data/sub/metrics.db?query_only=false"},
		{"sqlite", "file:./data/sub/metrics.db?_query_only=OFF&query_only=no"},
		{"mysql", "user:pass@tcp(127.0.0.1:3306)/metrics"},
		{"mysql", "user:pass@tcp(10.0.0.5:3306)/metrics"},
		{"postgresql", "postgres://user:pass@127.0.0.1:5432/metrics"},
		{"postgresql", "host=192.168.1.10 port=5432 user=lite dbname=metrics sslmode=disable"},
	}
	for _, tc := range validCases {
		if err := ValidateMetricDBDSN(tc.driver, tc.dsn); err != nil {
			t.Fatalf("ValidateMetricDBDSN(%q, %q) unexpectedly failed: %v", tc.driver, tc.dsn, err)
		}
	}

	invalidCases := []struct {
		driver string
		dsn    string
	}{
		{"sqlite", "file:./data/x.db#/../../../outside_dir/leaf"},
		{"sqlite", "file:./data/x.db#fragment"},
		{"sqlite", "FILE:./data/x.db"},
		{"sqlite", "File:./data/x.db"},
		{"sqlite", "file:./data/%2e%2e/outside.db"},
		{"sqlite", "file://localhost/etc/passwd"},
		{"sqlite", `\\attacker.example\share\metrics.db`},
		{"sqlite", "//attacker.example/share/metrics.db"},
		{"sqlite", `/\attacker.example\share\metrics.db`},
		{"sqlite", `\/attacker.example/share/metrics.db`},
		{"sqlite", `file:\\attacker.example\share\metrics.db`},
		{"sqlite", `\\?\C:\metrics.db`},
		{"sqlite", ":memory:"},
		{"sqlite", "file:./data/x.db?mode=memory"},
		{"sqlite", "file:./data/x.db?mode=rwc&mode=memory"},
		{"sqlite", "file:./data/x.db?mode=ro"},
		{"sqlite", "file:./data/x.db?MODE=RO"},
		{"sqlite", "file:./data/x.db?mode=rwc&mode=ro"},
		{"sqlite", "file:./data/x.db?immutable=1"},
		{"sqlite", "file:./data/x.db?IMMUTABLE=true"},
		{"sqlite", "file:./data/x.db?immutable=yes"},
		{"sqlite", "file:./data/x.db?_query_only=1"},
		{"sqlite", "file:./data/x.db?_query_only=true"},
		{"sqlite", "file:./data/x.db?_QUERY_ONLY=on"},
		{"sqlite", "file:./data/x.db?query_only=1"},
		{"sqlite", "file:./data/x.db?query_only=yes"},
		{"sqlite", "file:./data/x.db?_query_only="},
		{"sqlite", "./data/../outside.db"},
		{"sqlite", "./outside.db"},
		{"sqlite", "/data/escape.db"},
		{"sqlite", `\data\escape.db`},
		{"sqlite", "file:/data/escape.db"},
		{"sqlite", `file:\data\escape.db`},
		{"sqlite", "./data/lite.db"},
		{"sqlite", "./data/lite.db-wal"},
		{"sqlite", "./data/lite-instance.key"},
		{"mysql", "user:pass@tcp(127.0.0.1:3306)/db?allowAllFiles=true"},
		{"mysql", "user:pass@tcp(127.0.0.1:3306)/db?allow%2541llFiles=true"},
		{"mysql", "user:pass@unix(/var/run/mysqld/mysqld.sock)/db"},
		{"mysql", "user:pass@tcp(169.254.169.254:3306)/db"},
		{"mysql", "user:pass@tcp([fe80::1]:3306)/db"},
		{"mysql", "user:pass@tcp(metadata.google.internal:3306)/db"},
		{"postgresql", "postgres://user:pass@127.0.0.1:5432/db?passfile=/etc/passwd"},
		{"postgresql", "postgres://user:pass@127.0.0.1:5432/db?sslrootcert=/etc/passwd"},
		{"postgresql", "host=/var/run/postgresql dbname=db"},
		{"postgresql", "postgres://user:pass@169.254.169.254:5432/db"},
		{"postgresql", "postgres://user:pass@[fe80::1]:5432/db"},
		{"postgresql", "postgres://user:pass@metadata.google.internal:5432/db"},
	}
	for _, tc := range invalidCases {
		if err := ValidateMetricDBDSN(tc.driver, tc.dsn); err == nil {
			t.Fatalf("ValidateMetricDBDSN(%q, %q) expected error, got nil", tc.driver, tc.dsn)
		}
	}

	prevDBFile := flags.DatabaseFile
	flags.DatabaseFile = "./data/main-custom.db"
	t.Cleanup(func() { flags.DatabaseFile = prevDBFile })
	if err := ValidateMetricDBDSN("sqlite", "./data/main-custom.db"); err == nil {
		t.Fatal("expected active flags.DatabaseFile to be rejected")
	}

	if runtime.GOOS == "windows" {
		if err := ValidateMetricDBDSN("sqlite", `Z:\data\metrics.db`); err == nil {
			t.Fatal("expected cross-volume Windows path to be rejected")
		}
		if err := ValidateMetricDBDSN("sqlite", `C:data\metrics.db`); err == nil {
			t.Fatal("expected Windows drive-relative path to be rejected")
		}
	}

	// Source validation allows read-only and immutable SQLite modes for migration,
	// while still rejecting UNC shares, traversal, and memory DSNs.
	for _, srcDSN := range []string{
		"file:./data/metrics.db?mode=ro",
		"file:./data/metrics.db?mode=ro&immutable=1",
		"file:./data/metrics.db?_query_only=1",
		"file:./data/metrics.db?query_only=true",
		"./data/metrics.db",
	} {
		if err := ValidateSourceMetricDBDSN("sqlite", srcDSN); err != nil {
			t.Fatalf("ValidateSourceMetricDBDSN(%q) unexpectedly failed: %v", srcDSN, err)
		}
	}
	for _, badSrcDSN := range []string{
		`\\attacker.example\share\metrics.db`,
		"file:./data/x.db?mode=memory",
		"file:./data/x.db?mode=rwc&mode=memory",
		"./data/../outside.db",
		"/data/escape.db",
		`\data\escape.db`,
		"file:/data/escape.db",
		`file:\data\escape.db`,
		"./data/lite.db",
	} {
		if err := ValidateSourceMetricDBDSN("sqlite", badSrcDSN); err == nil {
			t.Fatalf("ValidateSourceMetricDBDSN(%q) expected error, got nil", badSrcDSN)
		}
	}
}

func TestOpenSourceStoreRejectsModeMemorySubstringAndOpensReadOnly(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	missingPath := filepath.Join(tmpDir, "must-not-create.db")
	_, err := openSourceStore(ctx, &MetricStoreConfig{
		Driver: "sqlite",
		DSN:    "file:" + filepath.ToSlash(missingPath) + "?x=mode=memory",
	})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("openSourceStore with fake mode=memory substring err = %v, want os.ErrNotExist", err)
	}
	if _, statErr := os.Stat(missingPath); !os.IsNotExist(statErr) {
		t.Fatalf("openSourceStore created file %s despite non-existent source", missingPath)
	}

	existingPath := filepath.Join(tmpDir, "source.db")
	seed, err := metric.Open(ctx, metric.SQLite("file:"+filepath.ToSlash(existingPath)+"?mode=rwc"))
	if err != nil {
		t.Fatalf("seed source sqlite store: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := seed.UpsertMetric(ctx, metric.Definition{Name: MetricCPU, Type: metric.TypeGauge, RetentionDays: 7}); err != nil {
		_ = seed.Close()
		t.Fatalf("seed metric def: %v", err)
	}
	if err := seed.WriteBatch(ctx, []metric.Point{{MetricName: MetricCPU, EntityID: "node-1", Timestamp: now, Value: 42}}); err != nil {
		_ = seed.Close()
		t.Fatalf("seed metric point: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("close seeded source: %v", err)
	}

	src, err := openSourceStore(ctx, &MetricStoreConfig{
		Driver: "sqlite",
		DSN:    existingPath,
	})
	if err != nil {
		t.Fatalf("openSourceStore read-only: %v", err)
	}
	defer src.Close()

	pts, err := src.Query(ctx, metric.Query{
		MetricName: MetricCPU,
		EntityID:   "node-1",
		Start:      now.Add(-time.Minute),
		End:        now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("query read-only source store: %v", err)
	}
	if len(pts) != 1 || pts[0].Value != 42 {
		t.Fatalf("unexpected points from read-only source store: %#v", pts)
	}
	if err := src.WriteBatch(ctx, []metric.Point{{MetricName: MetricCPU, EntityID: "node-1", Timestamp: now.Add(time.Second), Value: 99}}); err == nil {
		t.Fatal("expected write to read-only source store to fail")
	}
}
