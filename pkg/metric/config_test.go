package metric

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// TestBackendBuildersApplyOptions verifies backend builders apply options.
//
// TestBackendBuildersApplyOptions 验证各后端构造器会正确应用选项。
func TestBackendBuildersApplyOptions(t *testing.T) {
	cfg := SQLite(
		"file:metrics.db?cache=shared",
		WithTablePrefix("x_metric_"),
		WithAutoMigrate(false),
		WithMaxOpenConns(10),
		WithMaxIdleConns(2),
		WithConnMaxLifetime(30*time.Minute),
		WithConnectTimeout(2*time.Second),
	)

	if cfg.Driver != DriverSQLite {
		t.Fatalf("expected sqlite driver, got %q", cfg.Driver)
	}
	if cfg.TablePrefix != "x_metric_" {
		t.Fatalf("table prefix option was not applied: %q", cfg.TablePrefix)
	}
	if cfg.AutoMigrate {
		t.Fatalf("auto migrate option was not applied")
	}
	if cfg.MaxOpenConns != 10 || cfg.MaxIdleConns != 2 {
		t.Fatalf("pool options were not applied: %#v", cfg)
	}
	if cfg.ConnMaxLifetime != 30*time.Minute || cfg.ConnectTimeout != 2*time.Second {
		t.Fatalf("timeout options were not applied: %#v", cfg)
	}
}

// TestSQLiteInDirBuildsFileConfig verifies SQLiteInDir file configuration.
//
// TestSQLiteInDirBuildsFileConfig 验证 SQLiteInDir 会生成预期的文件数据库配置。
func TestSQLiteInDirBuildsFileConfig(t *testing.T) {
	cfg := SQLiteInDir(
		"data/metrics",
		WithSQLiteProfile(SQLiteProfilePerformance),
		WithSQLiteCacheSizeKB(128*1024),
	)

	if cfg.Driver != DriverSQLite {
		t.Fatalf("expected sqlite driver, got %q", cfg.Driver)
	}
	if cfg.MaxOpenConns != 1 || cfg.MaxIdleConns != 1 {
		t.Fatalf("sqlite directory config should default to a single connection: %#v", cfg)
	}
	if cfg.SQLite.PerformanceProfile != SQLiteProfilePerformance {
		t.Fatalf("sqlite profile option was not applied: %q", cfg.SQLite.PerformanceProfile)
	}
	if cfg.SQLite.CacheSizeKB != 128*1024 {
		t.Fatalf("sqlite cache option was not applied: %d", cfg.SQLite.CacheSizeKB)
	}
	if cfg.DSN != "file:data/metrics/metrics.db?mode=rwc&_txlock=immediate" {
		t.Fatalf("unexpected sqlite dir dsn: %q", cfg.DSN)
	}
}

func TestSQLiteDefaultsKeepCacheSmallAndDisableMmap(t *testing.T) {
	cfg := DefaultConfig(DriverSQLite, "file:metrics.db")
	if cfg.SQLite.CacheSizeKB != 4*1024 {
		t.Fatalf("default sqlite cache = %d KiB, want 4 MiB", cfg.SQLite.CacheSizeKB)
	}
	if cfg.SQLite.MMapSizeBytes != 0 {
		t.Fatalf("default sqlite mmap = %d, want 0", cfg.SQLite.MMapSizeBytes)
	}
	prepared, err := prepareSQLiteConfig(cfg)
	if err != nil {
		t.Fatalf("prepare sqlite config: %v", err)
	}
	if prepared.SQLite.CacheSizeKB != 4*1024 || prepared.SQLite.MMapSizeBytes != 0 {
		t.Fatalf("prepared sqlite config inflated memory: cache=%d mmap=%d", prepared.SQLite.CacheSizeKB, prepared.SQLite.MMapSizeBytes)
	}
}

func TestMySQLDSNHardeningRejectsAllowAllFilesAndForcesSafeFlags(t *testing.T) {
	rejected := []string{
		"user:pass@tcp(127.0.0.1:3306)/metrics?allowAllFiles=true",
		"user:pass@tcp(127.0.0.1:3306)/metrics?allowAllFiles=1",
		"user:pass@tcp(127.0.0.1:3306)/metrics?allowAllFiles=false",
		"user:pass@tcp(127.0.0.1:3306)/metrics?ALLOWALLFILES=true",
		"user:pass@tcp(127.0.0.1:3306)/metrics?charset=utf8mb4&allowAllFiles=true",
	}
	for _, rawDSN := range rejected {
		cfg := MySQL(rawDSN)
		if err := cfg.Validate(); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("Validate(%q) error = %v, want ErrInvalidArgument", rawDSN, err)
		}
		if _, err := Open(context.Background(), cfg); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("Open(%q) error = %v, want ErrInvalidArgument", rawDSN, err)
		}
	}

	sanitized, err := SanitizeMySQLDSN("user:pass@tcp(127.0.0.1:3306)/metrics?allowOldPasswords=true&parseTime=true")
	if err != nil {
		t.Fatalf("SanitizeMySQLDSN returned unexpected error: %v", err)
	}
	parsed, err := mysql.ParseDSN(sanitized)
	if err != nil {
		t.Fatalf("ParseDSN(sanitized) failed: %v", err)
	}
	if parsed.AllowAllFiles {
		t.Fatalf("expected AllowAllFiles=false after sanitization")
	}
	if parsed.AllowOldPasswords {
		t.Fatalf("expected AllowOldPasswords=false after sanitization")
	}
}

func TestDefinitionsCacheRejectsStaleReloadAfterInvalidation(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, SQLite("file:defs_cache_gen_test?mode=memory&cache=shared"))
	if err != nil {
		t.Fatalf("open sqlite metric store: %v", err)
	}
	defer store.Close()

	if err := store.UpsertMetric(ctx, Definition{
		Name:          "cpu.usage",
		Type:          TypeGauge,
		Unit:          "percent",
		RetentionDays: 30,
	}); err != nil {
		t.Fatalf("UpsertMetric: %v", err)
	}
	store.invalidateDefinitionsCache()

	// Simulate the exact TOCTOU window: Reader queries SQLite (sees RetentionDays=30),
	// then BEFORE Reader takes defsMu.Lock(), a concurrent retention update commits 7
	// and calls invalidateDefinitionsCache(). Reader MUST NOT poison defsCache with 30!
	hookFired := false
	store.testAfterDefinitionsQuery = func() {
		if hookFired {
			return
		}
		hookFired = true
		store.testAfterDefinitionsQuery = nil
		if _, err := store.db.ExecContext(ctx,
			`UPDATE metric_definitions SET retention_days = 7 WHERE name = 'cpu.usage'`,
		); err != nil {
			t.Errorf("concurrent retention update failed: %v", err)
		}
		store.invalidateDefinitionsCache()
	}

	got, err := store.GetMetric(ctx, "cpu.usage")
	if err != nil {
		t.Fatalf("GetMetric during concurrent invalidation: %v", err)
	}
	if !hookFired {
		t.Fatal("expected testAfterDefinitionsQuery hook to fire")
	}
	if got.RetentionDays != 7 {
		t.Fatalf("in-flight GetMetric returned stale retention_days=%d, want 7", got.RetentionDays)
	}

	cached, err := store.GetMetric(ctx, "cpu.usage")
	if err != nil {
		t.Fatalf("subsequent GetMetric: %v", err)
	}
	if cached.RetentionDays != 7 {
		t.Fatalf("stale reload poisoned defsCache: retention_days=%d, want 7", cached.RetentionDays)
	}
}

func TestSQLiteFilePathAndIsMemoryDSN(t *testing.T) {
	pathCases := []struct {
		dsn  string
		want string
	}{
		{"./data/metrics.db", "./data/metrics.db"},
		{"file:./data/metrics.db?mode=rwc", "./data/metrics.db"},
		{"file:./data/x.db#/../../../outside_dir/leaf", "./data/x.db"},
		{"file:./data/x.db?mode=rwc#frag", "./data/x.db"},
		{"FILE:./data/x.db", "FILE:./data/x.db"},
		{":memory:", ":memory:"},
	}
	for _, tc := range pathCases {
		if got := SQLiteFilePath(tc.dsn); got != tc.want {
			t.Fatalf("SQLiteFilePath(%q) = %q, want %q", tc.dsn, got, tc.want)
		}
	}

	memCases := []struct {
		dsn  string
		want bool
	}{
		{":memory:", true},
		{"file::memory:?cache=shared", true},
		{"file:memdb?mode=memory&cache=shared", true},
		{"file:memdb?cache=shared&mode=MEMORY", true},
		{"file:./data/new.db?x=mode=memory", false},
		{"file:./data/new.db?mode=rwc&mode=memory", false},
		{"./data/metrics.db", false},
	}
	for _, tc := range memCases {
		if got := IsMemoryDSN(tc.dsn); got != tc.want {
			t.Fatalf("IsMemoryDSN(%q) = %v, want %v", tc.dsn, got, tc.want)
		}
	}
}

func TestMySQLDSNHardeningRejectsUnixAndLinkLocalMetadata(t *testing.T) {
	rejected := []string{
		"user:pass@unix(/var/run/mysqld/mysqld.sock)/metrics",
		"user:pass@tcp(169.254.169.254:3306)/metrics",
		"user:pass@tcp(169.254.0.1:3306)/metrics",
		"user:pass@tcp([::ffff:169.254.169.254]:3306)/metrics",
		"user:pass@tcp([fe80::1]:3306)/metrics",
		"user:pass@tcp([fe80::1%25eth0]:3306)/metrics",
		"user:pass@tcp([fd00:ec2::254]:3306)/metrics",
		"user:pass@tcp([fd00:ec2::254%eth0]:3306)/metrics",
		"user:pass@tcp([fd00:ec2::254%25eth0]:3306)/metrics",
		"user:pass@tcp(100.100.100.200:3306)/metrics",
		"user:pass@tcp([::ffff:100.100.100.200]:3306)/metrics",
		"user:pass@tcp(2852039166:3306)/metrics",
		"user:pass@tcp(0xa9fea9fe:3306)/metrics",
		"user:pass@tcp(0251.0376.0251.0376:3306)/metrics",
		"user:pass@tcp(169.254.43518:3306)/metrics",
		"user:pass@tcp(metadata.google.internal:3306)/metrics",
		"user:pass@tcp(metadata.google.internal.:3306)/metrics",
		"user:pass@tcp([64:ff9b::169.254.169.254]:3306)/metrics",
		"user:pass@tcp([64:ff9b::100.100.100.200]:3306)/metrics",
		"user:pass@tcp([64:ff9b:1::1]:3306)/metrics",
		"user:pass@tcp([::ffff:0:169.254.169.254]:3306)/metrics",
		"user:pass@tcp(0.0.0.0:3306)/metrics",
		"user:pass@tcp([::]:3306)/metrics",
		"user:pass@tcp(0.1.2.3:3306)/metrics",
		"user:pass@tcp(224.0.0.1:3306)/metrics",
		"user:pass@tcp([ff02::1]:3306)/metrics",
	}
	for _, rawDSN := range rejected {
		if _, err := SanitizeMySQLDSN(rawDSN); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("SanitizeMySQLDSN(%q) err = %v, want ErrInvalidArgument", rawDSN, err)
		}
	}

	allowed := []string{
		"user:pass@tcp(127.0.0.1:3306)/metrics",
		"user:pass@tcp([::1]:3306)/metrics",
		"user:pass@tcp(localhost:3306)/metrics",
		"user:pass@tcp(10.0.0.5:3306)/metrics",
		"user:pass@tcp(172.16.0.10:3306)/metrics",
		"user:pass@tcp(192.168.1.50:3306)/metrics",
		"user:pass@tcp([64:ff9b::8.8.8.8]:3306)/metrics",
		"user:pass@tcp(db.example.com:3306)/metrics",
	}
	for _, rawDSN := range allowed {
		if _, err := SanitizeMySQLDSN(rawDSN); err != nil {
			t.Fatalf("SanitizeMySQLDSN(%q) unexpectedly failed: %v", rawDSN, err)
		}
	}
}

func TestPostgreSQLDSNHardening(t *testing.T) {
	rejected := []string{
		"postgres://user:pass@127.0.0.1:5432/metrics?passfile=/etc/passwd",
		"postgres://user:pass@127.0.0.1:5432/metrics?PASSFILE=/etc/passwd",
		"postgres://user:pass@127.0.0.1:5432/metrics?servicefile=/etc/passwd",
		"postgres://user:pass@127.0.0.1:5432/metrics?service=evil",
		"postgres://user:pass@127.0.0.1:5432/metrics?sslcert=/etc/passwd",
		"postgres://user:pass@127.0.0.1:5432/metrics?sslkey=/etc/passwd",
		"postgres://user:pass@127.0.0.1:5432/metrics?sslrootcert=/etc/passwd",
		"postgres://user:pass@127.0.0.1:5432/metrics?sslrootcert=/etc/passwd&sslrootcert=system",
		"postgres://user:pass@127.0.0.1:5432/metrics?sslrootcert=system&sslrootcert=/etc/passwd",
		"postgres://user:pass@127.0.0.1:5432/metrics?sslrootcert=system&passfile=/etc/passwd",
		"postgres://user:pass@127.0.0.1:5432/metrics?sslpassword=secret",
		"postgres://user:pass@127.0.0.1:5432/metrics?sslcrl=/etc/passwd",
		"postgres://user:pass@127.0.0.1:5432/metrics?sslcrldir=/etc",
		"postgres://user:pass@127.0.0.1:5432/metrics?krbsrvname=evil",
		"postgres://user:pass@127.0.0.1:5432/metrics?gssencmode=require",
		"postgres://user:pass@127.0.0.1:5432/metrics#frag",
		"POSTGRES://127.0.0.1:5432/x=1 host=127.0.0.1 sslrootcert=/etc/passwd sslmode=verify-ca",
		"POSTGRESQL://user:pass@127.0.0.1:5432/metrics",
		"Postgres://user:pass@127.0.0.1:5432/metrics",
		"postgres://user:pass@127.0.0.1:5432/metrics?host=/var/run/postgresql",
		"postgres://user:pass@127.0.0.1:5432/metrics?host=@abstract",
		"postgres:///metrics",
		"postgres://%2Fvar%2Frun%2Fpostgresql/metrics",
		"postgres://user:pass@169.254.169.254:5432/metrics",
		"postgres://user:pass@100.100.100.200:5432/metrics",
		"postgres://user:pass@[::ffff:100.100.100.200]:5432/metrics",
		"postgres://user:pass@[fe80::1]:5432/metrics",
		"postgres://user:pass@[::ffff:169.254.169.254]:5432/metrics",
		"postgres://user:pass@[fd00:ec2::254]:5432/metrics",
		"postgres://user:pass@[fd00:ec2::254%25eth0]:5432/metrics",
		"postgres://user:pass@2852039166:5432/metrics",
		"postgres://user:pass@0xa9fea9fe:5432/metrics",
		"postgres://user:pass@0251.0376.0251.0376:5432/metrics",
		"postgres://user:pass@169.254.43518:5432/metrics",
		"postgres://user:pass@metadata.google.internal:5432/metrics",
		"postgres://user:pass@127.0.0.1:5432,169.254.169.254:5432/metrics",
		"host=127.0.0.1 dbname=metrics passfile='/etc/passwd'",
		"host=127.0.0.1 dbname=metrics a=1\u00a0=' passfile=/etc/passwd b=1'",
		"host=127.0.0.1 dbname=metrics password=1\u00a0=' passfile=/etc/passwd b=1'",
		"host=127.0.0.1 dbname=metrics servicefile=/tmp/svc",
		"host=127.0.0.1 dbname=metrics service=prod",
		"host=127.0.0.1 dbname=metrics sslrootcert=/etc/ssl/ca.pem",
		"host=127.0.0.1 dbname=metrics sslrootcert=/etc/passwd sslrootcert=system",
		"host=127.0.0.1 dbname=metrics sslrootcert=system passfile=/etc/passwd",
		"host=/var/run/postgresql dbname=metrics",
		"host=@pgsock dbname=metrics",
		"dbname=metrics user=postgres",
		"host=169.254.169.254 dbname=metrics",
		"host=100.100.100.200 dbname=metrics",
		"host=fd00:ec2::254%eth0 dbname=metrics",
		"host=2852039166 dbname=metrics",
		"host=0xa9fea9fe dbname=metrics",
		"host=0251.0376.0251.0376 dbname=metrics",
		"host=169.254.43518 dbname=metrics",
		"host=127.0.0.1 hostaddr=169.254.169.254 dbname=metrics",
		"host=127.0.0.1,fe80::1 dbname=metrics",
		"host=metadata.google.internal dbname=metrics",
		"host=ep.neon.tech dbname=neondb sslmode=require sslrootcert=system password=foo\\",
		"host=ep.neon.tech dbname=neondb sslmode=require sslrootcert=system password=foo\\\\\\",
		"postgres://user:pass@[64:ff9b::169.254.169.254]:5432/metrics",
		"postgres://user:pass@[64:ff9b::100.100.100.200]:5432/metrics",
		"postgres://user:pass@[64:ff9b:1::1]:5432/metrics",
		"postgres://user:pass@[::ffff:0:169.254.169.254]:5432/metrics",
		"postgres://user:pass@0.0.0.0:5432/metrics",
		"postgres://user:pass@[::]:5432/metrics",
		"postgres://user:pass@0.1.2.3:5432/metrics",
		"postgres://user:pass@224.0.0.1:5432/metrics",
		"host=64:ff9b::169.254.169.254 dbname=metrics",
		"host=64:ff9b::100.100.100.200 dbname=metrics",
		"host=64:ff9b:1::1 dbname=metrics",
		"host=::ffff:0:169.254.169.254 dbname=metrics",
		"host=0.0.0.0 dbname=metrics",
		"host=:: dbname=metrics",
		"host=0.1.2.3 dbname=metrics",
		"host=224.0.0.1 dbname=metrics",
	}
	for _, rawDSN := range rejected {
		cfg := PostgreSQL(rawDSN)
		if err := cfg.Validate(); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("PostgreSQL Validate(%q) error = %v, want ErrInvalidArgument", rawDSN, err)
		}
		if _, err := Open(context.Background(), cfg); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("PostgreSQL Open(%q) error = %v, want ErrInvalidArgument", rawDSN, err)
		}
	}

	allowed := []string{
		"postgres://user:pass@127.0.0.1:5432/metrics?sslmode=disable",
		"postgres://user:pass@ep.neon.tech:5432/neondb?sslmode=require&sslrootcert=system",
		"postgresql://user:pass@[::1]:5432/metrics",
		"postgres://user:pass@localhost:5432/metrics",
		"postgres://user:pass@10.0.0.8:5432/metrics",
		"postgres://user:pass@192.168.1.25:5432/metrics",
		"host=127.0.0.1 port=5432 user=postgres password='secret' dbname=metrics sslmode=disable",
		"host=127.0.0.1 port=5432 user=lite password=仅传 dbname=metrics sslmode=disable",
		"host=ep.neon.tech port=5432 user=lite password=secret dbname=neondb sslmode=verify-full sslrootcert=system",
		"host=ep.neon.tech port=5432 user=lite dbname=neondb sslrootcert='system'",
		"host=172.16.0.9 port=5432 user=lite dbname=metrics",
	}
	for _, rawDSN := range allowed {
		if _, err := SanitizePostgreSQLDSN(rawDSN); err != nil {
			t.Fatalf("SanitizePostgreSQLDSN(%q) unexpectedly failed: %v", rawDSN, err)
		}
	}

	// Verify unquoted CJK password containing 0x85/0xA0 UTF-8 bytes parses intact.
	cjkCfg, err := parsePostgreSQLConfig("host=127.0.0.1 port=5432 user=lite password=仅传 dbname=metrics sslmode=disable")
	if err != nil {
		t.Fatalf("parsePostgreSQLConfig CJK password failed: %v", err)
	}
	if cjkCfg.Password != "仅传" {
		t.Fatalf("parsed CJK password = %q, want %q", cjkCfg.Password, "仅传")
	}

	// Verify sslrootcert=system upgrades TLS verification to verify-full with system roots.
	sysCfg, err := parsePostgreSQLConfig("postgres://user:pass@ep.neon.tech:5432/neondb?sslmode=require&sslrootcert=system")
	if err != nil {
		t.Fatalf("parsePostgreSQLConfig sslrootcert=system failed: %v", err)
	}
	if sysCfg.TLSConfig == nil || sysCfg.TLSConfig.RootCAs == nil || sysCfg.TLSConfig.ClientCAs != nil || sysCfg.TLSConfig.ServerName != "ep.neon.tech" || sysCfg.TLSConfig.InsecureSkipVerify {
		t.Fatalf("sslrootcert=system did not configure verify-full system TLS: %#v", sysCfg.TLSConfig)
	}

	// Verify key=value sslrootcert=system with escaped trailing backslash (\\) or escaped space preserves password and enforces verified TLS.
	escBackslashCfg, err := parsePostgreSQLConfig(`host=ep.neon.tech dbname=neondb sslmode=require sslrootcert=system password=foo\\`)
	if err != nil {
		t.Fatalf("parsePostgreSQLConfig escaped trailing backslash failed: %v", err)
	}
	if escBackslashCfg.Password != `foo\` {
		t.Fatalf("parsed escaped backslash password = %q, want %q", escBackslashCfg.Password, `foo\`)
	}
	if escBackslashCfg.TLSConfig == nil || escBackslashCfg.TLSConfig.RootCAs == nil || escBackslashCfg.TLSConfig.ClientCAs != nil || escBackslashCfg.TLSConfig.InsecureSkipVerify {
		t.Fatalf("escaped backslash sslrootcert=system TLS config invalid: %#v", escBackslashCfg.TLSConfig)
	}

	escSpaceCfg, err := parsePostgreSQLConfig(`host=ep.neon.tech dbname=neondb sslmode=require password=foo\  sslrootcert=system`)
	if err != nil {
		t.Fatalf("parsePostgreSQLConfig escaped space before sslrootcert=system failed: %v", err)
	}
	if escSpaceCfg.Password != "foo " {
		t.Fatalf("parsed escaped space password = %q, want %q", escSpaceCfg.Password, "foo ")
	}
	if escSpaceCfg.TLSConfig == nil || escSpaceCfg.TLSConfig.RootCAs == nil || escSpaceCfg.TLSConfig.ClientCAs != nil || escSpaceCfg.TLSConfig.InsecureSkipVerify {
		t.Fatalf("escaped space sslrootcert=system TLS config invalid: %#v", escSpaceCfg.TLSConfig)
	}

	// Verify trailing empty unquoted key= with sslrootcert=system keeps password=""
	// and enforces verified TLS with system roots (both verify-full and require).
	for _, dsn := range []string{
		"host=ep.neon.tech dbname=neondb sslmode=verify-full sslrootcert=system password=",
		"host=ep.neon.tech dbname=neondb sslmode=require sslrootcert=system password=",
	} {
		emptyPassCfg, err := parsePostgreSQLConfig(dsn)
		if err != nil {
			t.Fatalf("parsePostgreSQLConfig(%q) failed: %v", dsn, err)
		}
		if emptyPassCfg.Password != "" {
			t.Fatalf("parsePostgreSQLConfig(%q) password = %q, want empty string", dsn, emptyPassCfg.Password)
		}
		if emptyPassCfg.TLSConfig == nil || emptyPassCfg.TLSConfig.RootCAs == nil || emptyPassCfg.TLSConfig.ClientCAs != nil || emptyPassCfg.TLSConfig.InsecureSkipVerify || emptyPassCfg.TLSConfig.ServerName != "ep.neon.tech" {
			t.Fatalf("parsePostgreSQLConfig(%q) TLS config invalid: %#v", dsn, emptyPassCfg.TLSConfig)
		}
	}

	// Verify non-empty password ending in '=' (e.g., base64 padding) is not corrupted
	// when sslrootcert=system appends sslmode=verify-full.
	base64PassCfg, err := parsePostgreSQLConfig("host=ep.neon.tech dbname=neondb sslmode=require sslrootcert=system password=dGVzdA==")
	if err != nil {
		t.Fatalf("parsePostgreSQLConfig base64 password failed: %v", err)
	}
	if base64PassCfg.Password != "dGVzdA==" {
		t.Fatalf("parsed base64 password = %q, want %q", base64PassCfg.Password, "dGVzdA==")
	}
	if base64PassCfg.TLSConfig == nil || base64PassCfg.TLSConfig.RootCAs == nil || base64PassCfg.TLSConfig.ClientCAs != nil || base64PassCfg.TLSConfig.InsecureSkipVerify {
		t.Fatalf("base64 password sslrootcert=system TLS config invalid: %#v", base64PassCfg.TLSConfig)
	}

	// Verify multi-host fallback sslrootcert=system enforces verified TLS on primary and all fallbacks without setting ClientCAs.
	multiHostCfg, err := parsePostgreSQLConfig("host=ep1.neon.tech,ep2.neon.tech dbname=neondb sslmode=require sslrootcert=system")
	if err != nil {
		t.Fatalf("parsePostgreSQLConfig multi-host sslrootcert=system failed: %v", err)
	}
	if multiHostCfg.TLSConfig == nil || multiHostCfg.TLSConfig.RootCAs == nil || multiHostCfg.TLSConfig.ClientCAs != nil || multiHostCfg.TLSConfig.InsecureSkipVerify {
		t.Fatalf("multi-host primary TLS config invalid: %#v", multiHostCfg.TLSConfig)
	}
	if len(multiHostCfg.Fallbacks) == 0 {
		t.Fatal("expected multi-host fallback config")
	}
	for i, fb := range multiHostCfg.Fallbacks {
		if fb.TLSConfig == nil || fb.TLSConfig.RootCAs == nil || fb.TLSConfig.ClientCAs != nil || fb.TLSConfig.InsecureSkipVerify {
			t.Fatalf("multi-host fallback[%d] TLS config invalid: %#v", i, fb.TLSConfig)
		}
	}

	// Verify URI query parsing matches pgx v5.14+ libpq rules:
	// - literal '?' inside userinfo password before '@' is not mistaken for query start
	// - '@' in query with '/' path separator or percent-encoded '%40' parses cleanly
	qPassCfg, err := parsePostgreSQLConfig("postgres://user:p?ss@127.0.0.1:5432/metrics?sslrootcert=system")
	if err != nil {
		t.Fatalf("parsePostgreSQLConfig password with literal '?' failed: %v", err)
	}
	if qPassCfg.Password != "p?ss" || qPassCfg.Database != "metrics" {
		t.Fatalf("unexpected password-with-? parsed params: pass=%q db=%q", qPassCfg.Password, qPassCfg.Database)
	}
	if qPassCfg.TLSConfig == nil || qPassCfg.TLSConfig.RootCAs == nil || qPassCfg.TLSConfig.ClientCAs != nil || qPassCfg.TLSConfig.InsecureSkipVerify {
		t.Fatalf("password-with-? sslrootcert=system TLS config invalid: %#v", qPassCfg.TLSConfig)
	}

	for _, uri := range []string{
		"postgres://127.0.0.1:5432/?dbname=metrics&application_name=ops@prod&sslrootcert=system",
		"postgres://127.0.0.1:5432?dbname=metrics&application_name=ops%40prod&sslrootcert=system",
	} {
		cfg, err := parsePostgreSQLConfig(uri)
		if err != nil {
			t.Fatalf("parsePostgreSQLConfig(%q) failed: %v", uri, err)
		}
		if cfg.Database != "metrics" || cfg.RuntimeParams["application_name"] != "ops@prod" {
			t.Fatalf("parsePostgreSQLConfig(%q) params: db=%q app=%q", uri, cfg.Database, cfg.RuntimeParams["application_name"])
		}
		if cfg.TLSConfig == nil || cfg.TLSConfig.RootCAs == nil || cfg.TLSConfig.ClientCAs != nil || cfg.TLSConfig.InsecureSkipVerify {
			t.Fatalf("parsePostgreSQLConfig(%q) sslrootcert=system TLS config invalid: %#v", uri, cfg.TLSConfig)
		}
	}
}

func TestSafeMetricDialAndLookupRejectMetadataIPs(t *testing.T) {
	prevLookup := lookupMetricIPAddrs
	t.Cleanup(func() { lookupMetricIPAddrs = prevLookup })

	blockedIPs := [][]net.IPAddr{
		{{IP: net.ParseIP("169.254.169.254")}},
		{{IP: net.ParseIP("100.100.100.200")}},
		{{IP: net.ParseIP("fd00:ec2::254")}},
		{{IP: net.ParseIP("fe80::1"), Zone: "eth0"}},
		{{IP: net.ParseIP("64:ff9b::169.254.169.254")}},
		{{IP: net.ParseIP("64:ff9b::100.100.100.200")}},
		{{IP: net.ParseIP("64:ff9b:1::1")}},
		{{IP: net.ParseIP("::ffff:0:169.254.169.254")}},
		{{IP: net.ParseIP("0.0.0.0")}},
		{{IP: net.ParseIP("::")}},
		{{IP: net.ParseIP("0.1.2.3")}},
		{{IP: net.ParseIP("224.0.0.1")}},
		{{IP: net.ParseIP("127.0.0.1")}, {IP: net.ParseIP("169.254.169.254")}},
	}
	for _, addrs := range blockedIPs {
		resolved := addrs
		lookupMetricIPAddrs = func(context.Context, string) ([]net.IPAddr, error) {
			return resolved, nil
		}
		if _, err := safeMetricLookupHost(context.Background(), "rebind.example.invalid"); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("safeMetricLookupHost(%v) err = %v, want ErrInvalidArgument", resolved, err)
		}
		if _, err := safeMetricDialContext(context.Background(), "tcp", "rebind.example.invalid:3306"); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("safeMetricDialContext(%v) err = %v, want ErrInvalidArgument", resolved, err)
		}
	}

	// Verify both MySQL and PostgreSQL Open enforce dial-time IP validation.
	lookupMetricIPAddrs = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := Open(ctx, MySQL("user:pass@tcp(rebind.example.invalid:3306)/metrics")); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("MySQL Open with metadata DNS resolution err = %v, want ErrInvalidArgument", err)
	}
	if _, err := Open(ctx, PostgreSQL("postgres://user:pass@rebind.example.invalid:5432/metrics?sslmode=disable")); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("PostgreSQL Open with metadata DNS resolution err = %v, want ErrInvalidArgument", err)
	}

	// Verify valid loopback resolution still dials cleanly.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			_ = conn.Close()
		}
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	lookupMetricIPAddrs = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	conn, err := safeMetricDialContext(ctx, "tcp", net.JoinHostPort("local-db.example.invalid", port))
	if err != nil {
		t.Fatalf("safeMetricDialContext valid loopback failed: %v", err)
	}
	_ = conn.Close()
}

func TestOpenSQLiteAutoMigrateFalseSkipsWALMutation(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "probe.db")
	rawDB, err := sql.Open("sqlite3", "file:"+filepath.ToSlash(dbPath)+"?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE sample(id INTEGER PRIMARY KEY)`); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	var modeBefore string
	if err := rawDB.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&modeBefore); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	_ = rawDB.Close()

	store, err := Open(ctx, SQLite("file:"+filepath.ToSlash(dbPath)+"?mode=ro&_txlock=deferred", WithAutoMigrate(false)))
	if err != nil {
		t.Fatalf("open read-only sqlite with AutoMigrate=false: %v", err)
	}
	if err := store.Ping(ctx); err != nil {
		_ = store.Close()
		t.Fatalf("ping read-only sqlite store: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close read-only sqlite store: %v", err)
	}

	if _, err := os.Stat(dbPath + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("AutoMigrate=false created -wal file: err=%v", err)
	}
	checkDB, err := sql.Open("sqlite3", "file:"+filepath.ToSlash(dbPath)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer checkDB.Close()
	var modeAfter string
	if err := checkDB.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&modeAfter); err != nil {
		t.Fatal(err)
	}
	if modeAfter != modeBefore {
		t.Fatalf("journal_mode changed from %q to %q during AutoMigrate=false open", modeBefore, modeAfter)
	}
}
