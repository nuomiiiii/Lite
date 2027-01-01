package migrations_test

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/nuomiiiii/lite/database/metricstore"
	appconfig "github.com/nuomiiiii/lite/pkg/config"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const compatibilityNodeID = "lite-storage-node"

type compatibilityExpected struct {
	trafficUp   int64
	trafficDown int64
}

func TestMetricDatabaseUpgradeCompatibility(t *testing.T) {
	versions := []struct {
		name          string
		withWatermark bool
	}{
		{name: "without-watermark"},
		{name: "with-watermark", withWatermark: true},
	}
	for _, version := range versions {
		t.Run(version.name, func(t *testing.T) {
			closeActiveMetricStore(t)
			_ = openCompatibilityConfigDB(t)
			base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
			metricPath := filepath.Join(t.TempDir(), "metrics.db")
			seedLegacyMetricStore(t, metricPath, base, version.withWatermark)
			setCompatibilityMetricConfig(t, metricPath)

			summary, err := metricstore.InspectSQLiteStorageMigration(context.Background())
			if err != nil {
				t.Fatalf("inspect %s metric database: %v", version.name, err)
			}
			if !summary.Required || summary.Layout != "legacy" || summary.SourceRows != 11 {
				t.Fatalf("unexpected %s preflight summary: %#v", version.name, summary)
			}

			if err := metricstore.InitializeStore(); err != nil {
				t.Fatalf("upgrade %s metric database to V4: %v", version.name, err)
			}
			t.Cleanup(func() { _ = metricstore.CloseStoreContext(context.Background()) })
			assertCompatibilityReadAPIs(t, base, compatibilityExpected{trafficUp: 123456789, trafficDown: 987654321})

			summary, err = metricstore.InspectSQLiteStorageMigration(context.Background())
			if err != nil {
				t.Fatalf("inspect upgraded %s metric database: %v", version.name, err)
			}
			if summary.Required || summary.Layout != "current" {
				t.Fatalf("unexpected %s post-upgrade summary: %#v", version.name, summary)
			}
		})
	}
}

func openCompatibilityConfigDB(t *testing.T) *gorm.DB {
	t.Helper()
	path := filepath.ToSlash(filepath.Join(t.TempDir(), "lite.db"))
	db, err := gorm.Open(sqlite.Open("file:"+path+"?mode=rwc"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open compatibility main database: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get compatibility main SQL database: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&appconfig.ConfigItem{}); err != nil {
		t.Fatalf("create compatibility configuration table: %v", err)
	}
	appconfig.SetDb(db)
	return db
}

func seedLegacyMetricStore(t *testing.T, path string, base time.Time, withWatermark bool) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open legacy metric database: %v", err)
	}
	statements := []string{
		`CREATE TABLE metric_definitions (
		 name VARCHAR(191) PRIMARY KEY, type VARCHAR(32) NOT NULL, unit VARCHAR(64) NOT NULL DEFAULT '',
		 description TEXT NOT NULL DEFAULT '', retention_days INTEGER NOT NULL DEFAULT 0, metadata TEXT NOT NULL,
		 created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL)`,
		`CREATE TABLE metric_points (
		 id INTEGER PRIMARY KEY AUTOINCREMENT, metric_name VARCHAR(191) NOT NULL, entity_id VARCHAR(191) NOT NULL,
		 tags_hash VARCHAR(64) NOT NULL, ts_nano BIGINT NOT NULL, value DOUBLE PRECISION NOT NULL,
		 tags TEXT NOT NULL, labels TEXT NOT NULL, created_at BIGINT NOT NULL,
		 UNIQUE(metric_name, entity_id, tags_hash, ts_nano))`,
		`CREATE TABLE metric_rollups (
		 id INTEGER PRIMARY KEY AUTOINCREMENT, metric_name VARCHAR(191) NOT NULL, entity_id VARCHAR(191) NOT NULL,
		 tags_hash VARCHAR(64) NOT NULL, tags TEXT NOT NULL, resolution_nano BIGINT NOT NULL, bucket_nano BIGINT NOT NULL,
		 count BIGINT NOT NULL, sum DOUBLE PRECISION NOT NULL, sum_sq DOUBLE PRECISION NOT NULL,
		 min_val DOUBLE PRECISION NOT NULL, max_val DOUBLE PRECISION NOT NULL, first_val DOUBLE PRECISION NOT NULL,
		 first_ts BIGINT NOT NULL, last_val DOUBLE PRECISION NOT NULL, last_ts BIGINT NOT NULL,
		 digest BLOB, created_at BIGINT NOT NULL,
		 UNIQUE(metric_name, entity_id, tags_hash, resolution_nano, bucket_nano))`,
	}
	if withWatermark {
		statements = append(statements, "CREATE TABLE metric_compaction_watermarks (metric_name VARCHAR(191) PRIMARY KEY, watermark_nano BIGINT NOT NULL, updated_at BIGINT NOT NULL)")
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			t.Fatalf("create legacy metric schema: %v", err)
		}
	}
	points := []struct {
		name     string
		value    float64
		tagsHash string
		tags     string
	}{
		{name: metricstore.MetricCPU, value: 42.5, tagsHash: "none", tags: `{}`},
		{name: metricstore.MetricNetTotalUp, value: 8000000000123, tagsHash: "none", tags: `{}`},
		{name: metricstore.MetricNetTotalDown, value: 7000000000456, tagsHash: "none", tags: `{}`},
		{name: metricstore.MetricTrafficUp, value: 123456789, tagsHash: "none", tags: `{}`},
		{name: metricstore.MetricTrafficDown, value: 987654321, tagsHash: "none", tags: `{}`},
		{name: metricstore.MetricGPUDeviceUsage, value: 67.5, tagsHash: "gpu-0", tags: `{"device_index":"0","device_name":"GPU 0"}`},
		{name: metricstore.MetricGPUMem, value: 4096, tagsHash: "gpu-0", tags: `{"device_index":"0","device_name":"GPU 0"}`},
		{name: metricstore.MetricGPUMemTotal, value: 8192, tagsHash: "gpu-0", tags: `{"device_index":"0","device_name":"GPU 0"}`},
		{name: metricstore.MetricGPUTemp, value: 55, tagsHash: "gpu-0", tags: `{"device_index":"0","device_name":"GPU 0"}`},
		{name: metricstore.MetricPingLatency, value: 36, tagsHash: "ping-7", tags: `{"task_id":"7"}`},
		{name: metricstore.MetricPingLoss, value: 0, tagsHash: "ping-7", tags: `{"task_id":"7"}`},
	}
	for _, point := range points {
		if _, err := db.Exec(`INSERT INTO metric_points
			(metric_name, entity_id, tags_hash, ts_nano, value, tags, labels, created_at)
			VALUES (?, ?, ?, ?, ?, ?, '{}', ?)`, point.name, compatibilityNodeID, point.tagsHash, base.UnixNano(), point.value, point.tags, base.UnixNano()); err != nil {
			_ = db.Close()
			t.Fatalf("seed legacy metric %s: %v", point.name, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy metric database: %v", err)
	}
}

func setCompatibilityMetricConfig(t *testing.T, metricPath string) {
	t.Helper()
	if err := appconfig.SetMany(map[string]any{
		metricstore.MetricDBDriverKey:    "sqlite",
		metricstore.MetricDBDSNKey:       filepath.ToSlash(metricPath),
		metricstore.MetricTablePrefixKey: "metric_",
	}); err != nil {
		t.Fatalf("set compatibility metric configuration: %v", err)
	}
}

func closeActiveMetricStore(t *testing.T) {
	t.Helper()
	if err := metricstore.CloseStoreContext(context.Background()); err != nil {
		t.Fatalf("close previous metric store: %v", err)
	}
}

func assertCompatibilityReadAPIs(t *testing.T, timestamp time.Time, expected compatibilityExpected) {
	t.Helper()
	ctx := context.Background()
	start := timestamp.Add(-time.Minute)
	end := timestamp.Add(time.Hour + time.Minute)
	records, err := metricstore.GetRecordsByClientAndTimeForLoadType(ctx, compatibilityNodeID, start, end, "all")
	if err != nil {
		t.Fatalf("read client records after migration: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("client records after migration = %d, want 1: %#v", len(records), records)
	}
	record := records[0]
	if record.Cpu != 42.5 || record.NetTotalUp != 8000000000123 || record.NetTotalDown != 7000000000456 ||
		record.TrafficUp != expected.trafficUp || record.TrafficDown != expected.trafficDown {
		t.Fatalf("load or traffic values changed during migration: %#v", record)
	}
	all, err := metricstore.GetRecordsByTimeForLoadTypeMaxPoints(ctx, start, end, "all", -1)
	if err != nil || len(all) != 1 || all[0].Client != compatibilityNodeID {
		t.Fatalf("read all records after migration: records=%#v err=%v", all, err)
	}
	gpu, err := metricstore.GetGPURecordsByClientAndTime(ctx, compatibilityNodeID, start, end)
	if err != nil || len(gpu) != 1 || gpu[0].DeviceIndex != 0 || gpu[0].DeviceName != "GPU 0" || gpu[0].Utilization != 67.5 || gpu[0].MemUsed != 4096 {
		t.Fatalf("read GPU records after migration: records=%#v err=%v", gpu, err)
	}
	pings, err := metricstore.GetPingRecords(ctx, compatibilityNodeID, 7, start, end)
	if err != nil || len(pings) != 1 || pings[0].TaskId != 7 || pings[0].Value != 36 {
		t.Fatalf("read ping records after migration: records=%#v err=%v", pings, err)
	}
	if got := fmt.Sprintf("%d/%d/%d/%d", record.NetTotalUp, record.NetTotalDown, record.TrafficUp, record.TrafficDown); got != fmt.Sprintf("%d/%d/%d/%d", int64(8000000000123), int64(7000000000456), expected.trafficUp, expected.trafficDown) {
		t.Fatalf("traffic precision changed during migration: %s", got)
	}
}
