package jsonrpc

import (
	"context"
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/nuomiiiii/lite/database/clients"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/database/trafficledger"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

const dashboardCacheMaxEntries = 4

// dashboardQueryLimit matches the SQLite heavy-read profile: one historical
// query on a single core, at most three on larger hosts. GB5 ~600 VPS boxes
// stay sequential so dashboard fan-out cannot fight agent ingest for the CPU.
func dashboardQueryLimit() int {
	cpus := runtime.GOMAXPROCS(0)
	switch {
	case cpus <= 1:
		return 1
	case cpus == 2:
		return 2
	default:
		return 3
	}
}

type dashboardCacheEntry[T any] struct {
	value T
	at    time.Time
}

// dashboardModuleCache stores only final module responses. The mutex protects
// its bounded metadata map and is never held while database work is running.
type dashboardModuleCache[T any] struct {
	mu      sync.Mutex
	gen     uint64
	entries map[string]dashboardCacheEntry[T]
	flight  singleflight.Group
}

func (cache *dashboardModuleCache[T]) invalidate() {
	cache.mu.Lock()
	cache.gen++
	cache.entries = nil
	cache.mu.Unlock()
}

func (cache *dashboardModuleCache[T]) generation() uint64 {
	cache.mu.Lock()
	gen := cache.gen
	cache.mu.Unlock()
	return gen
}

func (cache *dashboardModuleCache[T]) get(
	ctx context.Context,
	now time.Time,
	key string,
	ttl time.Duration,
	load func() (T, error),
) (T, error) {
	return cache.getWithContext(ctx, now, key, ttl, func(context.Context) (T, error) {
		return load()
	})
}

func (cache *dashboardModuleCache[T]) getWithContext(
	ctx context.Context,
	now time.Time,
	key string,
	ttl time.Duration,
	load func(context.Context) (T, error),
) (T, error) {
	if value, ok := cache.current(now, key, ttl); ok {
		return value, nil
	}

	gen := cache.generation()
	flightKey := strconv.FormatUint(gen, 10) + "\x00" + key
	result := cache.flight.DoChan(flightKey, func() (any, error) {
		if value, ok := cache.current(now, key, ttl); ok {
			return value, nil
		}
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		var value T
		var err error
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					err = fmt.Errorf("dashboard module panic: %v", recovered)
				}
			}()
			value, err = load(loadCtx)
		}()
		if err != nil {
			return nil, err
		}
		cache.store(now, key, value, gen)
		return value, nil
	})

	select {
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	case completed := <-result:
		if completed.Err != nil {
			var zero T
			return zero, completed.Err
		}
		return completed.Val.(T), nil
	}
}

func (cache *dashboardModuleCache[T]) current(now time.Time, key string, ttl time.Duration) (T, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry, ok := cache.entries[key]
	if !ok || now.Sub(entry.at) >= ttl {
		var zero T
		return zero, false
	}
	return entry.value, true
}

func (cache *dashboardModuleCache[T]) store(now time.Time, key string, value T, expectedGen uint64) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.gen != expectedGen {
		return
	}
	if cache.entries == nil {
		cache.entries = make(map[string]dashboardCacheEntry[T], dashboardCacheMaxEntries)
	}
	if _, exists := cache.entries[key]; !exists && len(cache.entries) >= dashboardCacheMaxEntries {
		oldestKey := ""
		oldestAt := now
		for candidate, entry := range cache.entries {
			if oldestKey == "" || entry.at.Before(oldestAt) {
				oldestKey = candidate
				oldestAt = entry.at
			}
		}
		delete(cache.entries, oldestKey)
	}
	cache.entries[key] = dashboardCacheEntry[T]{value: value, at: now}
}

type dashboardStorageModule struct {
	database databaseStatusResponse
	storage  dashboardStorageSummary
}

var (
	dashboardServersModuleCache    dashboardModuleCache[dashboardServerSummary]
	dashboardResourcesModuleCache  dashboardModuleCache[dashboardResourceSummary]
	dashboardStorageModuleCache    dashboardModuleCache[dashboardStorageModule]
	dashboardRouteModuleCache      dashboardModuleCache[dashboardReturnRouteSummary]
	dashboardAlertsModuleCache     dashboardModuleCache[dashboardAlertSummaries]
	dashboardTrafficModuleCache    dashboardModuleCache[dashboardTrafficSummary]
	dashboardLatencyModuleCache    dashboardModuleCache[dashboardLatencySummary]
	dashboardJitterModuleCache     dashboardModuleCache[[]dashboardLatencyJitterRankItem]
	dashboardPacketLossModuleCache dashboardModuleCache[dashboardPacketLossSummary]
)

func init() {
	trafficledger.OnCalibrationInvalidated(InvalidateDashboardTrafficCaches)
}

func InvalidateDashboardTrafficCaches() {
	dashboardTrafficModuleCache.invalidate()
	dashboardAlertsModuleCache.invalidate()
	invalidateDashboardTodayTraffic()
}

func buildDashboardCached(ctx context.Context, now time.Time, sections dashboardSummarySections, rankingLimit int, cacheTTL time.Duration) (dashboardResponse, error) {
	result := dashboardResponse{GeneratedAt: now}
	needsClients := sections&(dashboardSectionServers|dashboardSectionResources|dashboardSectionAlerts) != 0
	var clientList []models.Client
	var err error
	if needsClients {
		clientList, err = clients.GetAllClientBasicInfo()
		if err != nil {
			return dashboardResponse{}, fmt.Errorf("list dashboard clients: %w", err)
		}
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(dashboardQueryLimit())
	var servers dashboardServerSummary
	var resources dashboardResourceSummary
	var storage dashboardStorageModule
	var route dashboardReturnRouteSummary
	var alerts dashboardAlertSummaries

	if sections&dashboardSectionServers != 0 {
		g.Go(func() error {
			value, loadErr := dashboardServersModuleCache.getWithContext(gctx, now, "servers", cacheTTL,
				func(context.Context) (dashboardServerSummary, error) { return buildDashboardServers(clientList), nil })
			if loadErr != nil {
				return loadErr
			}
			servers = value
			return nil
		})
	}
	if sections&dashboardSectionResources != 0 {
		g.Go(func() error {
			key := strconv.Itoa(rankingLimit)
			value, loadErr := dashboardResourcesModuleCache.getWithContext(gctx, now, key, cacheTTL,
				func(context.Context) (dashboardResourceSummary, error) {
					return buildDashboardResources(clientList, rankingLimit), nil
				})
			if loadErr != nil {
				return loadErr
			}
			resources = value
			return nil
		})
	}
	if sections&dashboardSectionStorage != 0 {
		g.Go(func() error {
			value, loadErr := dashboardStorageModuleCache.getWithContext(gctx, now, "storage", cacheTTL,
				func(loadCtx context.Context) (dashboardStorageModule, error) {
					main := mainDatabaseStatus()
					monitoring := monitoringDatabaseStatus(loadCtx)
					legacySize := int64(0)
					if main.Size != nil {
						legacySize = *main.Size
					}
					return dashboardStorageModule{
						database: databaseStatusResponse{
							Type: main.Driver, Size: legacySize, Main: main, Monitoring: monitoring,
							LocalTotal: localDatabaseTotal(main, monitoring),
						},
						storage: buildDashboardStorage(loadCtx, main, monitoring),
					}, nil
				})
			if loadErr != nil {
				return loadErr
			}
			storage = value
			return nil
		})
	}
	if sections&dashboardSectionReturnRoute != 0 {
		g.Go(func() error {
			value, loadErr := dashboardRouteModuleCache.getWithContext(gctx, now, "return_route", cacheTTL,
				func(context.Context) (dashboardReturnRouteSummary, error) { return buildDashboardReturnRoute(), nil })
			if loadErr != nil {
				return loadErr
			}
			route = value
			return nil
		})
	}
	if sections&dashboardSectionAlerts != 0 {
		g.Go(func() error {
			loc := dashboardClock()
			value, loadErr := dashboardAlertsModuleCache.getWithContext(gctx, now, "alerts|"+loc.String(), cacheTTL,
				func(context.Context) (dashboardAlertSummaries, error) { return buildDashboardAlerts(clientList, now, loc), nil })
			if loadErr != nil {
				return loadErr
			}
			alerts = value
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return dashboardResponse{}, err
	}

	if sections&dashboardSectionServers != 0 {
		result.Servers = servers
	}
	if sections&dashboardSectionResources != 0 {
		result.Resources = resources
	}
	if sections&dashboardSectionStorage != 0 {
		result.Database = storage.database
		result.Storage = storage.storage
	}
	if sections&dashboardSectionReturnRoute != 0 {
		result.ReturnRoute = route
	}
	if sections&dashboardSectionAlerts != 0 {
		result.Alerts = alerts
	}
	return result, nil
}

func buildDashboardChartsCached(ctx context.Context, now time.Time, sections dashboardChartSections, rankingLimit int, cacheTTL time.Duration) dashboardChartsResponse {
	result := dashboardChartsResponse{GeneratedAt: now}
	if sections == 0 {
		return result
	}
	clientGen := clients.CacheGeneration()
	clientList, err := clients.GetAllClientBasicInfo()
	if err != nil {
		message := fmt.Sprintf("list dashboard clients: %v", err)
		if sections&dashboardChartTraffic != 0 {
			result.Traffic.Error = message
		}
		if sections&dashboardChartLatency != 0 {
			result.Latency.Error = message
		}
		if sections&dashboardChartLatencyJitter != 0 {
			result.Latency.JitterError = message
		}
		if sections&dashboardChartPacketLoss != 0 {
			result.PacketLoss.Error = message
		}
		return result
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(dashboardQueryLimit())
	key := strconv.Itoa(rankingLimit)
	pingTasks, pingErr := loadDashboardPingTasks(sections)
	var traffic dashboardTrafficSummary
	var latency dashboardLatencySummary
	var jitter []dashboardLatencyJitterRankItem
	var jitterError string
	var packetLoss dashboardPacketLossSummary

	if sections&dashboardChartTraffic != 0 {
		g.Go(func() error {
			loc := dashboardClock()
			value, loadErr := dashboardTrafficModuleCache.getWithContext(gctx, now, loc.String()+"|"+key, cacheTTL,
				func(loadCtx context.Context) (dashboardTrafficSummary, error) {
					return loadDashboardTraffic(loadCtx, clientList, clientGen, now, rankingLimit, loc)
				})
			if loadErr != nil {
				traffic = dashboardTrafficSummary{Error: loadErr.Error()}
				return nil
			}
			traffic = value
			return nil
		})
	}
	if sections&dashboardChartLatency != 0 {
		g.Go(func() error {
			value, loadErr := dashboardLatencyModuleCache.getWithContext(gctx, now, key, cacheTTL,
				func(loadCtx context.Context) (dashboardLatencySummary, error) {
					return loadDashboardLatency(loadCtx, clientList, pingTasks, now, rankingLimit)
				})
			if loadErr != nil {
				latency.Error = loadErr.Error()
				return nil
			}
			latency = value
			return nil
		})
	}
	if sections&dashboardChartLatencyJitter != 0 {
		g.Go(func() error {
			if pingErr != nil {
				jitterError = pingErr.Error()
				return nil
			}
			value, loadErr := dashboardJitterModuleCache.getWithContext(gctx, now, key, cacheTTL,
				func(loadCtx context.Context) ([]dashboardLatencyJitterRankItem, error) {
					return loadDashboardLatencyJitter(loadCtx, clientList, pingTasks, now, rankingLimit)
				})
			if loadErr != nil {
				jitterError = loadErr.Error()
				return nil
			}
			jitter = value
			return nil
		})
	}
	if sections&dashboardChartPacketLoss != 0 {
		g.Go(func() error {
			if pingErr != nil {
				packetLoss = dashboardPacketLossSummary{Error: pingErr.Error()}
				return nil
			}
			value, loadErr := dashboardPacketLossModuleCache.getWithContext(gctx, now, key, cacheTTL,
				func(loadCtx context.Context) (dashboardPacketLossSummary, error) {
					return loadDashboardPacketLoss(loadCtx, clientList, pingTasks, now, rankingLimit)
				})
			if loadErr != nil {
				packetLoss = dashboardPacketLossSummary{Error: loadErr.Error()}
				return nil
			}
			packetLoss = value
			return nil
		})
	}
	_ = g.Wait()

	if sections&dashboardChartTraffic != 0 {
		result.Traffic = traffic
	}
	if sections&dashboardChartLatency != 0 {
		result.Latency = latency
	}
	if sections&dashboardChartLatencyJitter != 0 {
		result.Latency.JitterRanking = jitter
		result.Latency.JitterError = jitterError
	}
	if sections&dashboardChartPacketLoss != 0 {
		result.PacketLoss = packetLoss
	}
	return result
}
