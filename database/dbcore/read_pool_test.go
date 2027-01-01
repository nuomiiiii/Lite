package dbcore

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nuomiiiii/lite/cmd/flags"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestBuildSQLiteReadDSN(t *testing.T) {
	_, ok := buildSQLiteReadDSN(":memory:")
	require.False(t, ok)

	_, ok = buildSQLiteReadDSN("file:test?mode=memory&cache=shared")
	require.False(t, ok)

	_, ok = buildSQLiteReadDSN("file:test?MODE=MEMORY&cache=shared")
	require.False(t, ok)

	filePath := filepath.Join(t.TempDir(), "lite.db")
	dsn, ok := buildSQLiteReadDSN(filePath)
	require.True(t, ok)
	require.Contains(t, dsn, "mode=ro")
	require.Contains(t, dsn, "_query_only=1")
	require.Contains(t, dsn, "_busy_timeout=5000")
	require.Contains(t, dsn, "_cache_size=-")

	uriDSN, ok := buildSQLiteReadDSN("file:" + filepath.ToSlash(filePath) + "?mode=rwc&_foreign_keys=1")
	require.True(t, ok)
	require.Contains(t, uriDSN, "mode=ro")
	require.NotContains(t, uriDSN, "mode=rwc")
	require.Contains(t, uriDSN, "_foreign_keys=1")
}

func TestSQLiteReadPoolSeesWALWritesAndBlocksMutations(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "lite-wal.db")
	writeDB, err := gorm.Open(sqlite.Open(filePath), &gorm.Config{})
	require.NoError(t, err)
	writeSQL, err := writeDB.DB()
	require.NoError(t, err)
	defer writeSQL.Close()

	require.NoError(t, writeDB.Exec("PRAGMA journal_mode=WAL;").Error)
	require.NoError(t, writeDB.Exec("CREATE TABLE wal_items (id INTEGER PRIMARY KEY, val TEXT);").Error)
	require.NoError(t, writeDB.Exec("INSERT INTO wal_items (id, val) VALUES (1, 'initial');").Error)

	readDSN, ok := buildSQLiteReadDSN(filePath)
	require.True(t, ok)
	readDB, err := gorm.Open(sqlite.Open(readDSN), &gorm.Config{})
	require.NoError(t, err)
	readSQL, err := readDB.DB()
	require.NoError(t, err)
	defer readSQL.Close()

	var val string
	require.NoError(t, readDB.Raw("SELECT val FROM wal_items WHERE id = 1").Scan(&val).Error)
	require.Equal(t, "initial", val)

	// New WAL write committed on writer must be immediately visible on read-only pool.
	require.NoError(t, writeDB.Exec("INSERT INTO wal_items (id, val) VALUES (2, 'after-wal');").Error)
	require.NoError(t, readDB.Raw("SELECT val FROM wal_items WHERE id = 2").Scan(&val).Error)
	require.Equal(t, "after-wal", val)

	// Read-only pool must reject writes.
	err = readDB.Exec("INSERT INTO wal_items (id, val) VALUES (3, 'should-fail');").Error
	require.Error(t, err)
}

func TestSQLiteReadPoolAppliesTempStoreMemoryToAllConnections(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "lite-temp-store.db")
	writeDB, err := gorm.Open(sqlite.Open(filePath), &gorm.Config{})
	require.NoError(t, err)
	writeSQL, err := writeDB.DB()
	require.NoError(t, err)
	defer writeSQL.Close()
	require.NoError(t, writeDB.Exec("PRAGMA journal_mode=WAL;").Error)
	require.NoError(t, writeDB.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY);").Error)

	readDSN, ok := buildSQLiteReadDSN(filePath)
	require.True(t, ok)

	ensureSQLiteReadDriver()
	readDB, err := gorm.Open(sqlite.New(sqlite.Config{
		DriverName: sqliteReadDriverName,
		DSN:        readDSN,
	}), &gorm.Config{})
	require.NoError(t, err)
	readSQL, err := readDB.DB()
	require.NoError(t, err)
	defer readSQL.Close()
	readSQL.SetMaxOpenConns(4)
	readSQL.SetMaxIdleConns(4)

	// Hold 3 distinct SQLite connections simultaneously and assert every one
	// received PRAGMA temp_store = MEMORY (2) via the driver ConnectHook.
	ctx := context.Background()
	conns := make([]*sql.Conn, 3)
	for i := range conns {
		conn, connErr := readSQL.Conn(ctx)
		require.NoError(t, connErr)
		conns[i] = conn
		defer conn.Close()
	}
	for i, conn := range conns {
		var tempStore int
		require.NoError(t, conn.QueryRowContext(ctx, "PRAGMA temp_store;").Scan(&tempStore))
		require.Equalf(t, 2, tempStore, "connection %d temp_store should be MEMORY (2)", i)
	}
}

func TestDrainAndCloseSQLiteReadPoolWaitsForActiveReader(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "lite-drain.db")
	writeDB, err := gorm.Open(sqlite.Open(filePath), &gorm.Config{})
	require.NoError(t, err)
	writeSQL, err := writeDB.DB()
	require.NoError(t, err)
	defer writeSQL.Close()
	require.NoError(t, writeDB.Exec("PRAGMA journal_mode=WAL;").Error)

	readDSN, ok := buildSQLiteReadDSN(filePath)
	require.True(t, ok)
	ensureSQLiteReadDriver()
	readDB, err := gorm.Open(sqlite.New(sqlite.Config{
		DriverName: sqliteReadDriverName,
		DSN:        readDSN,
	}), &gorm.Config{})
	require.NoError(t, err)
	readSQL, err := readDB.DB()
	require.NoError(t, err)

	ctx := context.Background()
	conn, err := readSQL.Conn(ctx)
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(40 * time.Millisecond)
		var one int
		_ = conn.QueryRowContext(ctx, "SELECT 1").Scan(&one)
		_ = conn.Close()
	}()

	drainAndCloseSQLiteReadPool(readDB)
	wg.Wait()
	drainAndCloseSQLiteReadPool(nil)
}

func TestPauseSQLiteReadPoolDoesNotReopenAfterClose(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "lite-close-pause.db")
	writeDB, err := gorm.Open(sqlite.Open(filePath), &gorm.Config{})
	require.NoError(t, err)
	writeSQL, err := writeDB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = writeSQL.Close() })
	require.NoError(t, writeDB.Exec("PRAGMA journal_mode=WAL;").Error)

	origDBFile := flags.DatabaseFile
	origDBType := flags.DatabaseType
	origInstance := instance
	origRestore := pendingRestore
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
		instance = origInstance
		pendingRestore = origRestore
		flags.DatabaseFile = origDBFile
		flags.DatabaseType = origDBType
	})

	flags.DatabaseType = flags.DatabaseTypeSQLite
	flags.DatabaseFile = filePath
	instance = nil
	pendingRestore = nil

	initSQLiteReadPool(nil)
	readPoolMu.RLock()
	require.NotNil(t, readInstance)
	require.False(t, readPoolClosed)
	readPoolMu.RUnlock()

	resume := pauseSQLiteReadPool()
	readPoolMu.RLock()
	require.Nil(t, readInstance)
	readPoolMu.RUnlock()

	require.NoError(t, Close())
	readPoolMu.RLock()
	require.True(t, readPoolClosed)
	require.Nil(t, readInstance)
	readPoolMu.RUnlock()

	// Simulating ReclaimSpace's deferred resumeReadPool() running after Close().
	resume()
	readPoolMu.RLock()
	require.Nil(t, readInstance)
	require.True(t, readPoolClosed)
	readPoolMu.RUnlock()

	// Direct openSQLiteReadPool after Close() must also stay closed.
	openSQLiteReadPool(nil)
	readPoolMu.RLock()
	require.Nil(t, readInstance)
	readPoolMu.RUnlock()

	// A fresh initSQLiteReadPool clears readPoolClosed and reopens cleanly.
	initSQLiteReadPool(nil)
	readPoolMu.RLock()
	require.NotNil(t, readInstance)
	require.False(t, readPoolClosed)
	readPoolMu.RUnlock()
	require.NoError(t, Close())
}
