package billing

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nuomiiiii/lite/database/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestBillingReadQueriesPerformZeroWritesOnReadOnlyPool(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "billing-ro.db")
	writeDSN := "file:" + filepath.ToSlash(filePath) + "?_journal_mode=WAL&_busy_timeout=5000"
	writeDB, err := gorm.Open(sqlite.Open(writeDSN), &gorm.Config{
		Logger:                 logger.Default.LogMode(logger.Silent),
		SkipDefaultTransaction: true,
	})
	require.NoError(t, err)
	writeSQL, err := writeDB.DB()
	require.NoError(t, err)
	defer writeSQL.Close()

	require.NoError(t, writeDB.AutoMigrate(
		&models.Client{},
		&models.BillingPriceVersion{},
		&models.BillingFXSnapshot{},
		&models.BillingEntry{},
	))
	now := beijingTime(2026, time.September, 10, 12, 0)
	fx := models.BillingFXSnapshot{
		Provider:     "test",
		BaseCurrency: "USD",
		RatesJSON:    `{"USD":"1","CNY":"7.2"}`,
		FetchedAt:    now.Add(-time.Hour),
	}
	require.NoError(t, writeDB.Create(&fx).Error)
	for i := 0; i < 10; i++ {
		exp := now.AddDate(0, 0, 20)
		saveClient(t, writeDB, models.Client{
			Name:         fmt.Sprintf("Node-%02d", i),
			Price:        10 + float64(i),
			BillingCycle: 30,
			Currency:     "USD",
			ExpiredAt:    &exp,
			CreatedAt:    now.AddDate(0, -2, 0),
		})
	}
	require.NoError(t, EnsureInitialPriceVersions(writeDB, now))
	require.NoError(t, BackfillPriceVersionFX(writeDB))
	hasUnbackfilled, err := HasUnbackfilledFX(writeDB)
	require.NoError(t, err)
	assert.False(t, hasUnbackfilled)
	_ = fx

	// Open a strict SQLite read-only connection (mode=ro&_query_only=1). Any
	// accidental write during overview/servers/monthly/yearly/remaining queries
	// will immediately fail with SQLITE_READONLY!
	readDSN := "file:" + filepath.ToSlash(filePath) + "?mode=ro&_query_only=1&_busy_timeout=5000"
	readDB, err := gorm.Open(sqlite.Open(readDSN), &gorm.Config{
		Logger:                 logger.Default.LogMode(logger.Silent),
		SkipDefaultTransaction: true,
	})
	require.NoError(t, err)
	readSQL, err := readDB.DB()
	require.NoError(t, err)
	defer readSQL.Close()

	ctx := context.Background()
	hasUnbackfilled, err = HasUnbackfilledFX(readDB)
	require.NoError(t, err)
	assert.False(t, hasUnbackfilled)

	overview, err := GetOverview(ctx, readDB, "CNY", now)
	require.NoError(t, err)
	assert.Equal(t, "CNY", overview.Currency)
	assert.NotEqual(t, "0.00", overview.Summary.Month.Total)
	assert.Equal(t, 10, overview.Summary.ExpiringWithin30Days)

	servers, err := GetServers(ctx, readDB, ServerQuery{Currency: "CNY", Now: now, Page: 1, PageSize: 20})
	require.NoError(t, err)
	assert.Equal(t, int64(10), servers.Page.Total)

	monthly, err := GetMonthly(ctx, readDB, PeriodQuery{Currency: "CNY", Years: []int{2026}, Now: now, Page: 1, PageSize: 12})
	require.NoError(t, err)
	assert.NotEmpty(t, monthly.Items)

	yearly, err := GetYearly(ctx, readDB, PeriodQuery{Currency: "CNY", Now: now, Page: 1, PageSize: 10})
	require.NoError(t, err)
	assert.NotEmpty(t, yearly.Items)

	remaining, err := RemainingByClient(ctx, readDB, now)
	require.NoError(t, err)
	assert.Len(t, remaining, 10)

	// Confirm zero rows were ever inserted into billing_entries by read queries.
	var entryCount int64
	require.NoError(t, writeDB.Model(&models.BillingEntry{}).Count(&entryCount).Error)
	assert.Equal(t, int64(0), entryCount)
}

func TestBillingReadQueriesZeroWritesEvenWithUnbackfilledFXAndPartialIndex(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "billing-ro-unbackfilled.db")
	writeDSN := "file:" + filepath.ToSlash(filePath) + "?_journal_mode=WAL&_busy_timeout=5000"
	writeDB, err := gorm.Open(sqlite.Open(writeDSN), &gorm.Config{
		Logger:                 logger.Default.LogMode(logger.Silent),
		SkipDefaultTransaction: true,
	})
	require.NoError(t, err)
	writeSQL, err := writeDB.DB()
	require.NoError(t, err)
	defer writeSQL.Close()

	require.NoError(t, writeDB.AutoMigrate(
		&models.Client{},
		&models.BillingPriceVersion{},
		&models.BillingFXSnapshot{},
		&models.BillingEntry{},
	))
	require.NoError(t, writeDB.Exec(`
		CREATE INDEX IF NOT EXISTS idx_billing_price_versions_unbackfilled_fx
		ON billing_price_versions(fx_snapshot_id, id)
		WHERE fx_snapshot_id IS NULL AND price_micros > 0 AND currency_valid = 1
	`).Error)

	// Verify SQLite query planner chooses the covering partial index.
	type planRow struct {
		Detail string `gorm:"column:detail"`
	}
	var plan []planRow
	require.NoError(t, writeDB.Raw(
		`EXPLAIN QUERY PLAN SELECT id FROM billing_price_versions WHERE fx_snapshot_id IS NULL AND price_micros > 0 AND currency_valid = 1 LIMIT 1`,
	).Scan(&plan).Error)
	var details []string
	for _, row := range plan {
		details = append(details, row.Detail)
	}
	assert.Contains(t, strings.Join(details, " | "), "idx_billing_price_versions_unbackfilled_fx")

	// Seed price versions BEFORE any FX snapshot exists so fx_snapshot_id stays NULL.
	now := beijingTime(2026, time.September, 10, 12, 0)
	exp := now.AddDate(0, 0, 20)
	saveClient(t, writeDB, models.Client{
		Name:         "Unbackfilled-01",
		Price:        12.5,
		BillingCycle: 30,
		Currency:     "USD",
		ExpiredAt:    &exp,
		CreatedAt:    now.AddDate(0, -1, 0),
	})
	require.NoError(t, EnsureInitialPriceVersions(writeDB, now))

	// Insert an FX snapshot directly without running BackfillPriceVersionFX.
	require.NoError(t, writeDB.Create(&models.BillingFXSnapshot{
		Provider:     "test",
		BaseCurrency: "USD",
		RatesJSON:    `{"USD":"1","CNY":"7.2"}`,
		FetchedAt:    now.Add(-time.Minute),
	}).Error)

	// Strict read-only SQLite connection must succeed with zero writes (no SQLITE_READONLY).
	readDSN := "file:" + filepath.ToSlash(filePath) + "?mode=ro&_query_only=1&_busy_timeout=5000"
	readDB, err := gorm.Open(sqlite.Open(readDSN), &gorm.Config{
		Logger:                 logger.Default.LogMode(logger.Silent),
		SkipDefaultTransaction: true,
	})
	require.NoError(t, err)
	readSQL, err := readDB.DB()
	require.NoError(t, err)
	defer readSQL.Close()

	ctx := context.Background()
	hasUnbackfilled, err := HasUnbackfilledFX(readDB)
	require.NoError(t, err)
	assert.True(t, hasUnbackfilled)

	_, err = GetOverview(ctx, readDB, "CNY", now)
	require.NoError(t, err)
	_, err = GetServers(ctx, readDB, ServerQuery{Currency: "CNY", Now: now, Page: 1, PageSize: 20})
	require.NoError(t, err)
	_, err = GetMonthly(ctx, readDB, PeriodQuery{Currency: "CNY", Years: []int{2026}, Now: now, Page: 1, PageSize: 12})
	require.NoError(t, err)
	_, err = GetYearly(ctx, readDB, PeriodQuery{Currency: "CNY", Now: now, Page: 1, PageSize: 10})
	require.NoError(t, err)

	// Confirm read queries still left fx_snapshot_id untouched on disk.
	hasUnbackfilled, err = HasUnbackfilledFX(writeDB)
	require.NoError(t, err)
	assert.True(t, hasUnbackfilled)

	// Writable callers retain lazy backfill compatibility.
	_, err = GetOverview(ctx, writeDB, "CNY", now)
	require.NoError(t, err)
	hasUnbackfilled, err = HasUnbackfilledFX(writeDB)
	require.NoError(t, err)
	assert.False(t, hasUnbackfilled)
}

func TestEnsureAccruedThroughBatchedIdempotent(t *testing.T) {
	db := billingTestDB(t)
	now := beijingTime(2026, time.September, 10, 12, 0)
	require.NoError(t, db.Create(&models.BillingFXSnapshot{
		Provider:     "test",
		BaseCurrency: "USD",
		RatesJSON:    `{"USD":"1","CNY":"7.2"}`,
		FetchedAt:    now.Add(-40 * 24 * time.Hour),
	}).Error)
	for i := 0; i < 15; i++ {
		saveClient(t, db, models.Client{
			Name:         fmt.Sprintf("Accrue-%02d", i),
			Price:        30,
			BillingCycle: 30,
			Currency:     "USD",
			CreatedAt:    now.AddDate(0, 0, -30),
		})
	}
	require.NoError(t, EnsureInitialPriceVersions(db, now.AddDate(0, 0, -30)))

	through := BeijingDay(now).AddDate(0, 0, -1)
	require.NoError(t, EnsureAccruedThrough(context.Background(), db, through))
	var firstCount int64
	require.NoError(t, db.Model(&models.BillingEntry{}).Count(&firstCount).Error)
	assert.Equal(t, int64(15*30), firstCount)

	// Second call must be a complete no-op with 0 new rows.
	require.NoError(t, EnsureAccruedThrough(context.Background(), db, through))
	var secondCount int64
	require.NoError(t, db.Model(&models.BillingEntry{}).Count(&secondCount).Error)
	assert.Equal(t, firstCount, secondCount)
}

func BenchmarkBillingOverview50Servers365Days(b *testing.B) {
	filePath := filepath.Join(b.TempDir(), "billing-bench.db")
	db, err := gorm.Open(sqlite.Open("file:"+filepath.ToSlash(filePath)+"?_journal_mode=WAL"), &gorm.Config{
		Logger:                 logger.Default.LogMode(logger.Silent),
		SkipDefaultTransaction: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	sqlDB, _ := db.DB()
	defer sqlDB.Close()
	if err := db.AutoMigrate(
		&models.Client{},
		&models.BillingPriceVersion{},
		&models.BillingFXSnapshot{},
		&models.BillingEntry{},
	); err != nil {
		b.Fatal(err)
	}
	now := beijingTime(2026, time.September, 10, 12, 0)
	fx := models.BillingFXSnapshot{
		Provider:     "test",
		BaseCurrency: "USD",
		RatesJSON:    `{"USD":"1","CNY":"7.2","EUR":"0.92"}`,
		FetchedAt:    now.Add(-400 * 24 * time.Hour),
	}
	if err := db.Create(&fx).Error; err != nil {
		b.Fatal(err)
	}
	start := now.AddDate(-1, 0, 0)
	for i := 0; i < 50; i++ {
		exp := now.AddDate(0, 0, 20)
		client := models.Client{
			UUID:         fmt.Sprintf("bench-client-%03d", i),
			Token:        fmt.Sprintf("bench-token-%03d", i),
			Name:         fmt.Sprintf("Server-%03d", i),
			Price:        15 + float64(i%10),
			BillingCycle: 30,
			Currency:     "USD",
			ExpiredAt:    &exp,
			CreatedAt:    start,
		}
		if err := db.Create(&client).Error; err != nil {
			b.Fatal(err)
		}
	}
	if err := EnsureInitialPriceVersions(db, start); err != nil {
		b.Fatal(err)
	}
	if err := BackfillPriceVersionFX(db); err != nil {
		b.Fatal(err)
	}

	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := GetOverview(ctx, db, "CNY", now); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBillingEnsureAccruedThroughIdempotent50Servers(b *testing.B) {
	filePath := filepath.Join(b.TempDir(), "billing-accrue-bench.db")
	db, err := gorm.Open(sqlite.Open("file:"+filepath.ToSlash(filePath)+"?_journal_mode=WAL"), &gorm.Config{
		Logger:                 logger.Default.LogMode(logger.Silent),
		SkipDefaultTransaction: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	sqlDB, _ := db.DB()
	defer sqlDB.Close()
	if err := db.AutoMigrate(
		&models.Client{},
		&models.BillingPriceVersion{},
		&models.BillingFXSnapshot{},
		&models.BillingEntry{},
	); err != nil {
		b.Fatal(err)
	}
	now := beijingTime(2026, time.September, 10, 12, 0)
	fx := models.BillingFXSnapshot{
		Provider:     "test",
		BaseCurrency: "USD",
		RatesJSON:    `{"USD":"1","CNY":"7.2"}`,
		FetchedAt:    now.Add(-40 * 24 * time.Hour),
	}
	if err := db.Create(&fx).Error; err != nil {
		b.Fatal(err)
	}
	start := now.AddDate(0, 0, -60)
	for i := 0; i < 50; i++ {
		client := models.Client{
			UUID:         fmt.Sprintf("accrue-client-%03d", i),
			Token:        fmt.Sprintf("accrue-token-%03d", i),
			Name:         fmt.Sprintf("Server-%03d", i),
			Price:        20,
			BillingCycle: 30,
			Currency:     "USD",
			CreatedAt:    start,
		}
		if err := db.Create(&client).Error; err != nil {
			b.Fatal(err)
		}
	}
	if err := EnsureInitialPriceVersions(db, start); err != nil {
		b.Fatal(err)
	}
	through := BeijingDay(now).AddDate(0, 0, -1)
	ctx := context.Background()
	if err := EnsureAccruedThrough(ctx, db, through); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := EnsureAccruedThrough(ctx, db, through); err != nil {
			b.Fatal(err)
		}
	}
}
