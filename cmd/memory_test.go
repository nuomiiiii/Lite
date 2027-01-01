package cmd

import (
	"testing"
	"time"
)

func TestPickServerGCPercent(t *testing.T) {
	tests := []struct {
		name   string
		mem    int64
		wantGC int
		wantOK bool
	}{
		{"unknown", 0, 0, false},
		{"256m", 256 * mib, 50, true},
		{"512m", 512 * mib, 50, true},
		{"1g", gib, 70, true},
		{"2g", 2 * gib, 80, true},
		{"4g", 4 * gib, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := pickServerGCPercent(tt.mem)
			if ok != tt.wantOK || got != tt.wantGC {
				t.Fatalf("pickServerGCPercent(%d) = (%d, %v), want (%d, %v)", tt.mem, got, ok, tt.wantGC, tt.wantOK)
			}
		})
	}
}

func TestPickServerMemoryLimit(t *testing.T) {
	if limit, ok := pickServerMemoryLimit(256 * mib); !ok || limit != 160*mib {
		t.Fatalf("256m limit = (%d, %v), want (%d, true)", limit, ok, 160*mib)
	}
	if limit, ok := pickServerMemoryLimit(512 * mib); !ok || limit != 368*mib {
		t.Fatalf("512m limit = (%d, %v), want (%d, true)", limit, ok, 368*mib)
	}
	if _, ok := pickServerMemoryLimit(gib); ok {
		t.Fatal("1g host should not set auto GOMEMLIMIT")
	}
}

func TestServerMemoryReleaseInterval(t *testing.T) {
	t.Setenv("LITE_MEMORY_RELEASE_MINUTES", "")
	if got := serverMemoryReleaseInterval(); got != 10*time.Minute {
		t.Fatalf("default interval = %v, want 10m", got)
	}
	t.Setenv("LITE_MEMORY_RELEASE_MINUTES", "0")
	if got := serverMemoryReleaseInterval(); got != 0 {
		t.Fatalf("zero interval = %v, want 0", got)
	}
	t.Setenv("LITE_MEMORY_RELEASE_MINUTES", "5")
	if got := serverMemoryReleaseInterval(); got != 5*time.Minute {
		t.Fatalf("5m interval = %v, want 5m", got)
	}
}

func TestCompactBackoffState(t *testing.T) {
	var state metricCompactBackoff
	// Initial tick always runs.
	if !state.shouldRun() {
		t.Fatal("first tick must run")
	}
	// Completed idle cycle backs off.
	state.record(0, true)
	if state.shouldRun() {
		t.Fatal("second tick after idle cycle should be skipped")
	}
	// Active write resets backoff immediately.
	state.record(5, true)
	if !state.shouldRun() {
		t.Fatal("tick after active write must run immediately")
	}
}
