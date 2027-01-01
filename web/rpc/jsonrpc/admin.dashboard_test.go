package jsonrpc

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nuomiiiii/lite/database/clients"
	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/metricstore"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/database/trafficledger"
	"github.com/nuomiiiii/lite/pkg/config"
	"github.com/nuomiiiii/lite/pkg/metric"
	"github.com/nuomiiiii/lite/pkg/rpc"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestDashboardQueryLimitStaysSerialOnOneCPU(t *testing.T) {
	previous := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	assert.Equal(t, 1, dashboardQueryLimit())

	runtime.GOMAXPROCS(2)
	assert.Equal(t, 2, dashboardQueryLimit())

	runtime.GOMAXPROCS(8)
	assert.Equal(t, 3, dashboardQueryLimit())
}

func TestDashboardModuleCacheCoalescesConcurrentLoads(t *testing.T) {
	var cache dashboardModuleCache[int]
	var calls atomic.Int32
	now := time.Now().UTC()
	var wait sync.WaitGroup
	results := make(chan int, 8)
	for range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			value, err := cache.get(context.Background(), now, "same", time.Minute, func() (int, error) {
				calls.Add(1)
				time.Sleep(10 * time.Millisecond)
				return 42, nil
			})
			if err != nil {
				t.Errorf("load cached dashboard module: %v", err)
				return
			}
			results <- value
		}()
	}
	wait.Wait()
	close(results)
	for result := range results {
		assert.Equal(t, 42, result)
	}
	assert.Equal(t, int32(1), calls.Load())
}

func TestDashboardBillingAlertTitleIncludesExpiredAndUpcomingStates(t *testing.T) {
	now := time.Date(2026, 8, 8, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, "3 days left", dashboardBillingAlertTitle(now.Add(72*time.Hour), now))
	assert.Equal(t, "expired 1 days", dashboardBillingAlertTitle(now.Add(-12*time.Hour), now))
}

func TestDashboardLatestAlertKeepsExactNavigationTarget(t *testing.T) {
	now := time.Date(2026, 8, 8, 0, 0, 0, 0, time.UTC)
	var summary dashboardAlertSummary
	setDashboardLatest(&summary, "loss", "node", "node-uuid", 7, "ping", now)
	require.NotNil(t, summary.LatestAlert)
	assert.Equal(t, "node-uuid", summary.LatestAlert.NodeUUID)
	assert.Equal(t, uint(7), summary.LatestAlert.TaskID)
	assert.Equal(t, "ping", summary.LatestAlert.TaskName)
}

func TestDashboardModuleCacheHonorsFifteenSecondRefresh(t *testing.T) {
	var cache dashboardModuleCache[int]
	var calls atomic.Int32
	now := time.Now().UTC()
	load := func() (int, error) {
		return int(calls.Add(1)), nil
	}

	first, err := cache.get(context.Background(), now, "same", 15*time.Second, load)
	require.NoError(t, err)
	second, err := cache.get(context.Background(), now.Add(14*time.Second), "same", 15*time.Second, load)
	require.NoError(t, err)
	third, err := cache.get(context.Background(), now.Add(15*time.Second), "same", 15*time.Second, load)
	require.NoError(t, err)

	assert.Equal(t, 1, first)
	assert.Equal(t, 1, second)
	assert.Equal(t, 2, third)
	assert.Equal(t, int32(2), calls.Load())
}

func TestDashboardModuleCacheRecoversLoadPanic(t *testing.T) {
	var cache dashboardModuleCache[int]
	now := time.Now().UTC()
	require.NotPanics(t, func() {
		_, err := cache.get(context.Background(), now, "alerts", time.Minute, func() (int, error) {
			panic("runtime error: invalid memory address or nil pointer dereference")
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "dashboard module panic")
	})
}

func TestDashboardNavigationFollowsThirdPartyThemeManifest(t *testing.T) {
	t.Chdir(t.TempDir())
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	config.SetDb(db)

	themeDir := filepath.Join("data", "theme", "third-party")
	require.NoError(t, os.MkdirAll(themeDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(themeDir, "komari-theme.json"),
		[]byte(`{"navigation":{"server_detail":"/nodes/{uuid}","server_network":"/nodes/{uuid}?tab=network","ping_task_parameter":"task"}}`),
		0o644,
	))
	require.NoError(t, config.Set(config.ThemeKey, "third-party"))

	const uuid = "node-a"
	const detailURL = "/nodes/node-a"
	charts := decorateDashboardNavigation(dashboardChartsResponse{
		Traffic: dashboardTrafficSummary{Ranking: []dashboardTrafficRankItem{{UUID: uuid}}},
		Latency: dashboardLatencySummary{
			Ranking:       []dashboardLatencyRankItem{{UUID: uuid, TaskID: 5}},
			JitterRanking: []dashboardLatencyJitterRankItem{{UUID: uuid, TaskID: 6}},
		},
		PacketLoss: dashboardPacketLossSummary{Ranking: []dashboardPacketLossRankItem{{UUID: uuid, TaskID: 7}}},
	})
	assert.Equal(t, detailURL, charts.Traffic.Ranking[0].DetailURL)
	assert.Equal(t, detailURL+"?task=5", charts.Latency.Ranking[0].DetailURL)
	assert.Equal(t, detailURL+"?task=6", charts.Latency.JitterRanking[0].DetailURL)
	assert.Equal(t, detailURL+"?task=7", charts.PacketLoss.Ranking[0].DetailURL)

	summary := decorateDashboardSummaryNavigation(dashboardResponse{Resources: dashboardResourceSummary{
		CPU:    []dashboardResourceRankItem{{UUID: uuid}},
		Memory: []dashboardResourceRankItem{{UUID: uuid}},
		Disk:   []dashboardResourceRankItem{{UUID: uuid}},
	}})
	assert.Equal(t, detailURL, summary.Resources.CPU[0].DetailURL)
	assert.Equal(t, detailURL, summary.Resources.Memory[0].DetailURL)
	assert.Equal(t, detailURL, summary.Resources.Disk[0].DetailURL)

	// Themes published before navigation metadata existed keep the original
	// traditional UUID detail route and do not receive an unknown task query.
	require.NoError(t, os.WriteFile(
		filepath.Join(themeDir, "komari-theme.json"),
		[]byte(`{"name":"Legacy third-party theme"}`),
		0o644,
	))
	legacy := decorateDashboardNavigation(dashboardChartsResponse{
		Latency:    dashboardLatencySummary{Ranking: []dashboardLatencyRankItem{{UUID: uuid, TaskID: 5}}},
		PacketLoss: dashboardPacketLossSummary{Ranking: []dashboardPacketLossRankItem{{UUID: uuid, TaskID: 7}}},
	})
	assert.Equal(t, "/instance/node-a", legacy.Latency.Ranking[0].DetailURL)
	assert.Equal(t, "/instance/node-a", legacy.PacketLoss.Ranking[0].DetailURL)
}

func TestBuildDashboardStorageUsesNewestCompactionTime(t *testing.T) {
	older := time.Date(2026, 7, 31, 6, 0, 0, 0, time.UTC)
	newer := older.Add(time.Hour)
	summary := buildDashboardStorage(context.Background(),
		databaseStorageStatus{
			Location: databaseLocationLocal,
			Files:    &databaseFileSizes{Database: 10, WAL: 2, SHM: 1},
			Runtime:  &databaseRuntimeStatus{LastCycleCompletedAt: &newer},
		},
		databaseStorageStatus{
			Location: databaseLocationLocal,
			Files:    &databaseFileSizes{Database: 20, WAL: 3, SHM: 1},
			Runtime:  &databaseRuntimeStatus{LastCycleCompletedAt: &older},
		},
	)

	if summary.DatabaseFiles != 30 || summary.WAL != 5 || summary.SHM != 2 {
		t.Fatalf("unexpected storage totals: %#v", summary)
	}
	if summary.LastCompactedAt == nil || !summary.LastCompactedAt.Equal(newer) {
		t.Fatalf("last compaction = %v, want %v", summary.LastCompactedAt, newer)
	}
}

func TestSummarizeDashboardLatencyRankingRanksEachTask(t *testing.T) {
	clients := []models.Client{
		{UUID: "node-a", Name: "Alpha"},
		{UUID: "node-b", Name: "Beta"},
	}
	tasks := []models.PingTask{
		{Id: 1, Name: "Cloudflare", Clients: models.StringArray{"node-a", "node-b"}},
		{Id: 2, Name: "Google DNS", Clients: models.StringArray{"node-a"}},
	}
	ranking := summarizeDashboardLatencyRanking(clients, tasks, []metric.AggregatePoint{
		{EntityID: "node-a", Value: 10, Count: 1, Tags: map[string]string{"task_id": "1"}},
		{EntityID: "node-a", Value: 30, Count: 1, Tags: map[string]string{"task_id": "1"}},
		{EntityID: "node-a", Value: 40, Count: 1, Tags: map[string]string{"task_id": "2"}},
		{EntityID: "node-b", Value: 50, Count: 1, Tags: map[string]string{"task_id": "1"}},
		{EntityID: "node-b", Value: 5, Count: 1, Tags: map[string]string{"task_id": "9"}},
	}, 0)
	require.Len(t, ranking, 3)
	assert.Equal(t, "Beta", ranking[0].Name)
	assert.Equal(t, "Cloudflare", ranking[0].TaskName)
	assert.InDelta(t, 50, ranking[0].Average, 0.001)
	assert.Equal(t, "Alpha", ranking[1].Name)
	assert.Equal(t, "Google DNS", ranking[1].TaskName)
	assert.InDelta(t, 40, ranking[1].Average, 0.001)
	assert.Equal(t, "Alpha", ranking[2].Name)
	assert.Equal(t, "Cloudflare", ranking[2].TaskName)
	assert.InDelta(t, 20, ranking[2].Average, 0.001)
}

func TestDashboardLatencyMinuteAveragesAndJitterRanking(t *testing.T) {
	current := time.Date(2026, 8, 6, 4, 30, 0, 0, time.UTC)
	previous := current.Add(-time.Minute)
	previousAverage, currentAverage, ok := dashboardLatestLatencyMinuteAverages([]metric.AggregatePoint{
		{Bucket: previous, Value: 10, Count: 2},
		{Bucket: previous, Value: 20, Count: 1},
		{Bucket: current, Value: 30, Count: 2},
		{Bucket: current, Value: -1, Count: 5},
	}, current)
	require.True(t, ok)
	assert.InDelta(t, 13.33, previousAverage, 0.001)
	assert.InDelta(t, 30, currentAverage, 0.001)

	ranking := []dashboardLatencyJitterRankItem{}
	for _, item := range []dashboardLatencyJitterRankItem{
		{Name: "stable", Delta: 0},
		{Name: "improved", Delta: -5},
		{Name: "spike", Delta: 20},
	} {
		ranking = dashboardTopLatencyJitter(ranking, item, 5)
	}
	require.Len(t, ranking, 3)
	assert.Equal(t, []string{"spike", "stable", "improved"}, []string{ranking[0].Name, ranking[1].Name, ranking[2].Name})
}

func TestDashboardLatencyJitterUsesLatestAdjacentValidMinutes(t *testing.T) {
	current := time.Date(2026, 8, 7, 11, 30, 0, 0, time.UTC)
	previous, latest, ok := dashboardLatestLatencyMinuteAverages([]metric.AggregatePoint{
		{Bucket: current.Add(-4 * time.Minute), Value: 15, Count: 1},
		{Bucket: current.Add(-3 * time.Minute), Value: 25, Count: 1},
		{Bucket: current.Add(-2 * time.Minute), Value: -1, Count: 4},
		{Bucket: current, Value: 40, Count: 1},
	}, current)
	require.True(t, ok)
	assert.InDelta(t, 15, previous, 0.001)
	assert.InDelta(t, 25, latest, 0.001)
}

func TestDashboardLatencyJitterAcceptsSingleSparseSamplePerMinute(t *testing.T) {
	current := time.Date(2026, 8, 7, 11, 30, 0, 0, time.UTC)
	previous, latest, ok := dashboardLatestLatencyMinuteAverages([]metric.AggregatePoint{
		{Bucket: current.Add(-time.Minute), Value: 20, Count: 1, Tags: map[string]string{"task_id": "1"}},
		{Bucket: current, Value: 35, Count: 1, Tags: map[string]string{"task_id": "2"}},
	}, current)
	require.True(t, ok)
	assert.InDelta(t, 20, previous, 0.001)
	assert.InDelta(t, 35, latest, 0.001)
}

func TestSummarizeDashboardLatencyJitterRanksEachTask(t *testing.T) {
	current := time.Date(2026, 8, 7, 11, 30, 0, 0, time.UTC)
	clients := []models.Client{
		{UUID: "node-a", Name: "Alpha"},
		{UUID: "node-b", Name: "Beta"},
	}
	tasks := []models.PingTask{
		{Id: 1, Name: "Cloudflare", Clients: models.StringArray{"node-a", "node-b"}},
		{Id: 2, Name: "Google DNS", Clients: models.StringArray{"node-a"}},
	}
	ranking := summarizeDashboardLatencyJitter(clients, tasks, []metric.AggregatePoint{
		{EntityID: "node-a", Bucket: current.Add(-time.Minute), Value: 10, Count: 1, Tags: map[string]string{"task_id": "1"}},
		{EntityID: "node-a", Bucket: current, Value: 40, Count: 1, Tags: map[string]string{"task_id": "1"}},
		{EntityID: "node-a", Bucket: current.Add(-time.Minute), Value: 20, Count: 1, Tags: map[string]string{"task_id": "2"}},
		{EntityID: "node-a", Bucket: current, Value: 22, Count: 1, Tags: map[string]string{"task_id": "2"}},
		{EntityID: "node-b", Bucket: current.Add(-time.Minute), Value: 30, Count: 1, Tags: map[string]string{"task_id": "1"}},
		{EntityID: "node-b", Bucket: current, Value: 50, Count: 1, Tags: map[string]string{"task_id": "1"}},
	}, current, 0)
	require.Len(t, ranking, 3)
	assert.Equal(t, "Alpha", ranking[0].Name)
	assert.Equal(t, "Cloudflare", ranking[0].TaskName)
	assert.InDelta(t, 30, ranking[0].Delta, 0.001)
	assert.Equal(t, "Beta", ranking[1].Name)
	assert.Equal(t, "Cloudflare", ranking[1].TaskName)
	assert.Equal(t, "Alpha", ranking[2].Name)
	assert.Equal(t, "Google DNS", ranking[2].TaskName)
	assert.InDelta(t, 2, ranking[2].Delta, 0.001)
}

func TestDashboardLatencyRankingsHonorEveryTopLimit(t *testing.T) {
	for _, limit := range []int{5, 10, 15, 20} {
		var latency []dashboardLatencyRankItem
		var jitter []dashboardLatencyJitterRankItem
		for index := 0; index < 25; index++ {
			latency = dashboardTopLatency(latency, dashboardLatencyRankItem{Name: fmt.Sprintf("node-%02d", index), Average: float64(index)}, limit)
			jitter = dashboardTopLatencyJitter(jitter, dashboardLatencyJitterRankItem{Name: fmt.Sprintf("node-%02d", index), Delta: float64(index)}, limit)
		}
		require.Len(t, latency, limit)
		require.Len(t, jitter, limit)
		assert.Equal(t, float64(24), latency[0].Average)
		assert.Equal(t, float64(24), jitter[0].Delta)
	}
}

func TestSummarizeDashboardPacketLossKeepsAllOnlineTasks(t *testing.T) {
	clients := []models.Client{
		{UUID: "node-a", Name: "Alpha"},
		{UUID: "node-b", Name: "Beta"},
		{UUID: "node-c", Name: "Offline"},
		{UUID: "node-d", Name: "Clean"},
	}
	tasks := []models.PingTask{
		{Id: 1, Name: "A good", Clients: models.StringArray{"node-a"}, Interval: 60},
		{Id: 2, Name: "A worst", Clients: models.StringArray{"node-a"}, Interval: 60},
		{Id: 3, Name: "B new task", Clients: models.StringArray{"node-b"}, Interval: 60},
		{Id: 4, Name: "B enough", Clients: models.StringArray{"node-b"}, Interval: 60},
		{Id: 5, Name: "C lost", Clients: models.StringArray{"node-c"}, Interval: 60},
		{Id: 6, Name: "D clean", Clients: models.StringArray{"node-d"}, Interval: 60},
	}
	points := []metric.AggregatePoint{
		{EntityID: "node-a", Tags: map[string]string{"task_id": "1"}, Value: 0.125, Count: 8},
		{EntityID: "node-a", Tags: map[string]string{"task_id": "2"}, Value: 0.5, Count: 8},
		{EntityID: "node-b", Tags: map[string]string{"task_id": "3"}, Value: 3.0 / 7.0, Count: 7},
		{EntityID: "node-b", Tags: map[string]string{"task_id": "4"}, Value: 0.25, Count: 8},
		{EntityID: "node-c", Tags: map[string]string{"task_id": "5"}, Value: 1, Count: 15},
		{EntityID: "node-d", Tags: map[string]string{"task_id": "6"}, Value: 0, Count: 15},
	}
	online := map[string]struct{}{"node-a": {}, "node-b": {}, "node-d": {}}

	ranking := summarizeDashboardPacketLoss(clients, tasks, points, online, 5)
	require.Len(t, ranking, 4)
	assert.Equal(t, []string{"node-a", "node-b", "node-b", "node-a"}, []string{
		ranking[0].UUID, ranking[1].UUID, ranking[2].UUID, ranking[3].UUID,
	})
	assert.Equal(t, []uint{2, 3, 4, 1}, []uint{
		ranking[0].TaskID, ranking[1].TaskID, ranking[2].TaskID, ranking[3].TaskID,
	})
	assert.InDelta(t, 50, ranking[0].LossRate, 0.001)
	assert.InDelta(t, 300.0/7.0, ranking[1].LossRate, 0.001)
	assert.InDelta(t, 25, ranking[2].LossRate, 0.001)
	assert.InDelta(t, 12.5, ranking[3].LossRate, 0.001)
}

func TestDashboardPacketLossUnlimitedKeepsEveryTask(t *testing.T) {
	var ranking []dashboardPacketLossRankItem
	for index := 0; index < 25; index++ {
		ranking = dashboardTopPacketLoss(ranking, dashboardPacketLossRankItem{
			Name: "node", LossRate: float64(index + 1), clientOrder: index,
		}, 0)
	}
	require.Len(t, ranking, 25)
	assert.Equal(t, float64(25), ranking[0].LossRate)
	assert.Equal(t, float64(1), ranking[24].LossRate)
}

func TestDashboardPacketLossOrdering(t *testing.T) {
	items := []dashboardPacketLossRankItem{
		{Name: "later", LossRate: 20, Lost: 2, Valid: 8, clientOrder: 2},
		{Name: "more-loss", LossRate: 20, Lost: 3, Valid: 7, clientOrder: 3},
		{Name: "more-valid", LossRate: 20, Lost: 2, Valid: 9, clientOrder: 1},
		{Name: "highest-rate", LossRate: 30, Lost: 1, Valid: 9, clientOrder: 4},
	}
	var ranking []dashboardPacketLossRankItem
	for _, item := range items {
		ranking = dashboardTopPacketLoss(ranking, item, 20)
	}
	assert.Equal(t, []string{"highest-rate", "more-loss", "more-valid", "later"}, []string{
		ranking[0].Name, ranking[1].Name, ranking[2].Name, ranking[3].Name,
	})
}

func TestDashboardPacketLossHonorsEveryTopLimit(t *testing.T) {
	for _, limit := range []int{5, 10, 15, 20} {
		var ranking []dashboardPacketLossRankItem
		for index := 0; index < 25; index++ {
			ranking = dashboardTopPacketLoss(ranking, dashboardPacketLossRankItem{
				Name: "node", LossRate: float64(index + 1), clientOrder: index,
			}, limit)
		}
		require.Len(t, ranking, limit)
		assert.Equal(t, float64(25), ranking[0].LossRate)
	}
}

func TestSummarizeDashboardTrafficExcludesFreeClientsFromBilling(t *testing.T) {
	now := time.Date(2026, 7, 31, 8, 0, 0, 0, time.UTC)
	clients := []models.Client{
		{UUID: "a", Price: 10, TrafficLimitType: "sum"},
		{UUID: "b", Price: 0, TrafficLimitType: "max"},
	}
	rows := make([]models.TrafficDailyLedger, 0, 2*(trafficledger.DashboardHistoryDays-1))
	today := trafficledger.BeijingDay(now)
	for offset := trafficledger.DashboardHistoryDays - 1; offset > 0; offset-- {
		day := today.AddDate(0, 0, -offset).Format(time.DateOnly)
		rows = append(rows,
			models.TrafficDailyLedger{Client: "a", Day: day, UpBytes: 10, DownBytes: 20},
			models.TrafficDailyLedger{Client: "b", Day: day, UpBytes: 30, DownBytes: 5},
		)
	}

	summary := summarizeDashboardTraffic(clients, rows, map[string]trafficledger.Usage{
		"a": {Up: 100, Down: 40},
		"b": {Up: 20, Down: 80},
	}, map[string][]trafficledger.HourlyUsage{
		"a": {{Hour: trafficledger.BeijingDay(now).Add(2 * time.Hour), Usage: trafficledger.Usage{Up: 100, Down: 40}}},
		"b": {{Hour: trafficledger.BeijingDay(now).Add(3 * time.Hour), Usage: trafficledger.Usage{Up: 20, Down: 80}}},
	}, nil, now, trafficledger.BeijingLocation, 5)

	if !summary.HistoryReady {
		t.Fatal("complete dashboard history reported as incomplete")
	}
	if summary.TodayUp != 120 || summary.TodayDown != 120 || summary.TodayBillable != 140 {
		t.Fatalf("unexpected today totals: %#v", summary)
	}
	assert.Equal(t, []string{"a", "b"}, []string{summary.Ranking[0].UUID, summary.Ranking[1].UUID})
	assert.Equal(t, int64(140), summary.Ranking[0].Billable)
	assert.Equal(t, int64(80), summary.Ranking[1].Billable)
	if got := summary.Daily[0].Billable; got != 30 {
		t.Fatalf("historical billable = %d, want 30", got)
	}
	if len(summary.Daily) != trafficledger.DashboardHistoryDays {
		t.Fatalf("daily points = %d, want %d", len(summary.Daily), trafficledger.DashboardHistoryDays)
	}
	if len(summary.Hourly) != now.In(trafficledger.BeijingLocation).Hour()+1 {
		t.Fatalf("hourly points = %d", len(summary.Hourly))
	}
	if summary.Hourly[2].Up != 100 || summary.Hourly[2].Down != 40 || summary.Hourly[3].Up != 120 || summary.Hourly[3].Down != 120 {
		t.Fatalf("unexpected cumulative hourly traffic: %#v", summary.Hourly[:4])
	}
	if summary.PeriodDays != trafficledger.DashboardHistoryDays {
		t.Fatalf("period days = %d", summary.PeriodDays)
	}
	wantPeriodBillable := int64(30*(trafficledger.DashboardHistoryDays-1) + 140)
	if summary.PeriodBillable != wantPeriodBillable {
		t.Fatalf("period billable = %d, want %d", summary.PeriodBillable, wantPeriodBillable)
	}
	if summary.DailyAverageBillable != wantPeriodBillable/int64(trafficledger.DashboardHistoryDays) {
		t.Fatalf("daily average = %d", summary.DailyAverageBillable)
	}
}

func TestSummarizeDashboardTrafficMarksMissingHistory(t *testing.T) {
	summary := summarizeDashboardTraffic(
		[]models.Client{{UUID: "a"}},
		nil,
		map[string]trafficledger.Usage{"a": {}},
		nil,
		nil,
		time.Date(2026, 7, 31, 8, 0, 0, 0, time.UTC),
		trafficledger.BeijingLocation,
		5,
	)
	if summary.HistoryReady {
		t.Fatal("missing ledger rows reported as ready")
	}
}

func TestSummarizeDashboardTrafficUsesCalibratedDailyAndHourlyValues(t *testing.T) {
	now := time.Date(2026, 8, 2, 8, 30, 0, 0, time.UTC)
	today := trafficledger.BeijingDay(now)
	yesterday := today.AddDate(0, 0, -1).Format(time.DateOnly)
	todayKey := today.Format(time.DateOnly)
	summary := summarizeDashboardTraffic(
		[]models.Client{{UUID: "a", Price: 1, TrafficLimitType: "sum"}},
		[]models.TrafficDailyLedger{{Client: "a", Day: yesterday, UpBytes: 100, DownBytes: 200}},
		map[string]trafficledger.Usage{"a": {Up: 10, Down: 20}},
		map[string][]trafficledger.HourlyUsage{
			"a": {{Hour: today.Add(15 * time.Hour), Usage: trafficledger.Usage{Up: 10, Down: 20}}},
		},
		map[string]trafficledger.SignedUsage{
			"a\x00" + yesterday: {Up: 50, Down: -25},
			"a\x00" + todayKey:  {Up: 5, Down: -10},
		},
		now,
		trafficledger.BeijingLocation,
		5,
	)

	assert.Equal(t, int64(150), summary.Daily[len(summary.Daily)-2].Up)
	assert.Equal(t, int64(175), summary.Daily[len(summary.Daily)-2].Down)
	assert.Equal(t, int64(15), summary.TodayUp)
	assert.Equal(t, int64(10), summary.TodayDown)
	assert.Equal(t, int64(25), summary.TodayBillable)
	assert.Equal(t, int64(15), summary.Hourly[len(summary.Hourly)-1].Up)
	assert.Equal(t, int64(10), summary.Hourly[len(summary.Hourly)-1].Down)
}

func TestDashboardTrafficDayItemsApplyPerServerBilling(t *testing.T) {
	items := dashboardTrafficDayItems(
		[]models.Client{
			{UUID: "paid", Name: "edge", Price: 10, TrafficLimitType: "max", IPv4: "10.0.0.8", Group: "core", Tags: "edge"},
			{UUID: "free", Name: "lab", Price: 0, TrafficLimitType: "up"},
		},
		map[string]trafficledger.Usage{
			"paid": {Up: 40, Down: 90},
			"free": {Up: 12, Down: 3},
		},
		map[string]trafficledger.SignedUsage{
			"paid\x00" + "2026-09-01": {Up: 10, Down: -20},
		},
		"2026-09-01",
	)
	require.Len(t, items, 2)
	assert.Equal(t, "edge", items[0].Name)
	assert.Equal(t, int64(50), items[0].Up)
	assert.Equal(t, int64(70), items[0].Down)
	assert.Equal(t, int64(70), items[0].Billable)
	assert.Equal(t, "lab", items[1].Name)
	assert.Equal(t, int64(12), items[1].Billable)
	assert.Equal(t, "10.0.0.8", items[0].IPv4)
	assert.Equal(t, "core", items[0].Group)
	assert.Equal(t, "edge", items[0].Tags)
}

func TestParseDashboardTrafficDayRejectsOutsideWindow(t *testing.T) {
	now := time.Date(2026, 9, 15, 4, 0, 0, 0, time.UTC)
	_, err := parseDashboardTrafficDay("2026-07-01", now, trafficledger.BeijingLocation)
	require.Error(t, err)
	day, err := parseDashboardTrafficDay("2026-09-15", now, trafficledger.BeijingLocation)
	require.NoError(t, err)
	assert.Equal(t, "2026-09-15", day.Format(time.DateOnly))
}

func TestDashboardDefaultBillingTrendSpanIsHalfWidth(t *testing.T) {
	assert.Equal(t, 6, dashboardDefaultModuleSpan(dashboardModuleBillingTrend))
	assert.Equal(t, 3, dashboardDefaultModuleSpan(dashboardModuleTraffic30dSummary))
}

func TestSummarizeDashboardTrafficCutsTodayInConfiguredTimezone(t *testing.T) {
	now := time.Date(2026, 7, 31, 20, 0, 0, 0, time.UTC)
	summary := summarizeDashboardTraffic(
		[]models.Client{{UUID: "a", Price: 1, TrafficLimitType: "sum"}},
		nil,
		map[string]trafficledger.Usage{"a": {Up: 8, Down: 2}},
		map[string][]trafficledger.HourlyUsage{
			"a": {{Hour: now.Add(-time.Hour), Usage: trafficledger.Usage{Up: 8, Down: 2}}},
		},
		nil,
		now,
		time.UTC,
		5,
	)
	assert.Equal(t, "2026-07-31", summary.Daily[len(summary.Daily)-1].Day)
	assert.Equal(t, now.In(time.UTC).Hour()+1, len(summary.Hourly))
	assert.Equal(t, int64(8), summary.TodayUp)
	assert.Equal(t, int64(2), summary.TodayDown)

	beijing := summarizeDashboardTraffic(
		[]models.Client{{UUID: "a", Price: 1, TrafficLimitType: "sum"}},
		nil,
		map[string]trafficledger.Usage{"a": {Up: 8, Down: 2}},
		map[string][]trafficledger.HourlyUsage{
			"a": {{Hour: now.Add(-time.Hour), Usage: trafficledger.Usage{Up: 8, Down: 2}}},
		},
		nil,
		now,
		trafficledger.BeijingLocation,
		5,
	)
	assert.Equal(t, "2026-08-01", beijing.Daily[len(beijing.Daily)-1].Day)
	assert.Equal(t, now.In(trafficledger.BeijingLocation).Hour()+1, len(beijing.Hourly))
}

func TestParseDashboardTrafficDayUsesConfiguredTimezoneWindow(t *testing.T) {
	now := time.Date(2026, 7, 31, 20, 0, 0, 0, time.UTC)
	utcDay, err := parseDashboardTrafficDay("2026-07-31", now, time.UTC)
	require.NoError(t, err)
	assert.Equal(t, "2026-07-31", utcDay.Format(time.DateOnly))
	_, err = parseDashboardTrafficDay("2026-08-01", now, time.UTC)
	require.Error(t, err)
	beijingDay, err := parseDashboardTrafficDay("2026-08-01", now, trafficledger.BeijingLocation)
	require.NoError(t, err)
	assert.Equal(t, "2026-08-01", beijingDay.Format(time.DateOnly))
}

func TestSameDashboardDayUsesConfiguredTimezone(t *testing.T) {
	left := time.Date(2026, 7, 31, 20, 0, 0, 0, time.UTC)
	right := time.Date(2026, 8, 1, 1, 0, 0, 0, time.UTC)
	assert.False(t, sameDashboardDay(left, right, time.UTC))
	assert.True(t, sameDashboardDay(left, right, trafficledger.BeijingLocation))
}

func TestDashboardCachesInvalidateOnCalibrationChange(t *testing.T) {
	var calls atomic.Int32
	now := time.Now().UTC()

	// Seed traffic module cache, alerts module cache, and today-traffic cache.
	firstTraffic, err := dashboardTrafficModuleCache.get(context.Background(), now, "test-cal-key", 5*time.Minute, func() (dashboardTrafficSummary, error) {
		return dashboardTrafficSummary{TodayUp: int64(calls.Add(1))}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), firstTraffic.TodayUp)

	storeDashboardTodayTraffic("2026-12-31", trafficledger.BeijingLocation, 0, []dashboardTrafficRankItem{{UUID: "node-a", Up: 0}})
	_, ok := loadCachedDashboardTodayTraffic("2026-12-31", trafficledger.BeijingLocation, 0, now)
	require.True(t, ok)

	// Invalidating calibration must clear dashboard module & today-traffic caches immediately.
	trafficledger.InvalidateCalibratedCycleCache()

	_, ok = loadCachedDashboardTodayTraffic("2026-12-31", trafficledger.BeijingLocation, 0, now)
	assert.False(t, ok, "today traffic cache must clear when calibration invalidates")

	secondTraffic, err := dashboardTrafficModuleCache.get(context.Background(), now.Add(time.Second), "test-cal-key", 5*time.Minute, func() (dashboardTrafficSummary, error) {
		return dashboardTrafficSummary{TodayUp: int64(calls.Add(1))}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, int64(2), secondTraffic.TodayUp, "dashboard traffic cache must reload after calibration invalidation")
}

func TestLoadDashboardDailyAdjustmentsHandlesNonBeijingTimezones(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.Client{}, &models.TrafficCalibrationAdjustment{}))

	// now = 2026-07-31 20:00 UTC = 2026-08-01 04:00 CST.
	// Calibration saved at now writes Day = "2026-08-01" (Beijing day).
	now := time.Date(2026, 7, 31, 20, 0, 0, 0, time.UTC)
	require.NoError(t, db.Create(&models.TrafficCalibrationAdjustment{
		CalibrationID: "tz-utc-1",
		Client:        "node-a",
		Cycle:         "2026-07-01",
		Day:           "2026-08-01",
		UpDelta:       500,
		DownDelta:     700,
		TargetUp:      500,
		TargetDown:    700,
		CreatedAt:     now,
	}).Error)

	// West-of-Beijing dashboard timezone (UTC): today is 2026-07-31, so Beijing
	// today ("2026-08-01") must fold into "2026-07-31" instead of showing 0.
	utcToday := dashboardDay(now, time.UTC)
	utcStart := utcToday.AddDate(0, 0, -29)
	utcAdjustments, err := loadDashboardDailyAdjustments(
		context.Background(), db, utcStart, utcToday.AddDate(0, 0, 1), utcToday, now, true,
	)
	require.NoError(t, err)
	assert.Equal(t, trafficledger.SignedUsage{Up: 500, Down: 700}, utcAdjustments["node-a\x002026-07-31"])

	// East-of-Beijing dashboard timezone (UTC+9): civil date 2026-08-01 00:00 JST
	// is 2026-07-31 23:00 CST; civil-date lookup must still find "2026-08-01".
	jst := time.FixedZone("Asia/Tokyo", 9*60*60)
	jstDay := time.Date(2026, 8, 1, 0, 0, 0, 0, jst)
	jstAdjustments, err := loadDashboardDailyAdjustments(
		context.Background(), db, jstDay, jstDay.AddDate(0, 0, 1), jstDay, now, true,
	)
	require.NoError(t, err)
	assert.Equal(t, trafficledger.SignedUsage{Up: 500, Down: 700}, jstAdjustments["node-a\x002026-08-01"])
}

func TestGetNodesLatestStatusAndTrafficAlertsIncludeOfflineCalibratedNodes(t *testing.T) {
	ctx := context.Background()
	store, err := metric.Open(ctx, metric.SQLite(
		fmt.Sprintf("file:rpc-cal-metrics-%d?mode=memory&cache=shared", time.Now().UnixNano()),
		metric.WithMaxOpenConns(1),
	))
	require.NoError(t, err)
	for _, name := range []string{
		metricstore.MetricNetTotalUp,
		metricstore.MetricNetTotalDown,
		metricstore.MetricTrafficUp,
		metricstore.MetricTrafficDown,
	} {
		require.NoError(t, store.CreateMetric(ctx, metric.Definition{Name: name, Type: metric.TypeGauge, Unit: "bytes", RetentionDays: 2}))
	}
	restoreStore := metricstore.SwapStoreForTest(store)
	t.Cleanup(func() {
		restoreStore()
		_ = store.Close()
	})

	db := dbcore.GetDBInstance()
	resetDay := time.Now().In(trafficledger.BeijingLocation).Day()
	visibleUUID, _, err := clients.CreateClientWithName("offline-visible")
	require.NoError(t, err)
	hiddenUUID, _, err := clients.CreateClientWithName("offline-hidden")
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = clients.DeleteClient(visibleUUID)
		_ = clients.DeleteClient(hiddenUUID)
		trafficledger.InvalidateCalibratedCycleCache()
	})
	_, err = clients.SaveClientForDispatch(map[string]any{
		"uuid":               visibleUUID,
		"traffic_limit":      int64(1000),
		"traffic_limit_type": "sum",
		"traffic_reset_day":  resetDay,
	})
	require.NoError(t, err)
	_, err = clients.SaveClientForDispatch(map[string]any{
		"uuid":               hiddenUUID,
		"hidden":             true,
		"traffic_limit":      int64(1000),
		"traffic_limit_type": "sum",
		"traffic_reset_day":  resetDay,
	})
	require.NoError(t, err)
	visible, err := clients.GetClientByUUID(visibleUUID)
	require.NoError(t, err)
	agent_runtime.DeleteLatestReport(visibleUUID)
	agent_runtime.DeleteLatestReport(hiddenUUID)

	now := time.Now().UTC()
	_, cycle, err := trafficledger.CurrentTrafficCycleFor(visible, now)
	require.NoError(t, err)
	today := trafficledger.BeijingDay(now).Format(time.DateOnly)
	require.NoError(t, db.Create(&models.TrafficCalibrationAdjustment{
		CalibrationID: "rpc-cal-vis-" + fmt.Sprint(time.Now().UnixNano()),
		Client:        visibleUUID,
		Cycle:         cycle,
		Day:           today,
		UpDelta:       600,
		DownDelta:     400,
		TargetUp:      600,
		TargetDown:    400,
		CreatedAt:     now,
	}).Error)
	require.NoError(t, db.Create(&models.TrafficCalibrationAdjustment{
		CalibrationID: "rpc-cal-hid-" + fmt.Sprint(time.Now().UnixNano()),
		Client:        hiddenUUID,
		Cycle:         cycle,
		Day:           today,
		UpDelta:       900,
		DownDelta:     100,
		TargetUp:      900,
		TargetDown:    100,
		CreatedAt:     now,
	}).Error)
	trafficledger.InvalidateCalibratedCycleCache()

	// Guest getNodesLatestStatus includes visible offline calibrated node and hides secret one.
	guestCtx := rpc.NewContextWithMeta(context.Background(), nil)
	res, rpcErr := getNodesLatestStatus(guestCtx, &rpc.JsonRpcRequest{
		Params: map[string]any{"compact": true},
	})
	require.Nil(t, rpcErr)
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	var statusMap map[string]struct {
		Online       bool  `json:"online"`
		NetTotalUp   int64 `json:"net_total_up"`
		NetTotalDown int64 `json:"net_total_down"`
	}
	require.NoError(t, json.Unmarshal(raw, &statusMap))
	visStatus, ok := statusMap[visibleUUID]
	require.True(t, ok, "offline calibrated visible node must be returned")
	assert.False(t, visStatus.Online)
	assert.Equal(t, int64(600), visStatus.NetTotalUp)
	assert.Equal(t, int64(400), visStatus.NetTotalDown)
	_, leaked := statusMap[hiddenUUID]
	assert.False(t, leaked, "hidden offline calibrated node must not leak to guest")

	// Single-UUID lookup also works for an offline calibrated node.
	singleRes, rpcErr := getNodesLatestStatus(guestCtx, &rpc.JsonRpcRequest{
		Params: map[string]any{"uuid": visibleUUID, "compact": true},
	})
	require.Nil(t, rpcErr)
	singleRaw, err := json.Marshal(singleRes)
	require.NoError(t, err)
	var singleStatus struct {
		NetTotalUp   int64 `json:"net_total_up"`
		NetTotalDown int64 `json:"net_total_down"`
	}
	require.NoError(t, json.Unmarshal(singleRaw, &singleStatus))
	assert.Equal(t, int64(600), singleStatus.NetTotalUp)
	assert.Equal(t, int64(400), singleStatus.NetTotalDown)

	// Dashboard traffic alerts include offline calibrated nodes over threshold.
	alertSummary := buildDashboardTrafficAlerts([]models.Client{visible}, nil, now)
	assert.Empty(t, alertSummary.Error)
	assert.Equal(t, 1, alertSummary.Current)
	assert.Equal(t, 1, alertSummary.AffectedNodes)
}
