package cmd

import (
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/nuomiiiii/lite/database/dbcore"
	logger "github.com/nuomiiiii/lite/utils/log"
)

const (
	mib                          = int64(1024 * 1024)
	gib                          = int64(1024) * mib
	serverAutoMemoryLimitMax     = 512 * mib
	serverMinMemoryLimit         = 96 * mib
	defaultServerMemReleaseMin   = 10
)

var (
	serverEffectiveMemory = dbcore.EffectiveMemoryBytes
	serverSetGCPercent    = debug.SetGCPercent
	serverSetMemoryLimit  = debug.SetMemoryLimit
	serverFreeOSMemory    = debug.FreeOSMemory
)

func pickServerGCPercent(memoryBytes int64) (int, bool) {
	if memoryBytes <= 0 {
		return 0, false
	}
	switch {
	case memoryBytes <= 512*mib:
		return 50, true
	case memoryBytes <= gib:
		return 70, true
	case memoryBytes <= 2*gib:
		return 80, true
	default:
		return 0, false
	}
}

func pickServerMemoryLimit(memoryBytes int64) (int64, bool) {
	if memoryBytes <= 0 || memoryBytes > serverAutoMemoryLimitMax {
		return 0, false
	}
	// Leave headroom for SQLite page cache, OS, and CGO allocations.
	reserve := int64(96 * mib)
	if memoryBytes > 256*mib {
		reserve = 144 * mib
	}
	limit := memoryBytes - reserve
	if limit < serverMinMemoryLimit {
		limit = serverMinMemoryLimit
	}
	maxCap := memoryBytes * 85 / 100
	if maxCap > 0 && limit > maxCap {
		limit = maxCap
	}
	return limit, true
}

func serverMemoryReleaseInterval() time.Duration {
	raw := strings.TrimSpace(os.Getenv("LITE_MEMORY_RELEASE_MINUTES"))
	if raw == "" {
		return time.Duration(defaultServerMemReleaseMin) * time.Minute
	}
	minutes, err := strconv.Atoi(raw)
	if err != nil {
		return time.Duration(defaultServerMemReleaseMin) * time.Minute
	}
	if minutes <= 0 {
		return 0
	}
	return time.Duration(minutes) * time.Minute
}

func configureServerRuntimeMemory() {
	memBytes := serverEffectiveMemory()
	if os.Getenv("GOGC") == "" {
		if gogc, ok := pickServerGCPercent(memBytes); ok {
			serverSetGCPercent(gogc)
			logger.Infof("server", "runtime GOGC=%d (memory %dMiB)", gogc, memBytes>>20)
		}
	}
	if os.Getenv("GOMEMLIMIT") == "" {
		if limit, ok := pickServerMemoryLimit(memBytes); ok {
			serverSetMemoryLimit(limit)
			logger.Infof("server", "runtime GOMEMLIMIT=%dMiB (memory %dMiB)", limit>>20, memBytes>>20)
		}
	}
}

func startServerMemoryRelease() func() {
	interval := serverMemoryReleaseInterval()
	if interval <= 0 {
		return func() {}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				serverFreeOSMemory()
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}
