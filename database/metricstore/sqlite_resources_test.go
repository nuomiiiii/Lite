package metricstore

import "testing"

func TestSQLiteResourceProfilesBoundMemoryAndConcurrency(t *testing.T) {
	tests := []struct {
		name         string
		memory       int64
		cpus         int
		writerKB     int
		readerKB     int
		readers      int
		concurrent   int
		mmap         int64
		walAutoCkpt  int
		journalLimit int64
		maxTotalKB   int
	}{
		{"256-mib-one-cpu", 256 * mib, 1, 1 * 1024, 1 * 1024, 1, 1, 0, 512, 4 * mib, 2 * 1024},
		{"just-over-256-mib", 256*mib + 1, 1, 2 * 1024, 1 * 1024, 1, 1, 0, 1000, 8 * mib, 3 * 1024},
		{"256-mib-many-cpu", 256 * mib, 8, 1 * 1024, 1 * 1024, 1, 1, 0, 512, 4 * mib, 2 * 1024},
		{"small-many-cpu", 512 * mib, 8, 2 * 1024, 1 * 1024, 1, 1, 0, 1000, 8 * mib, 3 * 1024},
		{"one-gib-many-cpu", gib, 8, 4 * 1024, 2 * 1024, 2, 2, 0, 1500, 12 * mib, 8 * 1024},
		{"two-gib-one-cpu", 2 * gib, 1, 4 * 1024, 2 * 1024, 1, 1, 0, 1500, 12 * mib, 6 * 1024},
		{"large-many-cpu", 8 * gib, 16, 8 * 1024, 4 * 1024, 2, 2, 0, 2000, 16 * mib, 16 * 1024},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := sqliteResourceProfileFor(test.memory, test.cpus)
			if got.WriterCacheKB != test.writerKB || got.ReaderCacheKB != test.readerKB ||
				got.ReadPoolSize != test.readers || got.HeavyReadConcurrent != test.concurrent ||
				got.MMapBytes != test.mmap || got.WALAutoCheckpoint != test.walAutoCkpt ||
				got.JournalSizeLimitBytes != test.journalLimit {
				t.Fatalf("profile = %#v", got)
			}
			totalCacheKB := got.WriterCacheKB + got.ReaderCacheKB*got.ReadPoolSize
			if totalCacheKB > test.maxTotalKB {
				t.Fatalf("sqlite cache budget = %d KiB, want <= %d KiB", totalCacheKB, test.maxTotalKB)
			}
			if totalCacheKB > 16*1024 {
				t.Fatalf("sqlite cache budget = %d KiB, want <= 16 MiB", totalCacheKB)
			}
		})
	}
}
