package metric

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"
)

// MaintenanceAction identifies the backend-specific operation used to reclaim
// physical database space.
//
// MaintenanceAction 表示回收数据库物理空间时使用的后端专用操作。
type MaintenanceAction string

const (
	// MaintenanceVacuum is SQLite's VACUUM operation.
	MaintenanceVacuum MaintenanceAction = "vacuum"
	// MaintenanceOptimize is MySQL's OPTIMIZE TABLE operation.
	MaintenanceOptimize MaintenanceAction = "optimize"
	// MaintenanceVacuumFull is PostgreSQL's blocking VACUUM FULL operation.
	MaintenanceVacuumFull MaintenanceAction = "vacuum_full"
)

const (
	sqliteCheckpointSQL = "PRAGMA wal_checkpoint(TRUNCATE)"
	sqliteVacuumSQL     = "VACUUM"
	sqliteOptimizeSQL   = "PRAGMA optimize"
)

// SQLiteFileSizes separates retained database pages from WAL/SHM runtime
// sidecars so callers can present stable data size and transient disk usage.
type SQLiteFileSizes struct {
	Database int64
	WAL      int64
	SHM      int64
}

func (sizes SQLiteFileSizes) Total() int64 {
	return sizes.Database + sizes.WAL + sizes.SHM
}

// Driver returns the Store's configured database backend.
//
// Driver 返回 Store 配置的数据库后端。
func (s *Store) Driver() Driver {
	return s.cfg.Driver
}

// MaintenanceAction returns the physical-space reclamation operation used by
// the Store's backend.
//
// MaintenanceAction 返回当前后端用于回收物理空间的操作。
func (s *Store) MaintenanceAction() MaintenanceAction {
	return maintenanceActionFor(s.cfg.Driver)
}

// StorageSize returns the physical bytes occupied by this Store. SQLite
// includes the main database, WAL, and shared-memory files. Server backends
// include only the definitions, points, and rollups tables managed by Store.
//
// StorageSize 返回当前 Store 占用的物理字节数。SQLite 会统计主数据库、WAL
// 和共享内存文件；服务端数据库只统计 Store 管理的 definitions、points 和
// rollups 三张表。
func (s *Store) StorageSize(ctx context.Context) (int64, error) {
	s.maintenanceMu.RLock()
	defer s.maintenanceMu.RUnlock()

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.db == nil {
		return 0, ErrClosed
	}

	if s.cfg.Driver == DriverSQLite {
		files, err := s.sqliteFileSizes(ctx)
		return files.Total(), err
	}

	query, args, err := managedStorageSizeQuery(s.cfg.Driver, s.tables)
	if err != nil {
		return 0, err
	}
	var size int64
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&size); err != nil {
		return 0, fmt.Errorf("metric: query %s storage size: %w", s.cfg.Driver, err)
	}
	return size, nil
}

// SQLiteFiles returns the local SQLite database and sidecar sizes. It is only
// available for SQLite stores; in-memory databases return zero-valued files.
func (s *Store) SQLiteFiles(ctx context.Context) (SQLiteFileSizes, error) {
	s.maintenanceMu.RLock()
	defer s.maintenanceMu.RUnlock()

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.db == nil {
		return SQLiteFileSizes{}, ErrClosed
	}
	if s.cfg.Driver != DriverSQLite {
		return SQLiteFileSizes{}, fmt.Errorf("%w: storage files are only available for SQLite", ErrInvalidArgument)
	}
	return s.sqliteFileSizes(ctx)
}

// drainSQLiteReadPool drops idle read-pool connections and waits briefly for
// any in-flight s.readDB queries to finish while the caller holds s.mu.Lock()
// (so no new queries can enter via ensureOpen). The returned cleanup restores
// the configured idle pool size.
func (s *Store) drainSQLiteReadPool(ctx context.Context) func() {
	if s.readDB == nil {
		return func() {}
	}
	s.readDB.SetMaxIdleConns(0)
	deadline := time.Now().Add(5 * time.Second)
	for s.readDB.Stats().InUse > 0 && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			goto done
		case <-time.After(10 * time.Millisecond):
		}
	}
done:
	restoreIdle := s.cfg.SQLite.ReadPoolSize
	return func() {
		s.readDB.SetMaxIdleConns(restoreIdle)
	}
}

// CheckpointWAL copies committed SQLite WAL pages into the main database and
// truncates the sidecar without rewriting the database. Other backends have no
// local WAL sidecar, so this is a no-op for them.
func (s *Store) CheckpointWAL(ctx context.Context) error {
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return ErrClosed
	}
	if s.cfg.Driver != DriverSQLite {
		return nil
	}
	defer s.drainSQLiteReadPool(ctx)()
	return sqliteCheckpoint(ctx, s.db)
}

// ReclaimSpace performs the backend-specific blocking operation that returns
// unused database pages to the filesystem. It serializes against other
// maintenance calls and keeps Close from closing the pool mid-operation.
//
// ReclaimSpace 执行后端专用的阻塞式空间回收操作。该方法会与其他维护调用
// 串行执行，并阻止 Close 在操作过程中关闭连接池。
func (s *Store) ReclaimSpace(ctx context.Context) error {
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()

	s.mu.RLock()
	if s.closed || s.db == nil {
		s.mu.RUnlock()
		return ErrClosed
	}
	if _, err := s.cleanupOrphanedMetricData(ctx); err != nil {
		s.mu.RUnlock()
		return err
	}
	if s.sqliteStorageV4 {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			s.mu.RUnlock()
			return fmt.Errorf("metric: begin SQLite V4 reclaim seal: %w", err)
		}
		if _, err := s.sealSQLiteV4PointsTx(ctx, tx, "", math.MaxInt64, 0, 0); err != nil {
			_ = tx.Rollback()
			s.mu.RUnlock()
			return fmt.Errorf("metric: seal SQLite V4 points before reclaim: %w", err)
		}
		if _, err := s.sealAllSQLiteV4RollupsTx(ctx, tx, 0, 0); err != nil {
			_ = tx.Rollback()
			s.mu.RUnlock()
			return fmt.Errorf("metric: seal SQLite V4 rollups before reclaim: %w", err)
		}
		if err := tx.Commit(); err != nil {
			s.mu.RUnlock()
			return fmt.Errorf("metric: commit SQLite V4 reclaim seal: %w", err)
		}
	}

	switch s.cfg.Driver {
	case DriverSQLite:
		// Upgrade from RLock to exclusive Lock and drain the read-only pool so
		// no concurrent WAL read-marks block wal_checkpoint(TRUNCATE) or VACUUM
		// with SQLITE_BUSY.
		s.mu.RUnlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed || s.db == nil {
			return ErrClosed
		}
		defer s.drainSQLiteReadPool(ctx)()
		if err := sqliteCheckpoint(ctx, s.db); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, sqliteVacuumSQL); err != nil {
			return fmt.Errorf("metric: vacuum sqlite database: %w", err)
		}
		// VACUUM and optimize can populate the WAL. Checkpoint around optimize so
		// the reported physical size reflects the completed reclamation.
		if err := sqliteCheckpoint(ctx, s.db); err != nil {
			return err
		}
		if err := optimizeSQLite(ctx, s.db); err != nil {
			return err
		}
		return sqliteCheckpoint(ctx, s.db)
	case DriverMySQL:
		defer s.mu.RUnlock()
		query, err := managedReclaimQuery(s.cfg.Driver, s.tables)
		if err != nil {
			return err
		}
		return s.optimizeMySQLTables(ctx, query)
	case DriverPostgreSQL:
		defer s.mu.RUnlock()
		query, err := managedReclaimQuery(s.cfg.Driver, s.tables)
		if err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("metric: vacuum PostgreSQL metric tables: %w", err)
		}
		return nil
	default:
		s.mu.RUnlock()
		return fmt.Errorf("%w: unsupported driver %q", ErrInvalidArgument, s.cfg.Driver)
	}
}

// cleanupOrphanedMetricData removes rows whose metric definition no longer
// exists. It runs immediately before an explicit space-reclaim operation so
// the physical rewrite returns the freed pages to the filesystem in the same
// maintenance window.
func (s *Store) cleanupOrphanedMetricData(ctx context.Context) (int64, error) {
	if s.sqliteStorageV4 {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return 0, err
		}
		defer func() { _ = tx.Rollback() }()
		rows, err := tx.QueryContext(ctx, fmt.Sprintf(
			`SELECT DISTINCT s.metric_name FROM %s s
			 WHERE NOT EXISTS (SELECT 1 FROM %s d WHERE d.name = s.metric_name)`,
			s.tables.series, s.tables.definitions,
		))
		if err != nil {
			return 0, err
		}
		var orphanMetrics []string
		for rows.Next() {
			var metricName string
			if err := rows.Scan(&metricName); err != nil {
				_ = rows.Close()
				return 0, err
			}
			orphanMetrics = append(orphanMetrics, metricName)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if err := rows.Close(); err != nil {
			return 0, err
		}
		var deleted int64
		for _, metricName := range orphanMetrics {
			count, err := s.deleteSQLiteV4PointsTx(ctx, tx, Query{MetricName: metricName}, nil)
			if err != nil {
				return deleted, err
			}
			deleted += count
			count, err = s.deleteSQLiteV4RollupsTx(ctx, tx, Query{MetricName: metricName}, nil, nil)
			if err != nil {
				return deleted, err
			}
			deleted += count
		}
		for _, table := range []string{s.tables.watermarks} {
			where := fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM %s WHERE %s.name = %s.metric_name)`,
				s.tables.definitions, s.tables.definitions, table)
			count, err := s.deleteRows(ctx, tx, table, where)
			if err != nil {
				return deleted, fmt.Errorf("metric: delete orphaned rows from %s: %w", table, err)
			}
			deleted += count
		}
		if err := s.pruneUnusedSQLiteSeries(ctx, tx); err != nil {
			return deleted, fmt.Errorf("metric: delete orphaned SQLite series: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return deleted, err
		}
		return deleted, nil
	}
	var deleted int64
	for _, table := range []string{s.tables.points, s.tables.rollups, s.tables.watermarks} {
		if table == "" {
			continue
		}
		where := fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM %s WHERE %s.name = %s.metric_name)`,
			s.tables.definitions, s.tables.definitions, table)
		count, err := s.deleteRows(ctx, s.db, table, where)
		if err != nil {
			return deleted, fmt.Errorf("metric: delete orphaned rows from %s: %w", table, err)
		}
		deleted += count
	}
	if err := s.pruneUnusedSQLiteSeries(ctx, s.db); err != nil {
		return deleted, fmt.Errorf("metric: delete orphaned SQLite series: %w", err)
	}
	return deleted, nil
}

func (s *Store) sqliteStorageSize(ctx context.Context) (int64, error) {
	files, err := s.sqliteFileSizes(ctx)
	return files.Total(), err
}

func (s *Store) sqliteFileSizes(ctx context.Context) (SQLiteFileSizes, error) {
	rows, err := s.db.QueryContext(ctx, "PRAGMA database_list")
	if err != nil {
		return SQLiteFileSizes{}, fmt.Errorf("metric: list sqlite databases: %w", err)
	}

	var path string
	for rows.Next() {
		var sequence int
		var name, file string
		if err := rows.Scan(&sequence, &name, &file); err != nil {
			_ = rows.Close()
			return SQLiteFileSizes{}, fmt.Errorf("metric: scan sqlite database path: %w", err)
		}
		if name == "main" {
			path = file
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return SQLiteFileSizes{}, fmt.Errorf("metric: list sqlite databases: %w", err)
	}
	if err := rows.Close(); err != nil {
		return SQLiteFileSizes{}, fmt.Errorf("metric: close sqlite database list: %w", err)
	}
	if path == "" {
		// SQLite reports an empty path for in-memory databases.
		return SQLiteFileSizes{}, nil
	}

	var sizes SQLiteFileSizes
	for _, suffix := range []string{"", "-wal", "-shm"} {
		name := path + suffix
		info, err := os.Stat(name)
		switch {
		case err == nil:
			switch suffix {
			case "":
				sizes.Database = info.Size()
			case "-wal":
				sizes.WAL = info.Size()
			case "-shm":
				sizes.SHM = info.Size()
			}
		case errors.Is(err, os.ErrNotExist):
		default:
			return SQLiteFileSizes{}, fmt.Errorf("metric: stat sqlite storage file %q: %w", name, err)
		}
	}
	return sizes, nil
}

func sqliteCheckpoint(ctx context.Context, db *sql.DB) error {
	var busy, logFrames, checkpointedFrames int
	if err := db.QueryRowContext(ctx, sqliteCheckpointSQL).Scan(&busy, &logFrames, &checkpointedFrames); err != nil {
		return fmt.Errorf("metric: checkpoint sqlite WAL: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("metric: checkpoint sqlite WAL: database is busy (%d log frames, %d checkpointed)", logFrames, checkpointedFrames)
	}
	return nil
}

func optimizeSQLite(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, sqliteOptimizeSQL); err != nil {
		return fmt.Errorf("metric: optimize sqlite query planner: %w", err)
	}
	return nil
}

func (s *Store) optimizeMySQLTables(ctx context.Context, query string) error {
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("metric: optimize MySQL metric tables: %w", err)
	}

	var resultErrors []error
	for rows.Next() {
		var table, operation, messageType, message string
		if err := rows.Scan(&table, &operation, &messageType, &message); err != nil {
			_ = rows.Close()
			return fmt.Errorf("metric: scan MySQL optimize result: %w", err)
		}
		if err := mysqlOptimizeResultError(table, messageType, message); err != nil {
			resultErrors = append(resultErrors, err)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("metric: read MySQL optimize results: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("metric: close MySQL optimize results: %w", err)
	}
	return errors.Join(resultErrors...)
}

func mysqlOptimizeResultError(table, messageType, message string) error {
	if !strings.EqualFold(strings.TrimSpace(messageType), "error") {
		return nil
	}
	table = strings.TrimSpace(table)
	if table == "" {
		table = "unknown table"
	}
	message = strings.TrimSpace(message)
	if message == "" {
		message = "unknown error"
	}
	return fmt.Errorf("metric: optimize MySQL table %s: %s", table, message)
}

func maintenanceActionFor(driver Driver) MaintenanceAction {
	switch driver {
	case DriverSQLite:
		return MaintenanceVacuum
	case DriverMySQL:
		return MaintenanceOptimize
	case DriverPostgreSQL:
		return MaintenanceVacuumFull
	default:
		return ""
	}
}

func managedStorageSizeQuery(driver Driver, t tables) (string, []any, error) {
	names := managedTableNames(t)
	d := newDialect(driver)
	placeholders := make([]string, len(names))
	for i := range names {
		placeholders[i] = d.placeholder(i + 1)
	}
	inClause := strings.Join(placeholders, ", ")
	switch driver {
	case DriverMySQL:
		return fmt.Sprintf(`SELECT COALESCE(SUM(DATA_LENGTH + INDEX_LENGTH), 0)
FROM information_schema.TABLES
WHERE TABLE_SCHEMA = DATABASE()
	  AND TABLE_NAME IN (%s)`, inClause), stringsToAny(names), nil
	case DriverPostgreSQL:
		for i := range names {
			names[i] = strings.ToLower(names[i])
		}
		return fmt.Sprintf(`SELECT COALESCE(SUM(pg_total_relation_size(c.oid)), 0)
FROM pg_catalog.pg_class AS c
JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
WHERE n.nspname = current_schema()
	  AND c.relname IN (%s)`, inClause), stringsToAny(names), nil
	default:
		return "", nil, fmt.Errorf("%w: storage-size query is unavailable for driver %q", ErrInvalidArgument, driver)
	}
}

func managedReclaimQuery(driver Driver, t tables) (string, error) {
	names := managedTableNames(t)
	switch driver {
	case DriverSQLite:
		return sqliteVacuumSQL, nil
	case DriverMySQL:
		for i := range names {
			names[i] = quoteMaintenanceIdentifier(driver, names[i])
		}
		return "OPTIMIZE TABLE " + strings.Join(names, ", "), nil
	case DriverPostgreSQL:
		for i := range names {
			names[i] = quoteMaintenanceIdentifier(driver, strings.ToLower(names[i]))
		}
		return "VACUUM (FULL, ANALYZE) " + strings.Join(names, ", "), nil
	default:
		return "", fmt.Errorf("%w: reclaim query is unavailable for driver %q", ErrInvalidArgument, driver)
	}
}

func managedTableNames(t tables) []string {
	names := []string{t.definitions, t.points, t.rollups}
	if t.watermarks != "" {
		names = append(names, t.watermarks)
	}
	return names
}

func quoteMaintenanceIdentifier(driver Driver, identifier string) string {
	if driver == DriverMySQL {
		return "`" + strings.ReplaceAll(identifier, "`", "``") + "`"
	}
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}

func stringsToAny(values []string) []any {
	args := make([]any, len(values))
	for i := range values {
		args[i] = values[i]
	}
	return args
}
