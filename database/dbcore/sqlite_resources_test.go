package dbcore

import "testing"

func TestMainDatabaseCacheSizeKBBoundsMemory(t *testing.T) {
	tests := []struct {
		name   string
		memory int64
		wantKB int
	}{
		{name: "unknown", memory: 0, wantKB: 8 * 1024},
		{name: "256-mib", memory: 256 * mib, wantKB: 2 * 1024},
		{name: "just-over-256-mib", memory: 256*mib + 1, wantKB: 4 * 1024},
		{name: "below-256-mib", memory: 128 * mib, wantKB: 2 * 1024},
		{name: "half-gibibyte", memory: gibibyte / 2, wantKB: 4 * 1024},
		{name: "one-gibibyte", memory: gibibyte, wantKB: 8 * 1024},
		{name: "two-gibibytes", memory: 2 * gibibyte, wantKB: 8 * 1024},
		{name: "four-gibibytes", memory: 4 * gibibyte, wantKB: 12 * 1024},
		{name: "large", memory: 8 * gibibyte, wantKB: 12 * 1024},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := mainDatabaseCacheSizeKBFor(test.memory); got != test.wantKB {
				t.Fatalf("cache size = %d KiB, want %d KiB", got, test.wantKB)
			}
		})
	}
}

func TestReadDatabasePoolConfigForMemory(t *testing.T) {
	cfg256 := readDatabasePoolConfigFor(256 * mib)
	if cfg256.MaxOpenConns != 2 || cfg256.MaxIdleConns != 1 || cfg256.CacheSizeKB != 1024 {
		t.Fatalf("256 MiB read pool = %+v", cfg256)
	}
	cfg512 := readDatabasePoolConfigFor(512 * mib)
	if cfg512.MaxOpenConns != 2 || cfg512.MaxIdleConns != 1 || cfg512.CacheSizeKB != 1536 {
		t.Fatalf("512 MiB read pool = %+v", cfg512)
	}
	cfg4G := readDatabasePoolConfigFor(4 * gibibyte)
	if cfg4G.MaxOpenConns != 6 || cfg4G.MaxIdleConns != 2 || cfg4G.CacheSizeKB != 2048 {
		t.Fatalf("4 GiB read pool = %+v", cfg4G)
	}
}
