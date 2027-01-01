package dbcore

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/nuomiiiii/lite/cmd/flags"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestSQLiteWriteDriverAppliesPragmasOnEveryConnection(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "lite-rw-pragmas.db")
	dsn := buildSQLiteDSN(filePath)
	ensureSQLiteWriteDriver()

	db, err := gorm.Open(sqlite.New(sqlite.Config{
		DriverName: sqliteWriteDriverName,
		DSN:        dsn,
	}), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer sqlDB.Close()

	// Force connection close & reopen by setting MaxIdleConns(0) between queries.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(0)

	ctx := context.Background()
	for round := 0; round < 2; round++ {
		var tempStore, syncMode, busyTimeout, autoCkpt, cacheSize int
		var journalLimit int64
		require.NoError(t, sqlDB.QueryRowContext(ctx, "PRAGMA temp_store;").Scan(&tempStore))
		require.NoError(t, sqlDB.QueryRowContext(ctx, "PRAGMA synchronous;").Scan(&syncMode))
		require.NoError(t, sqlDB.QueryRowContext(ctx, "PRAGMA busy_timeout;").Scan(&busyTimeout))
		require.NoError(t, sqlDB.QueryRowContext(ctx, "PRAGMA wal_autocheckpoint;").Scan(&autoCkpt))
		require.NoError(t, sqlDB.QueryRowContext(ctx, "PRAGMA journal_size_limit;").Scan(&journalLimit))
		require.NoError(t, sqlDB.QueryRowContext(ctx, "PRAGMA cache_size;").Scan(&cacheSize))

		require.Equal(t, 2, tempStore, "round %d: temp_store must be MEMORY (2)", round)
		require.Equal(t, 1, syncMode, "round %d: synchronous must be NORMAL (1)", round)
		require.Equal(t, 5000, busyTimeout, "round %d: busy_timeout must be 5000", round)
		require.Equal(t, 512, autoCkpt, "round %d: wal_autocheckpoint must be 512", round)
		require.Equal(t, int64(4194304), journalLimit, "round %d: journal_size_limit must be 4 MiB", round)
		require.Equal(t, -mainDatabaseCacheSizeKB(), cacheSize, "round %d: cache_size must match budget", round)
	}
}

func TestMainDBUpgradeIndexesAutoVacuumAndOptimize(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "lite-upgrade.db")

	// Seed a legacy-like SQLite DB with auto_vacuum=0 (NONE) and pre-existing rows
	// lacking the new composite and partial indexes.
	seedDB, err := gorm.Open(sqlite.Open(filePath), &gorm.Config{})
	require.NoError(t, err)
	seedSQL, err := seedDB.DB()
	require.NoError(t, err)
	require.NoError(t, seedDB.Exec("PRAGMA auto_vacuum = NONE;").Error)
	require.NoError(t, seedDB.Exec("PRAGMA journal_mode = WAL;").Error)
	require.NoError(t, seedDB.Exec(`CREATE TABLE clients (
		uuid varchar(36) PRIMARY KEY,
		token varchar(255) NOT NULL UNIQUE,
		name varchar(100),
		price real DEFAULT 0,
		billing_cycle integer DEFAULT 30,
		currency varchar(20) DEFAULT '$',
		created_at datetime,
		updated_at datetime
	)`).Error)
	now := time.Now().UTC()
	require.NoError(t, seedDB.Exec(
		`INSERT INTO clients (uuid, token, name, price, billing_cycle, currency, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"client-upgrade-1", "tok-upgrade-1", "Tokyo-01", 12.5, 30, "USD", now, now,
	).Error)
	require.NoError(t, seedSQL.Close())

	// Open with sqlite3_lite_rw + run AutoMigrate + partial indexes (mirroring doInitialize).
	dsn := buildSQLiteDSN(filePath)
	ensureSQLiteWriteDriver()
	upgraded, err := gorm.Open(sqlite.New(sqlite.Config{
		DriverName: sqliteWriteDriverName,
		DSN:        dsn,
	}), &gorm.Config{SkipDefaultTransaction: true})
	require.NoError(t, err)
	upgradedSQL, err := upgraded.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgradedSQL.Close() })

	require.NoError(t, upgraded.AutoMigrate(
		&models.Client{},
		&models.Session{},
		&models.Task{},
		&models.TaskResult{},
		&models.PingLossNotification{},
		&models.TrafficCalibrationAdjustment{},
		&models.ReturnRouteStatus{},
		&models.ReturnRouteEvent{},
		&models.ReturnRouteReachabilityStatus{},
		&models.BillingPriceVersion{},
		&models.MCPLease{},
		&models.MCPToken{},
		&models.MCPAuthorizationRequest{},
		&models.MCPOperation{},
	))
	require.NoError(t, upgraded.Exec(`
		CREATE INDEX IF NOT EXISTS idx_billing_price_versions_open
		ON billing_price_versions(client)
		WHERE effective_to IS NULL
	`).Error)
	require.NoError(t, upgraded.Exec(`
		CREATE INDEX IF NOT EXISTS idx_billing_price_versions_unbackfilled_fx
		ON billing_price_versions(fx_snapshot_id, id)
		WHERE fx_snapshot_id IS NULL AND price_micros > 0 AND currency_valid = 1
	`).Error)

	// Verify existing row survived untouched.
	var name string
	require.NoError(t, upgraded.Raw(`SELECT name FROM clients WHERE uuid = ?`, "client-upgrade-1").Scan(&name).Error)
	require.Equal(t, "Tokyo-01", name)

	// Verify key newly-added composite & partial indexes exist.
	for _, idxName := range []string{
		"idx_billing_price_versions_open",
		"idx_billing_price_versions_unbackfilled_fx",
		"idx_task_results_task_client",
		"idx_tca_client_cycle_day",
		"idx_tca_day_client",
		"idx_rr_events_kind_time_id",
		"idx_mcp_leases_status_expires",
		"idx_mcp_auth_req_status_expires",
	} {
		var found string
		err := upgraded.Raw(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, idxName).Scan(&found).Error
		require.NoError(t, err)
		require.Equal(t, idxName, found, "expected index %s to exist after upgrade", idxName)
	}

	// Verify reclaimSQLiteSpace transitions an existing auto_vacuum=0 DB to
	// INCREMENTAL (2) while pausing/resuming the read pool cleanly, and
	// optimizeSQLiteDB runs cleanly alongside an active read pool.
	origDBFile := flags.DatabaseFile
	origDBType := flags.DatabaseType
	readPoolMu.Lock()
	origRead := readInstance
	origClosed := readPoolClosed
	origLogCfg := readLogConfig
	readPoolMu.Unlock()
	t.Cleanup(func() {
		readPoolMu.Lock()
		leaked := readInstance
		readInstance = origRead
		readPoolClosed = origClosed
		readLogConfig = origLogCfg
		readPoolMu.Unlock()
		if leaked != nil && leaked != origRead {
			if s, e := leaked.DB(); e == nil {
				_ = s.Close()
			}
		}
		flags.DatabaseFile = origDBFile
		flags.DatabaseType = origDBType
	})

	flags.DatabaseType = flags.DatabaseTypeSQLite
	flags.DatabaseFile = filePath
	initSQLiteReadPool(nil)

	ctx := context.Background()
	resumeReadPool := pauseSQLiteReadPool()
	require.NoError(t, reclaimSQLiteSpace(ctx, upgradedSQL))
	resumeReadPool()

	var autoVacuum int
	require.NoError(t, upgradedSQL.QueryRowContext(ctx, "PRAGMA auto_vacuum;").Scan(&autoVacuum))
	require.Equal(t, 2, autoVacuum, "ReclaimSpace should upgrade existing DB to INCREMENTAL auto_vacuum (2)")

	// Read pool must have resumed after ReclaimSpace and remain functional.
	readPoolMu.RLock()
	ro := readInstance
	readPoolMu.RUnlock()
	require.NotNil(t, ro)
	var roName string
	require.NoError(t, ro.Raw(`SELECT name FROM clients WHERE uuid = ?`, "client-upgrade-1").Scan(&roName).Error)
	require.Equal(t, "Tokyo-01", roName)

	// OptimizeMainDB runs PRAGMA optimize + bounded incremental_vacuum cleanly.
	optimizeSQLiteDB(ctx, upgradedSQL)

	var integrity string
	require.NoError(t, upgradedSQL.QueryRowContext(ctx, "PRAGMA integrity_check;").Scan(&integrity))
	require.Equal(t, "ok", integrity)

	// Close read pool before t.TempDir cleanup removes the SQLite file on Windows.
	drainAndCloseSQLiteReadPool(ro)
	readPoolMu.Lock()
	readInstance = nil
	readPoolMu.Unlock()
}

func TestFreshSQLiteDatabasePersistsIncrementalAutoVacuum(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "lite-fresh-autovacuum.db")
	dsn := buildSQLiteDSN(filePath)
	ensureSQLiteWriteDriver()

	db, err := gorm.Open(sqlite.New(sqlite.Config{
		DriverName: sqliteWriteDriverName,
		DSN:        dsn,
	}), &gorm.Config{SkipDefaultTransaction: true})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer sqlDB.Close()

	// Without VACUUM after WAL initialization on open, auto_vacuum stays 0.
	// Executing PRAGMA auto_vacuum = INCREMENTAL; VACUUM; on the empty DB must
	// persist INCREMENTAL (2) while preserving WAL mode.
	require.NoError(t, db.Exec("PRAGMA auto_vacuum = INCREMENTAL; VACUUM;").Error)

	var autoVacuum int
	var journalMode string
	require.NoError(t, sqlDB.QueryRow("PRAGMA auto_vacuum;").Scan(&autoVacuum))
	require.NoError(t, sqlDB.QueryRow("PRAGMA journal_mode;").Scan(&journalMode))
	require.Equal(t, 2, autoVacuum, "fresh DB must persist INCREMENTAL auto_vacuum (2)")
	require.Equal(t, "wal", journalMode)
}
