package metric

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func BenchmarkSQLitePingSummarySinglePassVsTwoPass(b *testing.B) {
	ctx := context.Background()
	dbPath := filepath.Join(b.TempDir(), "ping-single-pass.db")
	policy := RollupPolicy{
		RawRetention: 15 * time.Minute,
		Tiers:        []RollupTier{{Interval: time.Minute, Retention: 24 * time.Hour}},
	}
	store, err := Open(ctx, SQLite("file:"+filepath.ToSlash(dbPath), WithRollupPolicy(policy)))
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateMetric(ctx, Definition{Name: sqliteMergedPingLatencyMetric, Type: TypeGauge, RetentionDays: 7}); err != nil {
		b.Fatal(err)
	}

	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	taskIDs := []string{"1", "2", "3", "4", "5", "6"}
	var points []Point
	for _, tid := range taskIDs {
		for m := 0; m < 360; m++ {
			points = append(points, Point{
				MetricName: sqliteMergedPingLatencyMetric,
				EntityID:   "node-a",
				Timestamp:  now.Add(-6*time.Hour + time.Duration(m)*time.Minute),
				Value:      18 + float64((m*11)%40),
				Tags:       map[string]string{"task_id": tid},
			})
		}
	}
	if err := store.WriteBatch(ctx, points); err != nil {
		b.Fatal(err)
	}
	if _, err := store.Compact(ctx, now); err != nil {
		b.Fatal(err)
	}

	queries := make([]AggregateQuery, len(taskIDs))
	for i, tid := range taskIDs {
		queries[i] = AggregateQuery{
			Query:          Query{MetricName: sqliteMergedPingLatencyMetric, EntityID: "node-a", Start: now.Add(-6 * time.Hour), End: now, Tags: map[string]string{"task_id": tid}, Order: OrderAsc},
			Aggregation:    AggAvg,
			Interval:       15 * time.Minute,
			PreserveSeries: true,
		}
	}

	b.Run("SinglePassCombined", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, _, err := store.PingSeriesSummaryWithDistributionsBatch(ctx, queries, now); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("TwoPassSeparate", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := store.PingSeriesSummaryBatch(ctx, queries, now); err != nil {
				b.Fatal(err)
			}
			if _, err := store.PingTaskDistributions(ctx, "node-a", now.Add(-6*time.Hour), now, now); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkSQLiteLatestBeforeFastPathVsFullScan(b *testing.B) {
	ctx := context.Background()
	dbPath := filepath.Join(b.TempDir(), "latest-before.db")
	policy := RollupPolicy{
		RawRetention: 15 * time.Minute,
		Tiers:        []RollupTier{{Interval: time.Minute, Retention: 48 * time.Hour}},
	}
	store, err := Open(ctx, SQLite("file:"+filepath.ToSlash(dbPath), WithRollupPolicy(policy)))
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateMetric(ctx, Definition{Name: "cpu.usage", Type: TypeGauge, RetentionDays: 7}); err != nil {
		b.Fatal(err)
	}
	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	var points []Point
	for i := 0; i < 600; i++ {
		points = append(points, Point{
			MetricName: "cpu.usage",
			EntityID:   "node-a",
			Timestamp:  now.Add(-12*time.Hour + time.Duration(i)*time.Minute),
			Value:      float64(20 + i%50),
		})
	}
	if err := store.WriteBatch(ctx, points); err != nil {
		b.Fatal(err)
	}
	// Seal all points into multiple point blocks so LatestBefore must inspect
	// sealed blocks.
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := store.sealSQLiteV4PointsTx(ctx, tx, "cpu.usage", now.UnixNano(), 1000, 0); err != nil {
		_ = tx.Rollback()
		b.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}

	b.Run("OptimizedLatestBefore", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, ok, err := store.LatestBefore(ctx, "cpu.usage", "node-a", now); err != nil || !ok {
				b.Fatalf("LatestBefore failed: ok=%v err=%v", ok, err)
			}
		}
	})

	b.Run("LegacyFullDescQuery", func(b *testing.B) {
		q := Query{MetricName: "cpu.usage", EntityID: "node-a", Start: now.Add(-24 * time.Hour), End: now.Add(-time.Nanosecond), Order: OrderDesc, Limit: 1}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			pts, err := store.Query(ctx, q)
			if err != nil || len(pts) != 1 {
				b.Fatalf("Query failed: len=%d err=%v", len(pts), err)
			}
		}
	})
}
