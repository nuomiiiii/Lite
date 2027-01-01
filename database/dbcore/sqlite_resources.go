package dbcore

import "time"

const (
	mib      = int64(1024 * 1024)
	gibibyte = 1024 * mib
)

// EffectiveMemoryBytes returns the host or cgroup memory budget when detectable.
func EffectiveMemoryBytes() int64 {
	return detectEffectiveMemoryBytes()
}

func mainDatabaseCacheSizeKB() int {
	return mainDatabaseCacheSizeKBFor(detectEffectiveMemoryBytes())
}

func mainDatabaseCacheSizeKBFor(memoryBytes int64) int {
	if memoryBytes <= 0 {
		memoryBytes = gibibyte
	}
	// Page cache follows the product floor (256 MiB) and the working set, not
	// spare RAM. lite.db can grow with MCP/audit/sessions, but a 256 MiB box
	// cannot pre-size for a large future file.
	switch {
	case memoryBytes <= 256*mib:
		return 2 * 1024
	case memoryBytes <= 512*mib:
		return 4 * 1024
	case memoryBytes <= 2*gibibyte:
		return 8 * 1024
	default:
		return 12 * 1024
	}
}

type sqliteReadPoolConfig struct {
	MaxOpenConns int
	MaxIdleConns int
	CacheSizeKB  int
	ConnMaxIdle  time.Duration
}

func readDatabasePoolConfig() sqliteReadPoolConfig {
	return readDatabasePoolConfigFor(detectEffectiveMemoryBytes())
}

func readDatabasePoolConfigFor(memoryBytes int64) sqliteReadPoolConfig {
	if memoryBytes <= 0 {
		memoryBytes = gibibyte
	}
	switch {
	case memoryBytes <= 256*mib:
		return sqliteReadPoolConfig{MaxOpenConns: 2, MaxIdleConns: 1, CacheSizeKB: 1024, ConnMaxIdle: 2 * time.Minute}
	case memoryBytes <= 512*mib:
		return sqliteReadPoolConfig{MaxOpenConns: 2, MaxIdleConns: 1, CacheSizeKB: 1536, ConnMaxIdle: 3 * time.Minute}
	case memoryBytes <= 2*gibibyte:
		return sqliteReadPoolConfig{MaxOpenConns: 4, MaxIdleConns: 2, CacheSizeKB: 2048, ConnMaxIdle: 5 * time.Minute}
	default:
		return sqliteReadPoolConfig{MaxOpenConns: 6, MaxIdleConns: 2, CacheSizeKB: 2048, ConnMaxIdle: 5 * time.Minute}
	}
}
