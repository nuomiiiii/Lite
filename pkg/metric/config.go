package metric

import (
	"crypto/x509"
	"database/sql"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Config describes database, pooling, migration, retention, and rollup settings.
//
// Config 描述 Store 的数据库后端、连接池、迁移、保留和 rollup 配置。
type Config struct {
	// Driver selects the database backend.
	//
	// Driver 选择数据库后端。
	Driver Driver
	// DSN is the database connection string when DB is not supplied.
	//
	// DSN 是未传入 DB 时使用的数据库连接字符串。
	DSN string

	// DB can be supplied by the host app when it owns the connection pool.
	// When DB is set, DSN is ignored and Close leaves the supplied DB open.
	//
	// 当宿主程序自己管理连接池时可以传入 DB；设置 DB 后会忽略 DSN，
	// Close 也不会关闭这个外部传入的连接池。
	DB *sql.DB

	// TablePrefix prefixes every table managed by the store.
	//
	// TablePrefix 是 Store 管理的所有表名前缀。
	TablePrefix string
	// AutoMigrate controls whether Open creates or updates the schema.
	//
	// AutoMigrate 控制 Open 是否创建或更新表结构。
	AutoMigrate bool
	// MaxOpenConns sets the primary pool's maximum open connections.
	//
	// MaxOpenConns 设置主连接池的最大打开连接数。
	MaxOpenConns int
	// MaxIdleConns sets the primary pool's maximum idle connections.
	//
	// MaxIdleConns 设置主连接池的最大空闲连接数。
	MaxIdleConns int
	// ConnMaxLifetime sets the maximum lifetime for pooled connections.
	//
	// ConnMaxLifetime 设置池化连接的最大生命周期。
	ConnMaxLifetime time.Duration
	// ConnectTimeout bounds the initial database ping in Open.
	//
	// ConnectTimeout 限制 Open 中首次 ping 数据库的时间。
	ConnectTimeout time.Duration
	// HeavyReadConcurrency bounds simultaneous historical batch scans for every
	// backend. Zero keeps the compatibility default of one heavy scan at a time.
	HeavyReadConcurrency int
	// SQLite holds SQLite-specific options.
	//
	// SQLite 保存 SQLite 专用选项。
	SQLite SQLiteOptions

	// RollupPolicy configures downsampling tiers and tiered retention. When it
	// defines tiers, Store.Compact materializes them and enforces every
	// retention window. The zero value disables rollups (raw points only).
	//
	// RollupPolicy 配置降采样层级和分层保留时间；定义层级后，
	// Store.Compact 会生成 rollup 并执行保留策略。零值表示禁用 rollup。
	RollupPolicy RollupPolicy

	// MigrationProgress receives best-effort progress snapshots while an
	// automatic schema migration is running. Callbacks must return quickly and
	// must not call back into the Store being opened.
	MigrationProgress MigrationProgressFunc
}

// SQLiteOptions contains SQLite-specific performance and read-concurrency settings.
//
// SQLiteOptions 保存 SQLite 专用的性能和并发读取选项。
type SQLiteOptions struct {
	// PerformanceProfile selects the SQLite synchronous durability preset.
	//
	// PerformanceProfile 选择 SQLite synchronous 持久化预设。
	PerformanceProfile SQLitePerformanceProfile
	// BusyTimeout is applied to SQLite busy_timeout.
	//
	// BusyTimeout 会应用到 SQLite busy_timeout。
	BusyTimeout time.Duration
	// CacheSizeKB sets the SQLite page cache size in KB.
	// Zero lets prepareSQLiteConfig fill a small default (4 MiB).
	//
	// CacheSizeKB 设置 SQLite 页缓存大小，单位为 KB。
	// 零值由 prepareSQLiteConfig 填成较小的默认值（4 MiB）。
	CacheSizeKB int
	// ReadCacheSizeKB sets the page-cache budget for each dedicated read
	// connection. Zero reuses CacheSizeKB for backward compatibility.
	ReadCacheSizeKB int
	// PageSize sets SQLite page_size when positive.
	//
	// PageSize 为正数时设置 SQLite page_size。
	PageSize int
	// TempStoreMemory enables memory-backed temporary storage.
	//
	// TempStoreMemory 启用基于内存的临时存储。
	TempStoreMemory bool
	// MMapSizeBytes sets SQLite mmap_size in bytes. Zero disables mmap so
	// pages live only in the page cache instead of also in a file mapping.
	//
	// MMapSizeBytes 设置 SQLite mmap_size，单位为字节。
	// 零值关闭 mmap，热页只留在页缓存里，避免和映射区重复占 RSS。
	MMapSizeBytes int64
	// WALAutoCheckpoint sets the SQLite WAL auto-checkpoint page count.
	//
	// WALAutoCheckpoint 设置 SQLite WAL 自动 checkpoint 页数。
	WALAutoCheckpoint int
	// JournalSizeLimitBytes caps the WAL file retained after checkpoints.
	//
	// JournalSizeLimitBytes 限制 checkpoint 后保留的 SQLite WAL 文件大小。
	JournalSizeLimitBytes int64
	// ReadPoolSize, when > 0, opens a second read-only connection pool with
	// this many connections for SELECT-style calls. SQLite serializes writes,
	// but WAL lets readers run concurrently, so a read pool lifts read
	// throughput while keeping writes on the single primary connection.
	// 0 (default) means all calls share the single primary pool, preserving
	// the previous single-connection behavior.
	//
	// ReadPoolSize 大于 0 时会为 SELECT 类调用打开独立只读连接池。
	// SQLite 写入会被串行化，但 WAL 允许读取并发执行，因此读池可以在写入仍走
	// 单主连接的同时提升读取吞吐。0（默认值）表示所有调用共享单个主连接池，
	// 保留之前的单连接行为。
	ReadPoolSize int
	// HeavyReadConcurrency bounds decode-heavy historical Series calls. Zero
	// derives the limit from ReadPoolSize and one disables parallel heavy reads.
	HeavyReadConcurrency int
}

// SQLitePerformanceProfile names SQLite durability and performance presets.
//
// SQLitePerformanceProfile 表示 SQLite synchronous 等持久化策略预设。
type SQLitePerformanceProfile string

const (
	// SQLiteProfileDefault uses the package default SQLite profile.
	//
	// SQLiteProfileDefault 使用包默认的 SQLite 配置档。
	SQLiteProfileDefault SQLitePerformanceProfile = ""
	// SQLiteProfileBalanced uses NORMAL synchronous mode.
	//
	// SQLiteProfileBalanced 使用 NORMAL synchronous 模式。
	SQLiteProfileBalanced SQLitePerformanceProfile = "balanced"
	// SQLiteProfilePerformance favors throughput over durability.
	//
	// SQLiteProfilePerformance 优先吞吐而非持久性。
	SQLiteProfilePerformance SQLitePerformanceProfile = "performance"
	// SQLiteProfileDurable favors durability over write throughput.
	//
	// SQLiteProfileDurable 优先持久性而非写入吞吐。
	SQLiteProfileDurable SQLitePerformanceProfile = "durable"
)

// Option mutates a Config value.
//
// Option 是用于修改 Config 的函数式选项。
type Option func(*Config)

// DefaultConfig returns the default configuration for a backend.
//
// DefaultConfig 返回指定后端的默认配置。
func DefaultConfig(driver Driver, dsn string) Config {
	return Config{
		Driver:          driver,
		DSN:             dsn,
		TablePrefix:     "metric_",
		AutoMigrate:     true,
		MaxOpenConns:    25,
		MaxIdleConns:    5,
		ConnMaxLifetime: time.Hour,
		ConnectTimeout:  10 * time.Second,
		SQLite: SQLiteOptions{
			PerformanceProfile:    SQLiteProfileBalanced,
			BusyTimeout:           5 * time.Second,
			CacheSizeKB:           4 * 1024,
			TempStoreMemory:       true,
			MMapSizeBytes:         0,
			WALAutoCheckpoint:     1000,
			JournalSizeLimitBytes: 8 * 1024 * 1024,
		},
	}
}

// Backend builds a generic backend configuration and applies options.
//
// Backend 构造通用后端配置，并应用额外选项。
func Backend(driver Driver, dsn string, opts ...Option) Config {
	cfg := DefaultConfig(driver, dsn)
	applyOptions(&cfg, opts...)
	return cfg
}

// SQLite builds a SQLite backend configuration.
//
// SQLite 构造 SQLite 后端配置。
func SQLite(dsn string, opts ...Option) Config {
	cfg := SQLiteConfig(dsn)
	applyOptions(&cfg, opts...)
	return cfg
}

// SQLiteInDir builds a managed SQLite file configuration rooted at a directory.
//
// SQLiteInDir 构造由 package 管理目录的 SQLite 文件数据库配置。
func SQLiteInDir(dir string, opts ...Option) Config {
	cfg := SQLiteConfig(sqliteFileDSN(filepath.Join(dir, "metrics.db")))
	cfg.MaxOpenConns = 1
	cfg.MaxIdleConns = 1
	applyOptions(&cfg, opts...)
	return cfg
}

// MySQL builds a MySQL backend configuration.
//
// MySQL 构造 MySQL 后端配置。
func MySQL(dsn string, opts ...Option) Config {
	cfg := MySQLConfig(dsn)
	applyOptions(&cfg, opts...)
	return cfg
}

// PostgreSQL builds a PostgreSQL backend configuration.
//
// PostgreSQL 构造 PostgreSQL 后端配置。
func PostgreSQL(dsn string, opts ...Option) Config {
	cfg := PostgreSQLConfig(dsn)
	applyOptions(&cfg, opts...)
	return cfg
}

// SQLiteConfig returns the default SQLite configuration.
//
// SQLiteConfig 返回 SQLite 后端的默认配置。
func SQLiteConfig(dsn string) Config {
	cfg := DefaultConfig(DriverSQLite, dsn)
	if cfg.DSN == "" {
		cfg.DSN = "file:metric?mode=memory&cache=shared"
	}
	// SQLite serializes writes, so a single connection is the safe default and
	// avoids "database is locked" contention. Callers can still override with
	// WithMaxOpenConns/WithMaxIdleConns. Setting it here (rather than inferring
	// it later from the 25/5 defaults) means an explicit WithMaxOpenConns(25)
	// is honored instead of being mistaken for "unset".
	cfg.MaxOpenConns = 1
	cfg.MaxIdleConns = 1
	return cfg
}

// MySQLConfig returns the default MySQL configuration.
//
// MySQLConfig 返回 MySQL 后端的默认配置。
func MySQLConfig(dsn string) Config {
	return DefaultConfig(DriverMySQL, dsn)
}

// PostgreSQLConfig returns the default PostgreSQL configuration.
//
// PostgreSQLConfig 返回 PostgreSQL 后端的默认配置。
func PostgreSQLConfig(dsn string) Config {
	return DefaultConfig(DriverPostgreSQL, dsn)
}

// WithDB sets a caller-owned database connection pool.
//
// WithDB 设置由调用方提供的数据库连接池。
func WithDB(db *sql.DB) Option {
	return func(c *Config) {
		c.DB = db
	}
}

// WithTablePrefix sets the table-name prefix used by metric tables.
//
// WithTablePrefix 设置 metric 私有表的表名前缀。
func WithTablePrefix(prefix string) Option {
	return func(c *Config) {
		c.TablePrefix = prefix
	}
}

// WithAutoMigrate controls whether Open creates the schema automatically.
//
// WithAutoMigrate 控制 Open 时是否自动创建表结构。
func WithAutoMigrate(enabled bool) Option {
	return func(c *Config) {
		c.AutoMigrate = enabled
	}
}

// WithMigrationProgress observes automatic schema migration progress.
func WithMigrationProgress(progress MigrationProgressFunc) Option {
	return func(c *Config) {
		c.MigrationProgress = progress
	}
}

// WithMaxOpenConns sets the maximum number of open database connections.
//
// WithMaxOpenConns 设置底层数据库连接池的最大打开连接数。
func WithMaxOpenConns(n int) Option {
	return func(c *Config) {
		c.MaxOpenConns = n
	}
}

// WithMaxIdleConns sets the maximum number of idle database connections.
//
// WithMaxIdleConns 设置底层数据库连接池的最大空闲连接数。
func WithMaxIdleConns(n int) Option {
	return func(c *Config) {
		c.MaxIdleConns = n
	}
}

// WithConnMaxLifetime sets the maximum lifetime for pooled connections.
//
// WithConnMaxLifetime 设置连接最大复用时间。
func WithConnMaxLifetime(d time.Duration) Option {
	return func(c *Config) {
		c.ConnMaxLifetime = d
	}
}

// WithConnectTimeout sets the timeout used while opening the store.
//
// WithConnectTimeout 设置打开 Store 时 ping 数据库的超时时间。
func WithConnectTimeout(d time.Duration) Option {
	return func(c *Config) {
		c.ConnectTimeout = d
	}
}

// WithSQLiteProfile sets the SQLite durability and performance profile.
//
// WithSQLiteProfile 设置 SQLite 持久化性能预设。
func WithSQLiteProfile(profile SQLitePerformanceProfile) Option {
	return func(c *Config) {
		c.SQLite.PerformanceProfile = profile
	}
}

// WithSQLiteBusyTimeout sets SQLite busy_timeout.
//
// WithSQLiteBusyTimeout 设置 SQLite busy_timeout。
func WithSQLiteBusyTimeout(d time.Duration) Option {
	return func(c *Config) {
		c.SQLite.BusyTimeout = d
	}
}

// WithSQLiteCacheSizeKB sets the SQLite page cache size in KB.
//
// WithSQLiteCacheSizeKB 设置 SQLite 页缓存大小，单位为 KB。
func WithSQLiteCacheSizeKB(kb int) Option {
	return func(c *Config) {
		c.SQLite.CacheSizeKB = kb
	}
}

// WithSQLiteReadCacheSizeKB sets the per-connection cache for the read pool.
func WithSQLiteReadCacheSizeKB(kb int) Option {
	return func(c *Config) {
		c.SQLite.ReadCacheSizeKB = kb
	}
}

// WithSQLiteMMapSize sets SQLite mmap_size.
//
// WithSQLiteMMapSize 设置 SQLite mmap_size。
func WithSQLiteMMapSize(bytes int64) Option {
	return func(c *Config) {
		c.SQLite.MMapSizeBytes = bytes
	}
}

// WithSQLitePageSize sets SQLite page_size.
//
// WithSQLitePageSize 设置 SQLite page_size。
func WithSQLitePageSize(bytes int) Option {
	return func(c *Config) {
		c.SQLite.PageSize = bytes
	}
}

// WithSQLiteTempStoreMemory controls whether SQLite uses memory for temporary storage.
//
// WithSQLiteTempStoreMemory 设置 SQLite 是否使用内存临时存储。
func WithSQLiteTempStoreMemory(enabled bool) Option {
	return func(c *Config) {
		c.SQLite.TempStoreMemory = enabled
	}
}

// WithSQLiteWALAutoCheckpoint sets the SQLite WAL auto-checkpoint page count.
//
// WithSQLiteWALAutoCheckpoint 设置 SQLite WAL 自动 checkpoint 页数。
func WithSQLiteWALAutoCheckpoint(pages int) Option {
	return func(c *Config) {
		c.SQLite.WALAutoCheckpoint = pages
	}
}

// WithSQLiteJournalSizeLimit sets the WAL size retained after checkpoints.
func WithSQLiteJournalSizeLimit(bytes int64) Option {
	return func(c *Config) {
		c.SQLite.JournalSizeLimitBytes = bytes
	}
}

// WithSQLiteReadPool enables a dedicated read-only connection pool of n
// connections for SQLite. Writes stay on the single primary connection
// (SQLite serializes them); reads fan out across the pool, which WAL mode
// allows to run concurrently. Pass n <= 1 to disable (the default).
//
// WithSQLiteReadPool 为 SQLite 启用包含 n 个连接的独立只读连接池。写入仍走
// 单主连接（SQLite 会串行化写入）；读取会分散到该连接池中，WAL 模式允许它们
// 并发执行。传入 n <= 1 会禁用该功能（默认行为）。
func WithSQLiteReadPool(n int) Option {
	return func(c *Config) {
		c.SQLite.ReadPoolSize = n
	}
}

// WithSQLiteHeavyReadConcurrency limits simultaneous historical decodes.
func WithSQLiteHeavyReadConcurrency(n int) Option {
	return func(c *Config) {
		c.SQLite.HeavyReadConcurrency = n
		c.HeavyReadConcurrency = n
	}
}

// WithHeavyReadConcurrency limits simultaneous historical scans on every
// backend. It does not split one scan into per-node goroutines.
func WithHeavyReadConcurrency(n int) Option {
	return func(c *Config) {
		c.HeavyReadConcurrency = n
	}
}

// WithRollupPolicy sets the downsampling/retention ladder. Compact uses it to
// build rollup tiers (each progressively coarser and longer-lived) and to age
// out raw points and expired tiers.
//
// WithRollupPolicy 设置降采样与保留时间阶梯；Compact 会据此构建逐级
// 更粗、保留更久的 rollup，并清理过期原始点和过期层级。
func WithRollupPolicy(p RollupPolicy) Option {
	return func(c *Config) {
		c.RollupPolicy = p
	}
}

// applyOptions applies configuration options in order.
//
// applyOptions 将一组选项依次应用到 Config。
func applyOptions(cfg *Config, opts ...Option) {
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
}

// Validate checks whether the value is well formed.
//
// Validate 检查 Config 的后端、表名前缀、保留时间和 rollup 策略是否合法。
func (c Config) Validate() error {
	switch c.Driver {
	case DriverSQLite, DriverMySQL, DriverPostgreSQL:
	default:
		return fmt.Errorf("%w: unsupported driver %q", ErrInvalidArgument, c.Driver)
	}
	if c.DB == nil && strings.TrimSpace(c.DSN) == "" {
		return fmt.Errorf("%w: dsn is required when db is not supplied", ErrInvalidArgument)
	}
	if c.Driver == DriverMySQL && c.DB == nil {
		if _, err := SanitizeMySQLDSN(c.DSN); err != nil {
			return err
		}
	}
	if c.Driver == DriverPostgreSQL && c.DB == nil {
		if _, err := SanitizePostgreSQLDSN(c.DSN); err != nil {
			return err
		}
	}
	if c.TablePrefix == "" {
		return fmt.Errorf("%w: table prefix cannot be empty", ErrInvalidArgument)
	}
	for _, r := range c.TablePrefix {
		if !(r == '_' || r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z') {
			return fmt.Errorf("%w: table prefix must contain only letters, digits, and underscores", ErrInvalidArgument)
		}
	}
	if c.Driver == DriverSQLite {
		if c.SQLite.WALAutoCheckpoint < 0 {
			return fmt.Errorf("%w: sqlite wal_autocheckpoint must be >= 0", ErrInvalidArgument)
		}
		if c.SQLite.JournalSizeLimitBytes < 0 {
			return fmt.Errorf("%w: sqlite journal_size_limit must be >= 0", ErrInvalidArgument)
		}
	}
	if err := c.RollupPolicy.Validate(); err != nil {
		return err
	}
	return nil
}

// driverName returns the database/sql driver name for the configured backend.
//
// driverName 返回 database/sql 注册使用的驱动名称。
func (c Config) driverName() string {
	switch c.Driver {
	case DriverSQLite:
		return "sqlite3"
	case DriverMySQL:
		return "mysql"
	case DriverPostgreSQL:
		return "pgx"
	default:
		return string(c.Driver)
	}
}

// sqliteFileDSN converts a filesystem path into a SQLite file DSN.
//
// sqliteFileDSN 将文件路径转换为 SQLite file: DSN。
func sqliteFileDSN(path string) string {
	// WAL already lets independent connection caches read concurrently with the
	// single writer. SQLite shared-cache mode adds table-level locks for which
	// busy_timeout is ineffective, causing avoidable SQLITE_LOCKED errors while
	// V4 blocks are sealed.
	return "file:" + filepath.ToSlash(path) + "?mode=rwc&_txlock=immediate"
}

// appendSQLiteDSNParam appends a query parameter to a SQLite DSN.
//
// appendSQLiteDSNParam 向 SQLite DSN 追加查询参数。
func appendSQLiteDSNParam(dsn, key, value string) string {
	if strings.Contains(dsn, "?") {
		return dsn + "&" + url.QueryEscape(key) + "=" + url.QueryEscape(value)
	}
	return dsn + "?" + url.QueryEscape(key) + "=" + url.QueryEscape(value)
}

func setSQLiteDSNParam(dsn, key, value string) string {
	base, rawQuery, found := strings.Cut(dsn, "?")
	if !found {
		return base + "?" + url.QueryEscape(key) + "=" + url.QueryEscape(value)
	}
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return appendSQLiteDSNParam(dsn, key, value)
	}
	query.Set(key, value)
	return base + "?" + query.Encode()
}

// SanitizeMySQLDSN parses a MySQL DSN, rejects AllowAllFiles (LOCAL INFILE),
// non-TCP networks such as unix(...) sockets, and cloud link-local/metadata
// hosts, and forces AllowAllFiles=false and AllowOldPasswords=false via
// FormatDSN().
func SanitizeMySQLDSN(dsn string) (string, error) {
	if _, rawQuery, hasQuery := strings.Cut(dsn, "?"); hasQuery {
		for _, pair := range strings.Split(rawQuery, "&") {
			if pair == "" {
				continue
			}
			rawKey, _, _ := strings.Cut(pair, "=")
			key, err := url.QueryUnescape(rawKey)
			if err != nil {
				key = rawKey
			}
			if strings.EqualFold(strings.TrimSpace(key), "allowAllFiles") {
				return "", fmt.Errorf("%w: mysql allowAllFiles parameter is not permitted", ErrInvalidArgument)
			}
		}
	}
	parsed, err := mysql.ParseDSN(dsn)
	if err != nil {
		return "", fmt.Errorf("%w: invalid mysql dsn: %v", ErrInvalidArgument, err)
	}
	if parsed.AllowAllFiles {
		return "", fmt.Errorf("%w: mysql AllowAllFiles is not permitted", ErrInvalidArgument)
	}
	for key := range parsed.Params {
		if strings.EqualFold(strings.TrimSpace(key), "allowAllFiles") {
			return "", fmt.Errorf("%w: mysql allowAllFiles parameter is not permitted", ErrInvalidArgument)
		}
	}
	switch strings.ToLower(strings.TrimSpace(parsed.Net)) {
	case "", "tcp", "tcp4", "tcp6":
	default:
		return "", fmt.Errorf("%w: mysql network %q is not permitted; only tcp is allowed", ErrInvalidArgument, parsed.Net)
	}
	host := extractHostFromAddr(parsed.Addr)
	if err := validateRemoteMetricHost(host); err != nil {
		return "", err
	}
	parsed.AllowAllFiles = false
	parsed.AllowOldPasswords = false
	return parsed.FormatDSN(), nil
}

// allowedPostgreSQLConnStringKeys is a fail-closed allowlist of safe libpq/pgx
// parameters accepted in user-supplied PostgreSQL DSNs. File-reading and
// Kerberos/GSS keys (passfile, servicefile, service, sslcert, sslkey,
// sslrootcert, sslpassword, sslcrl, sslcrldir, sslkeylogfile, krbsrvname,
// krbspn, gsslib, gssencmode) are intentionally excluded so pgconn rejects them
// before any local filesystem access occurs.
var allowedPostgreSQLConnStringKeys = []string{
	"host",
	"hostaddr",
	"port",
	"user",
	"password",
	"dbname",
	"database",
	"sslmode",
	"ssl",
	"connect_timeout",
	"application_name",
	"fallback_application_name",
	"target_session_attrs",
	"timezone",
	"options",
	"client_encoding",
	"statement_cache_capacity",
	"description_cache_capacity",
	"default_query_exec_mode",
	"search_path",
	"sslnegotiation",
	"ssl_min_protocol_version",
	"ssl_max_protocol_version",
	"sslminprotocolversion",
	"sslmaxprotocolversion",
	"min_protocol_version",
	"max_protocol_version",
	"sslsni",
	"keepalives",
	"keepalives_idle",
	"keepalives_interval",
	"keepalives_count",
	"tcp_user_timeout",
	"channel_binding",
}

var allowedPostgreSQLConnStringKeysWithoutHost = func() []string {
	out := make([]string, 0, len(allowedPostgreSQLConnStringKeys))
	for _, key := range allowedPostgreSQLConnStringKeys {
		if key != "host" {
			out = append(out, key)
		}
	}
	return out
}()

var (
	awsIPv6MetadataAddr   = netip.MustParseAddr("fd00:ec2::254")
	alibabaMetadataAddr   = netip.MustParseAddr("100.100.100.200")
	ipv4ThisNetworkPrefix = netip.MustParsePrefix("0.0.0.0/8")
	nat64WellKnownPrefix  = netip.MustParsePrefix("64:ff9b::/96")
	nat64LocalUsePrefix   = netip.MustParsePrefix("64:ff9b:1::/48")
	siitIPv4TransPrefix   = netip.MustParsePrefix("::ffff:0:0:0/96")
)

// SanitizePostgreSQLDSN validates a PostgreSQL URI or libpq key=value DSN
// using pgx/pgconn's native ConnStringAllowedKeys allowlist before any local
// files are read. It rejects non-lowercase URI schemes, fragments, local
// file/service parameters (allowing only sslrootcert=system), Unix domain
// sockets, and cloud link-local/metadata hosts.
func SanitizePostgreSQLDSN(dsn string) (string, error) {
	trimmed := strings.TrimSpace(dsn)
	if _, err := parsePostgreSQLConfig(trimmed); err != nil {
		return "", err
	}
	return trimmed, nil
}

func parsePostgreSQLConfig(dsn string) (*pgx.ConnConfig, error) {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: postgresql dsn cannot be empty", ErrInvalidArgument)
	}
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if b == 0 || b == 0x7f || (b < 0x20 && b != '\t' && b != '\n' && b != '\r') {
			return nil, fmt.Errorf("%w: invalid control character in postgresql dsn", ErrInvalidArgument)
		}
	}

	isURI := strings.HasPrefix(trimmed, "postgres://") || strings.HasPrefix(trimmed, "postgresql://")
	if !isURI {
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
			return nil, fmt.Errorf("%w: postgresql URI scheme must be lowercase", ErrInvalidArgument)
		}
	}
	if isURI && strings.ContainsRune(trimmed, '#') {
		return nil, fmt.Errorf("%w: URI fragment is not permitted in postgresql dsn", ErrInvalidArgument)
	}

	opts := pgx.ParseConfigOptions{
		ParseConfigOptions: pgconn.ParseConfigOptions{
			ConnStringAllowedKeys: allowedPostgreSQLConnStringKeys,
		},
	}

	parseTarget := trimmed
	useSystemRootCert := false
	parsed, err := pgx.ParseConfigWithOptions(trimmed, opts)
	if err != nil {
		if !strings.Contains(err.Error(), `connection string key "sslrootcert" is not in ConnStringAllowedKeys`) {
			return nil, fmt.Errorf("%w: invalid postgresql dsn: %v", ErrInvalidArgument, err)
		}
		stripped, foundSystem, stripErr := stripPostgreSQLSystemRootCert(trimmed, isURI)
		if stripErr != nil {
			return nil, stripErr
		}
		if !foundSystem {
			return nil, fmt.Errorf("%w: postgresql parameter \"sslrootcert\" only permits \"system\"", ErrInvalidArgument)
		}
		// Re-parse without "sslrootcert" in ConnStringAllowedKeys so pgconn
		// itself verifies no disallowed key or secondary sslrootcert survived.
		if _, err := pgx.ParseConfigWithOptions(stripped, opts); err != nil {
			return nil, fmt.Errorf("%w: invalid postgresql dsn: %v", ErrInvalidArgument, err)
		}
		parsed, err = pgx.ParseConfigWithOptions(appendPostgreSQLSSLModeVerifyFull(stripped, isURI), opts)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid postgresql dsn: %v", ErrInvalidArgument, err)
		}
		parseTarget = stripped
		useSystemRootCert = true
	}

	noHostOpts := pgconn.ParseConfigOptions{
		ConnStringAllowedKeys: allowedPostgreSQLConnStringKeysWithoutHost,
	}
	if _, noHostErr := pgconn.ParseConfigWithOptions(parseTarget, noHostOpts); noHostErr == nil {
		return nil, fmt.Errorf("%w: postgresql dsn must specify a tcp host; unix sockets are not permitted", ErrInvalidArgument)
	}

	if err := validatePostgreSQLHost(parsed.Host); err != nil {
		return nil, err
	}
	for _, fb := range parsed.Fallbacks {
		if fb == nil {
			continue
		}
		if err := validatePostgreSQLHost(fb.Host); err != nil {
			return nil, err
		}
	}
	if hostaddr, ok := parsed.RuntimeParams["hostaddr"]; ok {
		for _, item := range strings.Split(hostaddr, ",") {
			if err := validatePostgreSQLHost(item); err != nil {
				return nil, err
			}
		}
	}

	if useSystemRootCert {
		if parsed.TLSConfig == nil || parsed.TLSConfig.InsecureSkipVerify {
			return nil, fmt.Errorf("%w: sslrootcert=system requires verified TLS configuration", ErrInvalidArgument)
		}
		roots, err := x509.SystemCertPool()
		if err != nil {
			return nil, fmt.Errorf("%w: unable to load system certificate pool: %v", ErrInvalidArgument, err)
		}
		parsed.TLSConfig.RootCAs = roots
		for _, fb := range parsed.Fallbacks {
			if fb == nil {
				continue
			}
			if fb.TLSConfig == nil || fb.TLSConfig.InsecureSkipVerify {
				return nil, fmt.Errorf("%w: sslrootcert=system requires verified TLS configuration on all fallback hosts", ErrInvalidArgument)
			}
			fb.TLSConfig.RootCAs = roots
		}
	}

	return parsed, nil
}

// pgURIQueryOffset returns the byte index of the '?' starting the URI query
// string using the same authority/path boundary rules as pgx/v5 v5.14+'s
// libpq-compatible parseURLSettings (pgconn/parse_url.go): only '/' stops the
// scan for a '@' userinfo terminator, so a literal '?' inside userinfo is not
// mistaken for the query delimiter, and '?' inside bracketed IPv6 hosts is
// skipped until ']'.
func pgURIQueryOffset(dsn string) int {
	idx := strings.Index(dsn, "://")
	if idx < 0 {
		return -1
	}
	rest := dsn[idx+3:]
	if i := strings.IndexAny(rest, "@/"); i >= 0 && rest[i] == '@' {
		rest = rest[i+1:]
	}
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case '[':
			end := strings.IndexByte(rest[i:], ']')
			if end < 0 {
				return -1
			}
			i += end
		case '/':
			if q := strings.IndexByte(rest[i+1:], '?'); q >= 0 {
				return len(dsn) - len(rest) + i + 1 + q
			}
			return -1
		case '?':
			return len(dsn) - len(rest) + i
		}
	}
	return -1
}

func hasTrailingEmptyKeywordValue(dsn string) bool {
	const asciiWS = " \t\n\r\v\f"
	s := strings.TrimLeft(dsn, asciiWS)
	for len(s) > 0 {
		eqIdx := strings.IndexByte(s, '=')
		if eqIdx < 0 {
			return false
		}
		s = strings.TrimLeft(s[eqIdx+1:], asciiWS)
		if len(s) == 0 {
			return true
		}
		if s[0] == '\'' {
			s = s[1:]
			end := 0
			for ; end < len(s) && s[end] != '\''; end++ {
				if s[end] == '\\' && end+1 < len(s) {
					end++
				}
			}
			if end >= len(s) {
				return false
			}
			s = strings.TrimLeft(s[end+1:], asciiWS)
		} else {
			end := 0
			for ; end < len(s) && !strings.ContainsRune(asciiWS, rune(s[end])); end++ {
				if s[end] == '\\' && end+1 < len(s) {
					end++
				}
			}
			s = strings.TrimLeft(s[end:], asciiWS)
		}
	}
	return false
}

func appendPostgreSQLSSLModeVerifyFull(dsn string, isURI bool) string {
	if isURI {
		if pgURIQueryOffset(dsn) >= 0 {
			return dsn + "&sslmode=verify-full"
		}
		return dsn + "?sslmode=verify-full"
	}
	if hasTrailingEmptyKeywordValue(dsn) {
		return dsn + "'' sslmode=verify-full"
	}
	return dsn + " sslmode=verify-full"
}

// stripPostgreSQLSystemRootCert removes only exact sslrootcert=system entries
// so the remaining DSN can be re-validated by pgconn with "sslrootcert"
// excluded from ConnStringAllowedKeys. Any non-"system" value is rejected.
func stripPostgreSQLSystemRootCert(dsn string, isURI bool) (string, bool, error) {
	if isURI {
		qStart := pgURIQueryOffset(dsn)
		if qStart < 0 {
			return "", false, nil
		}
		prefix := dsn[:qStart]
		pairs := strings.Split(dsn[qStart+1:], "&")
		kept := make([]string, 0, len(pairs))
		found := false
		for _, pair := range pairs {
			rawKey, rawVal, ok := strings.Cut(pair, "=")
			if !ok {
				return "", false, fmt.Errorf("%w: invalid postgresql URI query parameter", ErrInvalidArgument)
			}
			key, err := url.PathUnescape(strings.Trim(rawKey, " "))
			if err != nil {
				return "", false, fmt.Errorf("%w: invalid postgresql URI query key", ErrInvalidArgument)
			}
			val, err := url.PathUnescape(strings.Trim(rawVal, " "))
			if err != nil {
				return "", false, fmt.Errorf("%w: invalid postgresql URI query value", ErrInvalidArgument)
			}
			if key == "sslrootcert" {
				if val != "system" {
					return "", false, fmt.Errorf("%w: postgresql parameter \"sslrootcert\" only permits \"system\"", ErrInvalidArgument)
				}
				found = true
				continue
			}
			kept = append(kept, pair)
		}
		if !found {
			return "", false, nil
		}
		rebuilt := prefix
		if len(kept) > 0 {
			rebuilt += "?" + strings.Join(kept, "&")
		}
		afterQ := pgURIQueryOffset(rebuilt)
		if (len(kept) == 0 && afterQ != -1) || (len(kept) > 0 && afterQ != len(prefix)) {
			return "", false, fmt.Errorf("%w: invalid postgresql URI syntax", ErrInvalidArgument)
		}
		return rebuilt, true, nil
	}

	const asciiWS = " \t\n\r\v\f"
	var out strings.Builder
	n, last, found := len(dsn), 0, false
	s := strings.TrimLeft(dsn, asciiWS)
	for len(s) > 0 {
		start := n - len(s)
		eqIdx := strings.IndexByte(s, '=')
		if eqIdx < 0 {
			return "", false, fmt.Errorf("%w: invalid postgresql key=value dsn", ErrInvalidArgument)
		}
		key := strings.Trim(s[:eqIdx], asciiWS)
		s = strings.TrimLeft(s[eqIdx+1:], asciiWS)
		var valBuf strings.Builder
		if len(s) > 0 && s[0] == '\'' {
			s = s[1:]
			end := 0
			for ; end < len(s) && s[end] != '\''; end++ {
				if s[end] == '\\' && end+1 < len(s) {
					end++
				}
				valBuf.WriteByte(s[end])
			}
			if end >= len(s) {
				return "", false, fmt.Errorf("%w: unterminated quoted value in postgresql dsn", ErrInvalidArgument)
			}
			s = strings.TrimLeft(s[end+1:], asciiWS)
		} else {
			end := 0
			for ; end < len(s) && !strings.ContainsRune(asciiWS, rune(s[end])); end++ {
				if s[end] == '\\' {
					if end+1 == len(s) {
						return "", false, fmt.Errorf("%w: trailing backslash in postgresql dsn", ErrInvalidArgument)
					}
					end++
				}
				valBuf.WriteByte(s[end])
			}
			s = strings.TrimLeft(s[end:], asciiWS)
		}
		if key == "sslrootcert" {
			if valBuf.String() != "system" {
				return "", false, fmt.Errorf("%w: postgresql parameter \"sslrootcert\" only permits \"system\"", ErrInvalidArgument)
			}
			out.WriteString(dsn[last:start])
			last = n - len(s)
			found = true
		}
	}
	if !found {
		return "", false, nil
	}
	out.WriteString(dsn[last:])
	rebuilt := strings.TrimLeft(out.String(), asciiWS)
	if strings.HasPrefix(rebuilt, "postgres://") || strings.HasPrefix(rebuilt, "postgresql://") {
		return "", false, fmt.Errorf("%w: invalid postgresql dsn syntax", ErrInvalidArgument)
	}
	return rebuilt, true, nil
}

func extractHostFromAddr(addr string) string {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(trimmed); err == nil {
		return host
	}
	return strings.Trim(trimmed, "[]")
}

func isBlockedMetricIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	unmapped := addr.WithZone("").Unmap()
	if unmapped.IsUnspecified() || unmapped.IsMulticast() ||
		unmapped.IsLinkLocalUnicast() || unmapped.IsLinkLocalMulticast() {
		return true
	}
	if unmapped.Is4() {
		if ipv4ThisNetworkPrefix.Contains(unmapped) {
			return true
		}
		return unmapped == alibabaMetadataAddr
	}
	if nat64LocalUsePrefix.Contains(unmapped) {
		return true
	}
	if nat64WellKnownPrefix.Contains(unmapped) || siitIPv4TransPrefix.Contains(unmapped) {
		b := unmapped.As16()
		embedded := netip.AddrFrom4([4]byte(b[12:16]))
		return isBlockedMetricIP(embedded)
	}
	return unmapped == awsIPv6MetadataAddr
}

func isNonCanonicalNumericIPv4(host string) bool {
	trimmed := strings.TrimSuffix(strings.TrimSpace(host), ".")
	if trimmed == "" {
		return false
	}
	parts := strings.Split(trimmed, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return false
	}
	for _, part := range parts {
		if !isCIntegerLiteral(part) {
			return false
		}
	}
	return true
}

func isCIntegerLiteral(s string) bool {
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		if len(s) <= 2 {
			return false
		}
		for i := 2; i < len(s); i++ {
			c := s[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func validatePostgreSQLHost(rawHost string) error {
	host := strings.TrimSpace(rawHost)
	if host == "" {
		return fmt.Errorf("%w: postgresql dsn must specify a tcp host; unix sockets are not permitted", ErrInvalidArgument)
	}
	if strings.HasPrefix(host, "/") || strings.HasPrefix(host, "@") || strings.ContainsAny(host, `/\`) {
		return fmt.Errorf("%w: postgresql unix socket host %q is not permitted", ErrInvalidArgument, host)
	}
	return validateRemoteMetricHost(host)
}

func validateRemoteMetricHost(rawHost string) error {
	host := strings.Trim(strings.TrimSpace(rawHost), "[]")
	if host == "" {
		return nil
	}
	if strings.HasPrefix(host, "/") || strings.HasPrefix(host, "@") || strings.ContainsAny(host, `/\`) {
		return fmt.Errorf("%w: unix socket host %q is not permitted", ErrInvalidArgument, host)
	}
	lowerHost := strings.TrimSuffix(strings.ToLower(host), ".")
	if lowerHost == "metadata.google.internal" ||
		strings.HasSuffix(lowerHost, ".metadata.google.internal") ||
		lowerHost == "metadata.goog" ||
		strings.HasSuffix(lowerHost, ".metadata.goog") {
		return fmt.Errorf("%w: cloud metadata host %q is not permitted", ErrInvalidArgument, host)
	}
	addrStr := host
	if unescaped, err := url.PathUnescape(addrStr); err == nil {
		addrStr = unescaped
	}
	if addr, err := netip.ParseAddr(addrStr); err == nil {
		if isBlockedMetricIP(addr) {
			return fmt.Errorf("%w: link-local or cloud metadata IP %q is not permitted", ErrInvalidArgument, host)
		}
		return nil
	}
	if base, _, hasZone := strings.Cut(addrStr, "%"); hasZone {
		if addr, err := netip.ParseAddr(base); err == nil {
			if isBlockedMetricIP(addr) {
				return fmt.Errorf("%w: link-local or cloud metadata IP %q is not permitted", ErrInvalidArgument, host)
			}
			return nil
		}
	}
	if isNonCanonicalNumericIPv4(lowerHost) {
		return fmt.Errorf("%w: non-canonical numeric IPv4 host %q is not permitted", ErrInvalidArgument, host)
	}
	return nil
}
