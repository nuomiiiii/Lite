package metric

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSQLiteExistingV9UpgradeIsZeroDowntimeAndPreservesAllData(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "metrics-v9.db")
	dsn := "file:" + filepath.ToSlash(dbPath)
	policy := RollupPolicy{
		RawRetention: 15 * time.Minute,
		Tiers: []RollupTier{
			{Interval: time.Minute, Retention: 24 * time.Hour},
			{Interval: time.Hour, Retention: 30 * 24 * time.Hour},
		},
	}

	store, err := Open(ctx, SQLite(dsn, WithRollupPolicy(policy)))
	if err != nil {
		t.Fatalf("open initial store: %v", err)
	}
	for _, def := range []Definition{
		{Name: "cpu.usage", Type: TypeGauge, RetentionDays: 30},
		{Name: "net.tx", Type: TypeCounter, RetentionDays: 30},
		{Name: sqliteMergedPingLatencyMetric, Type: TypeGauge, RetentionDays: 30},
	} {
		if err := store.CreateMetric(ctx, def); err != nil {
			t.Fatalf("create metric %s: %v", def.Name, err)
		}
	}

	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	points := make([]Point, 0, 400)
	for i := 0; i < 120; i++ {
		ts := now.Add(-3*time.Hour + time.Duration(i)*time.Minute)
		for _, entity := range []string{"node-a", "node-b"} {
			points = append(points,
				Point{MetricName: "cpu.usage", EntityID: entity, Timestamp: ts, Value: 20 + float64(i%40)},
				Point{MetricName: "net.tx", EntityID: entity, Timestamp: ts, Value: float64(1000 + i*10)},
				Point{
					MetricName: sqliteMergedPingLatencyMetric,
					EntityID:   entity,
					Timestamp:  ts,
					Value:      15.5 + float64(i%25)*1.25,
					Tags:       map[string]string{"task_id": "7"},
				},
			)
		}
		if i%15 == 0 {
			points = append(points, Point{
				MetricName: sqliteMergedPingLatencyMetric,
				EntityID:   "node-a",
				Timestamp:  ts.Add(20 * time.Second),
				Value:      -1,
				Tags:       map[string]string{"task_id": "7"},
			})
		}
	}
	for i := 0; i < 10; i++ {
		ts := now.Add(-12*time.Minute + time.Duration(i)*time.Minute)
		points = append(points,
			Point{MetricName: "cpu.usage", EntityID: "node-a", Timestamp: ts, Value: 55 + float64(i)},
			Point{MetricName: sqliteMergedPingLatencyMetric, EntityID: "node-a", Timestamp: ts, Value: 33.25 + float64(i), Tags: map[string]string{"task_id": "7"}},
		)
	}
	if err := store.WriteBatch(ctx, points); err != nil {
		t.Fatalf("write seed points: %v", err)
	}
	if _, err := store.Compact(ctx, now); err != nil {
		t.Fatalf("compact seed points: %v", err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin seal tx: %v", err)
	}
	if _, err := store.sealSQLiteV4PointsTx(ctx, tx, "", now.Add(-4*time.Minute).UnixNano(), 1000, 0); err != nil {
		_ = tx.Rollback()
		t.Fatalf("seal point blocks: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seal tx: %v", err)
	}

	// Capture expected query outputs.
	cpuQuery := AggregateQuery{
		Query:          Query{MetricName: "cpu.usage", Start: now.Add(-4 * time.Hour), End: now, Order: OrderAsc},
		Aggregation:    AggAvg,
		Interval:       15 * time.Minute,
		PreserveSeries: true,
		OmitTags:       true,
	}
	wantCPU, err := store.DashboardSeries(ctx, cpuQuery, now)
	if err != nil {
		t.Fatalf("baseline cpu dashboard series: %v", err)
	}
	pingQueries := []AggregateQuery{{
		Query:          Query{MetricName: sqliteMergedPingLatencyMetric, EntityID: "node-a", Start: now.Add(-4 * time.Hour), End: now, Tags: map[string]string{"task_id": "7"}, Order: OrderAsc},
		Aggregation:    AggAvg,
		Interval:       15 * time.Minute,
		PreserveSeries: true,
	}}
	wantPingSummaries, wantPingDists, err := store.PingSeriesSummaryWithDistributionsBatch(ctx, pingQueries, now)
	if err != nil {
		t.Fatalf("baseline ping summary+dist: %v", err)
	}
	wantRawPoints, err := store.Query(ctx, Query{MetricName: "cpu.usage", EntityID: "node-a", Start: now.Add(-15 * time.Minute), End: now, Order: OrderAsc})
	if err != nil {
		t.Fatalf("baseline raw points: %v", err)
	}
	wantLatest, wantLatestOK, err := store.LatestBefore(ctx, "cpu.usage", "node-a", now)
	if err != nil || !wantLatestOK {
		t.Fatalf("baseline latest before: ok=%v err=%v", wantLatestOK, err)
	}
	wantEntities, err := store.EntityIDs(ctx, Query{MetricName: "cpu.usage", Start: now.Add(-4 * time.Hour), End: now})
	if err != nil {
		t.Fatalf("baseline entity ids: %v", err)
	}

	// Simulate an existing V9 database (legacy column order and without the
	// new series_end indexes).
	downgradeToExistingV9(t, ctx, store)
	if err := store.Close(); err != nil {
		t.Fatalf("close v9 store: %v", err)
	}

	// Existing V9 DB must NOT trigger the offline storage-upgrade page!
	summary, err := InspectSQLiteMigration(ctx, SQLite(dsn))
	if err != nil {
		t.Fatalf("inspect v9 migration: %v", err)
	}
	if summary.Required || summary.Layout != "current" {
		t.Fatalf("existing V9 DB should upgrade online without downtime, got %+v", summary)
	}

	// Opening online automatically adds the new end_nano indexes and opens a
	// dedicated read-only pool even when ReadPoolSize == 1.
	reopened, err := Open(ctx, SQLite(dsn, WithRollupPolicy(policy), WithSQLiteReadPool(1)))
	if err != nil {
		t.Fatalf("open existing v9 store: %v", err)
	}
	defer reopened.Close()

	for _, idxName := range []string{
		reopened.cfg.TablePrefix + "_point_blocks_series_end_idx",
		reopened.cfg.TablePrefix + "_rollup_blocks_series_end_idx",
	} {
		var name string
		if err := reopened.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, idxName).Scan(&name); err != nil {
			t.Fatalf("expected index %s to be created on online open: %v", idxName, err)
		}
	}
	for _, triggerName := range []string{
		reopened.cfg.TablePrefix + "points_insert_v3",
		reopened.cfg.TablePrefix + "rollups_insert_v3",
	} {
		var triggerSQL string
		if err := reopened.db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?`, triggerName).Scan(&triggerSQL); err != nil {
			t.Fatalf("expected trigger %s to exist on online open: %v", triggerName, err)
		}
		if !strings.Contains(strings.ToUpper(triggerSQL), "WHERE TAGS IS NOT EXCLUDED.TAGS") {
			t.Fatalf("expected legacy trigger %s to be upgraded online, got: %s", triggerName, triggerSQL)
		}
	}
	var integrity string
	if err := reopened.db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("integrity_check failed: %q err=%v", integrity, err)
	}
	if reopened.readDB == nil {
		t.Fatalf("expected readDB to be initialized when ReadPoolSize=1")
	}
	if _, err := reopened.readDB.ExecContext(ctx, `DELETE FROM `+reopened.tables.definitions+` WHERE name = 'nonexistent'`); err == nil {
		t.Fatalf("expected read-only pool to reject write statement")
	}

	// All queries must match bit-for-bit on the existing V9 database.
	gotCPU, err := reopened.DashboardSeries(ctx, cpuQuery, now)
	if err != nil || !reflect.DeepEqual(gotCPU, wantCPU) {
		t.Fatalf("cpu dashboard series mismatch on V9 DB: err=%v", err)
	}
	gotPingSummaries, gotPingDists, err := reopened.PingSeriesSummaryWithDistributionsBatch(ctx, pingQueries, now)
	if err != nil || !reflect.DeepEqual(gotPingSummaries, wantPingSummaries) || !reflect.DeepEqual(gotPingDists, wantPingDists) {
		t.Fatalf("ping summary/dist mismatch on V9 DB: err=%v", err)
	}
	gotRawPoints, err := reopened.Query(ctx, Query{MetricName: "cpu.usage", EntityID: "node-a", Start: now.Add(-15 * time.Minute), End: now, Order: OrderAsc})
	if err != nil || !reflect.DeepEqual(gotRawPoints, wantRawPoints) {
		t.Fatalf("raw points mismatch on V9 DB: err=%v", err)
	}
	gotLatest, gotLatestOK, err := reopened.LatestBefore(ctx, "cpu.usage", "node-a", now)
	if err != nil || !gotLatestOK || !reflect.DeepEqual(gotLatest, wantLatest) {
		t.Fatalf("LatestBefore mismatch on V9 DB: ok=%v err=%v", gotLatestOK, err)
	}
	gotEntities, err := reopened.EntityIDs(ctx, Query{MetricName: "cpu.usage", Start: now.Add(-4 * time.Hour), End: now})
	if err != nil || !reflect.DeepEqual(gotEntities, wantEntities) {
		t.Fatalf("EntityIDs mismatch on V9 DB: err=%v", err)
	}
}

func downgradeToExistingV9(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin downgrade tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	tmpPoint := s.tables.pointBlocks + "_v9_old"
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (
		series_id INTEGER NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
		start_nano BIGINT NOT NULL,
		end_nano BIGINT NOT NULL,
		point_count INTEGER NOT NULL,
		codec INTEGER NOT NULL,
		checksum INTEGER NOT NULL,
		payload BLOB NOT NULL,
		axis_id INTEGER REFERENCES %s(id),
		PRIMARY KEY(series_id, start_nano)
	) WITHOUT ROWID`, tmpPoint, s.tables.series, s.tables.pointAxes)); err != nil {
		t.Fatalf("create v9 point_blocks: %v", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(
		`INSERT INTO %s (series_id, start_nano, end_nano, point_count, codec, checksum, payload, axis_id)
		 SELECT series_id, start_nano, end_nano, point_count, codec, checksum, payload, axis_id FROM %s`,
		tmpPoint, s.tables.pointBlocks,
	)); err != nil {
		t.Fatalf("copy v9 point_blocks: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE `+s.tables.pointBlocks); err != nil {
		t.Fatalf("drop point_blocks: %v", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO %s`, tmpPoint, s.tables.pointBlocks)); err != nil {
		t.Fatalf("rename v9 point_blocks: %v", err)
	}

	tmpRollup := s.tables.rollupBlocks + "_v9_old"
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (
		series_id INTEGER NOT NULL REFERENCES %s(id) ON DELETE CASCADE,
		resolution_nano BIGINT NOT NULL,
		start_nano BIGINT NOT NULL,
		end_nano BIGINT NOT NULL,
		bucket_count INTEGER NOT NULL,
		codec INTEGER NOT NULL,
		checksum INTEGER NOT NULL,
		payload BLOB NOT NULL,
		digest_codec INTEGER NOT NULL DEFAULT 0,
		digest_checksum INTEGER NOT NULL DEFAULT 0,
		digest_payload BLOB,
		axis_id INTEGER REFERENCES %s(id),
		PRIMARY KEY(series_id, resolution_nano, start_nano)
	) WITHOUT ROWID`, tmpRollup, s.tables.series, s.tables.rollupAxes)); err != nil {
		t.Fatalf("create v9 rollup_blocks: %v", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(
		`INSERT INTO %s (series_id, resolution_nano, start_nano, end_nano, bucket_count, codec, checksum,
		                 payload, digest_codec, digest_checksum, digest_payload, axis_id)
		 SELECT series_id, resolution_nano, start_nano, end_nano, bucket_count, codec, checksum,
		        payload, digest_codec, digest_checksum, digest_payload, axis_id FROM %s`,
		tmpRollup, s.tables.rollupBlocks,
	)); err != nil {
		t.Fatalf("copy v9 rollup_blocks: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE `+s.tables.rollupBlocks); err != nil {
		t.Fatalf("drop rollup_blocks: %v", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO %s`, tmpRollup, s.tables.rollupBlocks)); err != nil {
		t.Fatalf("rename v9 rollup_blocks: %v", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s_point_blocks_time_idx ON %s (start_nano, end_nano)`, s.cfg.TablePrefix, s.tables.pointBlocks)); err != nil {
		t.Fatalf("recreate v9 point time idx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s_rollup_blocks_time_idx ON %s (resolution_nano, start_nano, end_nano)`, s.cfg.TablePrefix, s.tables.rollupBlocks)); err != nil {
		t.Fatalf("recreate v9 rollup time idx: %v", err)
	}
	if err := s.createSQLiteV6PointAxisReferences(ctx, tx); err != nil {
		t.Fatalf("recreate v9 point axis refs: %v", err)
	}
	if err := s.createSQLiteV4RollupAxisReferences(ctx, tx); err != nil {
		t.Fatalf("recreate v9 rollup axis refs: %v", err)
	}
	// Replace insert triggers with legacy definitions lacking WHERE tags IS NOT excluded.tags.
	pointInsertTrigger := s.cfg.TablePrefix + "points_insert_v3"
	if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+pointInsertTrigger); err != nil {
		t.Fatalf("drop point trigger: %v", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE TRIGGER %s INSTEAD OF INSERT ON %s BEGIN
		INSERT INTO %s (metric_name, entity_id, tags_hash, tags)
		VALUES (NEW.metric_name, NEW.entity_id, NEW.tags_hash, NEW.tags)
		ON CONFLICT(metric_name, entity_id, tags_hash) DO UPDATE SET tags = excluded.tags;
		INSERT INTO %s (series_id, ts_nano, value, labels, created_at)
		SELECT id, NEW.ts_nano, NEW.value, NEW.labels, NEW.created_at FROM %s
		WHERE metric_name = NEW.metric_name AND entity_id = NEW.entity_id AND tags_hash = NEW.tags_hash
		ON CONFLICT(series_id, ts_nano) DO UPDATE SET
		  value = excluded.value, labels = excluded.labels, created_at = excluded.created_at;
		END`, pointInsertTrigger, s.tables.points, s.tables.series, s.tables.pointValues, s.tables.series)); err != nil {
		t.Fatalf("recreate legacy point trigger: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA user_version = 9`); err != nil {
		t.Fatalf("set user_version=9: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit v9 downgrade: %v", err)
	}
}

func TestSQLiteConnectHookAppliesPragmasAcrossReopen(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "metrics-hook.db")
	store, err := Open(ctx, SQLite("file:"+filepath.ToSlash(dbPath), WithSQLiteReadPool(2), WithSQLiteCacheSizeKB(3072), WithSQLiteReadCacheSizeKB(1536)))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	// Force underlying connections to drop and reopen.
	store.db.SetMaxIdleConns(0)
	store.readDB.SetMaxIdleConns(0)

	for round := 0; round < 2; round++ {
		var fk, tempStore, cacheKB int
		if err := store.db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
			t.Fatalf("round %d writer foreign_keys=%d err=%v", round, fk, err)
		}
		if err := store.db.QueryRowContext(ctx, `PRAGMA temp_store`).Scan(&tempStore); err != nil || tempStore != 2 {
			t.Fatalf("round %d writer temp_store=%d err=%v", round, tempStore, err)
		}
		if err := store.db.QueryRowContext(ctx, `PRAGMA cache_size`).Scan(&cacheKB); err != nil || cacheKB != -3072 {
			t.Fatalf("round %d writer cache_size=%d err=%v", round, cacheKB, err)
		}

		var roQueryOnly, roTempStore, roCacheKB int
		if err := store.readDB.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&roQueryOnly); err != nil || roQueryOnly != 1 {
			t.Fatalf("round %d reader query_only=%d err=%v", round, roQueryOnly, err)
		}
		if err := store.readDB.QueryRowContext(ctx, `PRAGMA temp_store`).Scan(&roTempStore); err != nil || roTempStore != 2 {
			t.Fatalf("round %d reader temp_store=%d err=%v", round, roTempStore, err)
		}
		if err := store.readDB.QueryRowContext(ctx, `PRAGMA cache_size`).Scan(&roCacheKB); err != nil || roCacheKB != -1536 {
			t.Fatalf("round %d reader cache_size=%d err=%v", round, roCacheKB, err)
		}
	}
}

func TestLatestBeforeEntityIDsAndDeleteFastPaths(t *testing.T) {
	ctx := context.Background()
	store := newRollupStore(t, RollupPolicy{
		RawRetention: 10 * time.Minute,
		Tiers: []RollupTier{
			{Interval: time.Minute, Retention: 24 * time.Hour},
		},
	})
	if err := store.CreateMetric(ctx, Definition{Name: "cpu.usage", Type: TypeGauge, RetentionDays: 7}); err != nil {
		t.Fatalf("create metric: %v", err)
	}
	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)

	var points []Point
	for i := 0; i < 30; i++ {
		points = append(points, Point{
			MetricName: "cpu.usage", EntityID: "node-a",
			Timestamp: now.Add(-90*time.Minute + time.Duration(i)*time.Minute),
			Value:     float64(10 + i),
		})
	}
	for i := 0; i < 10; i++ {
		points = append(points, Point{
			MetricName: "cpu.usage", EntityID: "node-b",
			Timestamp: now.Add(-90*time.Minute + time.Duration(i)*time.Minute),
			Value:     float64(50 + i),
		})
	}
	for i := 0; i < 8; i++ {
		points = append(points, Point{
			MetricName: "cpu.usage", EntityID: "node-a",
			Timestamp: now.Add(-8*time.Minute + time.Duration(i)*time.Minute),
			Value:     float64(80 + i),
		})
	}
	if err := store.WriteBatch(ctx, points); err != nil {
		t.Fatalf("write points: %v", err)
	}
	if _, err := store.Compact(ctx, now); err != nil {
		t.Fatalf("compact: %v", err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin seal: %v", err)
	}
	if _, err := store.sealSQLiteV4PointsTx(ctx, tx, "cpu.usage", now.Add(-4*time.Minute).UnixNano(), 100, 0); err != nil {
		_ = tx.Rollback()
		t.Fatalf("seal points: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seal: %v", err)
	}
	if err := store.WriteBatch(ctx, []Point{
		{MetricName: "cpu.usage", EntityID: "node-a", Timestamp: now.Add(-6 * time.Minute), Value: 99.5},
	}); err != nil {
		t.Fatalf("write hot override: %v", err)
	}

	gotOverride, okOverride, err := store.LatestBefore(ctx, "cpu.usage", "node-a", now.Add(-5*time.Minute-30*time.Second))
	if err != nil || !okOverride || gotOverride.Value != 99.5 {
		t.Fatalf("LatestBefore hot override mismatch: ok=%v got=%#v err=%v", okOverride, gotOverride, err)
	}
	gotSealed, okSealed, err := store.LatestBefore(ctx, "cpu.usage", "node-a", now.Add(-6*time.Minute-30*time.Second))
	if err != nil || !okSealed || gotSealed.Value != 81 {
		t.Fatalf("LatestBefore sealed point mismatch: ok=%v got=%#v err=%v", okSealed, gotSealed, err)
	}
	gotRollup, okRollup, err := store.LatestBefore(ctx, "cpu.usage", "node-a", now.Add(-75*time.Minute))
	if err != nil || !okRollup || math.Abs(gotRollup.Value-24) > 1e-6 {
		t.Fatalf("LatestBefore rollup mismatch: ok=%v got=%#v err=%v", okRollup, gotRollup, err)
	}

	eRecent, err := store.EntityIDs(ctx, Query{MetricName: "cpu.usage", Start: now.Add(-10 * time.Minute), End: now})
	if err != nil || !reflect.DeepEqual(eRecent, []string{"node-a"}) {
		t.Fatalf("EntityIDs recent window: got=%v err=%v", eRecent, err)
	}
	eOld, err := store.EntityIDs(ctx, Query{MetricName: "cpu.usage", Start: now.Add(-85 * time.Minute), End: now.Add(-70 * time.Minute)})
	if err != nil || !reflect.DeepEqual(eOld, []string{"node-a", "node-b"}) {
		t.Fatalf("EntityIDs straddling rollup block: got=%v err=%v", eOld, err)
	}
	eGap, err := store.EntityIDs(ctx, Query{MetricName: "cpu.usage", Start: now.Add(-50 * time.Minute), End: now.Add(-20 * time.Minute)})
	if err != nil || len(eGap) != 0 {
		t.Fatalf("EntityIDs empty gap: got=%v err=%v", eGap, err)
	}

	deletedPoints, err := store.DeleteBefore(ctx, "cpu.usage", now.Add(-5*time.Minute))
	if err != nil {
		t.Fatalf("DeleteBefore: %v", err)
	}
	if deletedPoints != 3 {
		t.Fatalf("DeleteBefore count = %d, want 3 unique raw points", deletedPoints)
	}
	remaining, err := store.Query(ctx, Query{MetricName: "cpu.usage", EntityID: "node-a", Start: now.Add(-2 * time.Hour), End: now, Order: OrderAsc})
	if err != nil {
		t.Fatalf("query remaining points: %v", err)
	}
	if len(remaining) != 5 {
		t.Fatalf("expected 5 remaining raw points [-5m..-1m], got %d: %#v", len(remaining), remaining)
	}

	txDel, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin rollup delete tx: %v", err)
	}
	cutoffNano := now.Add(-75 * time.Minute).UnixNano()
	deletedRollups, err := store.deleteSQLiteV4RollupsTx(ctx, txDel, Query{MetricName: "cpu.usage"}, nil, &cutoffNano)
	if err != nil {
		_ = txDel.Rollback()
		t.Fatalf("deleteSQLiteV4RollupsTx straddling: %v", err)
	}
	if err := txDel.Commit(); err != nil {
		t.Fatalf("commit rollup delete tx: %v", err)
	}
	if deletedRollups != 25 {
		t.Fatalf("deleteSQLiteV4RollupsTx straddling count = %d, want 25 (10 whole + 15 straddling)", deletedRollups)
	}

	txDelAll, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin rollup delete-all tx: %v", err)
	}
	deletedRest, err := store.deleteSQLiteV4RollupsTx(ctx, txDelAll, Query{MetricName: "cpu.usage"}, nil, nil)
	if err != nil {
		_ = txDelAll.Rollback()
		t.Fatalf("deleteSQLiteV4RollupsTx all: %v", err)
	}
	if err := txDelAll.Commit(); err != nil {
		t.Fatalf("commit rollup delete-all tx: %v", err)
	}
	if deletedRest != 15 {
		t.Fatalf("deleteSQLiteV4RollupsTx all count = %d, want 15", deletedRest)
	}
	var remainingRollups int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+store.tables.rollupBlocks).Scan(&remainingRollups); err != nil {
		t.Fatalf("count remaining rollup blocks: %v", err)
	}
	if remainingRollups != 0 {
		t.Fatalf("expected 0 remaining rollup blocks, got %d", remainingRollups)
	}
}

func TestPingSeriesSummaryWithDistributionsBatchMatchesSeparateCalls(t *testing.T) {
	ctx := context.Background()
	store := newRollupStore(t, RollupPolicy{
		RawRetention: 15 * time.Minute,
		Tiers: []RollupTier{
			{Interval: time.Minute, Retention: 24 * time.Hour},
		},
	})
	if err := store.CreateMetric(ctx, Definition{Name: sqliteMergedPingLatencyMetric, Type: TypeGauge, RetentionDays: 7}); err != nil {
		t.Fatalf("create ping metric: %v", err)
	}
	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	var points []Point
	for i := 0; i < 90; i++ {
		ts := now.Add(-90*time.Minute + time.Duration(i)*time.Minute)
		for _, taskID := range []string{"1", "2"} {
			val := 20.0 + float64((i*7)%35)
			if i%12 == 0 {
				val = -1
			}
			points = append(points, Point{
				MetricName: sqliteMergedPingLatencyMetric,
				EntityID:   "node-a",
				Timestamp:  ts,
				Value:      val,
				Tags:       map[string]string{"task_id": taskID},
			})
		}
	}
	if err := store.WriteBatch(ctx, points); err != nil {
		t.Fatalf("write ping points: %v", err)
	}
	if _, err := store.Compact(ctx, now); err != nil {
		t.Fatalf("compact ping points: %v", err)
	}

	queries := []AggregateQuery{
		{
			Query:          Query{MetricName: sqliteMergedPingLatencyMetric, EntityID: "node-a", Start: now.Add(-90 * time.Minute), End: now, Tags: map[string]string{"task_id": "1"}, Order: OrderAsc},
			Aggregation:    AggAvg,
			Interval:       15 * time.Minute,
			PreserveSeries: true,
		},
		{
			Query:          Query{MetricName: sqliteMergedPingLatencyMetric, EntityID: "node-a", Start: now.Add(-90 * time.Minute), End: now, Tags: map[string]string{"task_id": "2"}, Order: OrderAsc},
			Aggregation:    AggAvg,
			Interval:       15 * time.Minute,
			PreserveSeries: true,
		},
	}

	wantSummaries, err := store.PingSeriesSummaryBatch(ctx, queries, now)
	if err != nil {
		t.Fatalf("separate PingSeriesSummaryBatch: %v", err)
	}
	wantDists, err := store.PingTaskDistributions(ctx, "node-a", now.Add(-90*time.Minute), now, now)
	if err != nil {
		t.Fatalf("separate PingTaskDistributions: %v", err)
	}

	gotSummaries, gotDists, err := store.PingSeriesSummaryWithDistributionsBatch(ctx, queries, now)
	if err != nil {
		t.Fatalf("combined PingSeriesSummaryWithDistributionsBatch: %v", err)
	}
	if !reflect.DeepEqual(gotSummaries, wantSummaries) {
		t.Fatalf("combined summaries mismatch\ngot=%#v\nwant=%#v", gotSummaries, wantSummaries)
	}
	for i, taskID := range []string{"1", "2"} {
		want := wantDists[taskID]
		got := gotDists[i][taskID]
		if got.OK != want.OK ||
			math.Abs(got.StdDev-want.StdDev) > 1e-6 ||
			math.Abs(got.P50-want.P50) > 1e-6 ||
			math.Abs(got.P99-want.P99) > 1e-6 {
			t.Fatalf("task %s distribution mismatch\ngot=%+v\nwant=%+v", taskID, got, want)
		}
	}
}

func TestSQLiteReclaimSpaceAndCheckpointWALConcurrentWithReaders(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "metrics-reclaim-concurrent.db")
	policy := RollupPolicy{
		RawRetention: 15 * time.Minute,
		Tiers:        []RollupTier{{Interval: time.Minute, Retention: 24 * time.Hour}},
	}
	store, err := Open(ctx, SQLite("file:"+filepath.ToSlash(dbPath), WithRollupPolicy(policy), WithSQLiteReadPool(2)))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	if err := store.CreateMetric(ctx, Definition{Name: "cpu.usage", Type: TypeGauge, RetentionDays: 7}); err != nil {
		t.Fatalf("create metric: %v", err)
	}
	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	points := make([]Point, 0, 120)
	for i := 0; i < 120; i++ {
		points = append(points, Point{
			MetricName: "cpu.usage",
			EntityID:   "node-a",
			Timestamp:  now.Add(-2*time.Hour + time.Duration(i)*time.Minute),
			Value:      20 + float64(i%50),
		})
	}
	if err := store.WriteBatch(ctx, points); err != nil {
		t.Fatalf("write points: %v", err)
	}
	if _, err := store.Compact(ctx, now); err != nil {
		t.Fatalf("compact points: %v", err)
	}

	var stop atomic.Bool
	errCh := make(chan error, 16)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for !stop.Load() {
				if id%2 == 0 {
					_, qErr := store.DashboardSeries(ctx, AggregateQuery{
						Query:          Query{MetricName: "cpu.usage", Start: now.Add(-2 * time.Hour), End: now, Order: OrderAsc},
						Aggregation:    AggAvg,
						Interval:       15 * time.Minute,
						PreserveSeries: true,
					}, now)
					if qErr != nil {
						select {
						case errCh <- fmt.Errorf("reader %d DashboardSeries: %w", id, qErr):
						default:
						}
						return
					}
				} else {
					if _, _, qErr := store.LatestBefore(ctx, "cpu.usage", "node-a", now); qErr != nil {
						select {
						case errCh <- fmt.Errorf("reader %d LatestBefore: %w", id, qErr):
						default:
						}
						return
					}
				}
			}
		}(g)
	}

	for round := 0; round < 3; round++ {
		if err := store.CheckpointWAL(ctx); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("round %d CheckpointWAL failed under concurrent readers: %v", round, err)
		}
		if err := store.ReclaimSpace(ctx); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("round %d ReclaimSpace failed under concurrent readers: %v", round, err)
		}
	}
	stop.Store(true)
	wg.Wait()
	close(errCh)
	for readErr := range errCh {
		t.Fatalf("concurrent reader error during maintenance: %v", readErr)
	}
}
