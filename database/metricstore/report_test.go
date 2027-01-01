package metricstore

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/pkg/metric"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
)

func TestDashboardTrafficBatchMatchesPerClientSeries(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	start := time.Now().UTC().Truncate(time.Hour)
	end := start.Add(time.Hour)
	clients := []string{"node-a", "node-b"}
	points := make([]metric.Point, 0, len(clients)*12)
	for index, client := range clients {
		base := float64((index + 1) * 1000)
		points = append(points,
			metric.Point{MetricName: MetricNetTotalUp, EntityID: client, Timestamp: start.Add(-5 * time.Second), Value: base},
			metric.Point{MetricName: MetricNetTotalDown, EntityID: client, Timestamp: start.Add(-5 * time.Second), Value: base * 2},
		)
		for sample := 1; sample <= 2; sample++ {
			ts := start.Add(time.Duration(sample*10) * time.Second)
			points = append(points,
				metric.Point{MetricName: MetricNetTotalUp, EntityID: client, Timestamp: ts, Value: base + float64(sample*10)},
				metric.Point{MetricName: MetricNetTotalDown, EntityID: client, Timestamp: ts, Value: base*2 + float64(sample*20)},
				metric.Point{MetricName: MetricTrafficUp, EntityID: client, Timestamp: ts, Value: 10},
				metric.Point{MetricName: MetricTrafficDown, EntityID: client, Timestamp: ts, Value: 20},
			)
		}
	}
	if err := s.WriteBatch(ctx, points); err != nil {
		t.Fatalf("write dashboard traffic points: %v", err)
	}

	batch, baselines, err := GetTrafficRecordsByClientsAndTime(ctx, clients, start, end)
	if err != nil {
		t.Fatalf("query dashboard traffic batch: %v", err)
	}
	var legacy []models.Record
	for _, client := range clients {
		records, err := GetTrafficRecordsByClientAndTime(ctx, client, start, end)
		if err != nil {
			t.Fatalf("query legacy traffic for %s: %v", client, err)
		}
		legacy = append(legacy, records...)
		baseline := baselines[client]
		if baseline.NetTotalUp == 0 || baseline.NetTotalDown == 0 {
			t.Fatalf("missing baseline for %s: %#v", client, baseline)
		}
	}
	sortRecords(legacy)
	converted := make([]models.Record, 0, len(batch))
	for _, record := range batch {
		converted = append(converted, models.Record{
			Client: record.Client, Time: record.Time,
			NetTotalUp: record.NetTotalUp, NetTotalDown: record.NetTotalDown,
			TrafficUp: record.TrafficUp, TrafficDown: record.TrafficDown,
			TrafficUpSet: record.TrafficUpSet, TrafficDownSet: record.TrafficDownSet,
		})
	}
	if !reflect.DeepEqual(converted, legacy) {
		t.Fatalf("batch traffic differs from per-client result\nbatch=%#v\nlegacy=%#v", batch, legacy)
	}
}

func TestDashboardTrafficBatchMatchesPerClientAcrossDiscontinuities(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	start := time.Now().UTC().Truncate(time.Hour)
	end := start.Add(time.Hour)
	clients := []string{"reset", "interface-change", "missing"}
	points := []metric.Point{
		{MetricName: MetricNetTotalUp, EntityID: "reset", Timestamp: start.Add(-5 * time.Second), Value: 100},
		{MetricName: MetricNetTotalDown, EntityID: "reset", Timestamp: start.Add(-5 * time.Second), Value: 200},
		{MetricName: MetricNetTotalUp, EntityID: "reset", Timestamp: start.Add(10 * time.Second), Value: 150},
		{MetricName: MetricNetTotalDown, EntityID: "reset", Timestamp: start.Add(10 * time.Second), Value: 260},
		{MetricName: MetricTrafficUp, EntityID: "reset", Timestamp: start.Add(10 * time.Second), Value: 50},
		{MetricName: MetricTrafficDown, EntityID: "reset", Timestamp: start.Add(10 * time.Second), Value: 60},
		{MetricName: MetricNetTotalUp, EntityID: "reset", Timestamp: start.Add(20 * time.Second), Value: 20},
		{MetricName: MetricNetTotalDown, EntityID: "reset", Timestamp: start.Add(20 * time.Second), Value: 30},
		{MetricName: MetricTrafficUp, EntityID: "reset", Timestamp: start.Add(20 * time.Second), Value: 0},
		{MetricName: MetricTrafficDown, EntityID: "reset", Timestamp: start.Add(20 * time.Second), Value: 0},
		{MetricName: MetricNetTotalUp, EntityID: "reset", Timestamp: start.Add(30 * time.Second), Value: 35},
		{MetricName: MetricNetTotalDown, EntityID: "reset", Timestamp: start.Add(30 * time.Second), Value: 50},
		{MetricName: MetricTrafficUp, EntityID: "reset", Timestamp: start.Add(30 * time.Second), Value: 15},
		{MetricName: MetricTrafficDown, EntityID: "reset", Timestamp: start.Add(30 * time.Second), Value: 20},
		{MetricName: MetricNetTotalUp, EntityID: "interface-change", Timestamp: start.Add(-5 * time.Second), Value: 1_000},
		{MetricName: MetricNetTotalDown, EntityID: "interface-change", Timestamp: start.Add(-5 * time.Second), Value: 2_000},
		{MetricName: MetricNetTotalUp, EntityID: "interface-change", Timestamp: start.Add(10 * time.Second), Value: 1_010},
		{MetricName: MetricNetTotalDown, EntityID: "interface-change", Timestamp: start.Add(10 * time.Second), Value: 2_020},
		{MetricName: MetricTrafficUp, EntityID: "interface-change", Timestamp: start.Add(10 * time.Second), Value: 10},
		{MetricName: MetricTrafficDown, EntityID: "interface-change", Timestamp: start.Add(10 * time.Second), Value: 20},
		{MetricName: MetricNetTotalUp, EntityID: "interface-change", Timestamp: start.Add(20 * time.Second), Value: 9_000_000},
		{MetricName: MetricNetTotalDown, EntityID: "interface-change", Timestamp: start.Add(20 * time.Second), Value: 8_000_000},
		{MetricName: MetricTrafficUp, EntityID: "interface-change", Timestamp: start.Add(20 * time.Second), Value: 0},
		{MetricName: MetricTrafficDown, EntityID: "interface-change", Timestamp: start.Add(20 * time.Second), Value: 0},
	}
	if err := s.WriteBatch(ctx, points); err != nil {
		t.Fatalf("write discontinuity fixtures: %v", err)
	}

	batch, baselines, err := GetTrafficRecordsByClientsAndTime(ctx, clients, start, end)
	if err != nil {
		t.Fatalf("query dashboard traffic batch: %v", err)
	}
	var legacy []models.Record
	for _, client := range clients {
		records, err := GetTrafficRecordsByClientAndTime(ctx, client, start, end)
		if err != nil {
			t.Fatalf("query legacy traffic for %s: %v", client, err)
		}
		legacy = append(legacy, records...)
	}
	sortRecords(legacy)
	converted := make([]models.Record, 0, len(batch))
	for _, record := range batch {
		converted = append(converted, models.Record{
			Client: record.Client, Time: record.Time,
			NetTotalUp: record.NetTotalUp, NetTotalDown: record.NetTotalDown,
			TrafficUp: record.TrafficUp, TrafficDown: record.TrafficDown,
			TrafficUpSet: record.TrafficUpSet, TrafficDownSet: record.TrafficDownSet,
		})
	}
	if !reflect.DeepEqual(converted, legacy) {
		t.Fatalf("batch traffic differs across counter discontinuities\nbatch=%#v\nlegacy=%#v", batch, legacy)
	}
	if baselines["reset"].NetTotalUp != 100 || baselines["interface-change"].NetTotalDown != 2_000 {
		t.Fatalf("unexpected batch baselines: %#v", baselines)
	}
	if _, ok := baselines["missing"]; ok {
		t.Fatalf("missing node unexpectedly received a baseline: %#v", baselines["missing"])
	}
}

func useReportTestStore(t *testing.T, policy *metric.RollupPolicy) *metric.Store {
	t.Helper()
	ctx := context.Background()
	opts := []metric.Option{metric.WithMaxOpenConns(1)}
	if policy != nil {
		opts = append(opts, metric.WithRollupPolicy(*policy))
	}
	dsn := fmt.Sprintf("file:report-%d?mode=memory&cache=shared", time.Now().UnixNano())
	s, err := metric.Open(ctx, metric.SQLite(dsn, opts...))
	if err != nil {
		t.Fatalf("open metric store: %v", err)
	}
	if err := createMetricDefinitions(ctx, s); err != nil {
		_ = s.Close()
		t.Fatalf("create metric definitions: %v", err)
	}

	storeMu.Lock()
	previous := store
	store = s
	storeMu.Unlock()
	clearReportTrafficStates()
	t.Cleanup(func() {
		clearReportTrafficStates()
		storeMu.Lock()
		store = previous
		storeMu.Unlock()
		_ = s.Close()
	})
	return s
}

func TestWriteReportStoresRawMetricsAndResetAwareTraffic(t *testing.T) {
	ctx := context.Background()
	policy := defaultRollupPolicy()
	s := useReportTestStore(t, &policy)
	now := time.Now().UTC().Truncate(time.Minute)
	base := now.Add(-30 * time.Minute)

	report := v2.Report{
		UUID:        "node-a",
		UpdatedAt:   base,
		CPU:         v2.CPUReport{Usage: 12.5},
		Ram:         v2.RamReport{Used: 100, Total: 1000},
		Swap:        v2.RamReport{Used: 20, Total: 200},
		Load:        v2.LoadReport{Load1: 0.5},
		Disk:        v2.DiskReport{Used: 300, Total: 3000},
		Network:     v2.NetworkReport{Up: 3, Down: 4, TotalUp: 100, TotalDown: 200},
		Process:     7,
		Connections: v2.ConnectionsReport{TCP: 8, UDP: 9},
		GPU: &v2.GPUDetailReport{
			AverageUsage: 25,
			DetailedInfo: []v2.GPUDeviceInfo{{
				Name: "GPU 0", MemoryUsed: 400, MemoryTotal: 800, Utilization: 30, Temperature: 55,
			}},
		},
	}
	if _, err := WriteReport(ctx, report); err != nil {
		t.Fatalf("write first report: %v", err)
	}

	report.UpdatedAt = base.Add(3 * time.Second)
	report.Network.TotalUp = 150
	report.Network.TotalDown = 260
	if _, err := WriteReport(ctx, report); err != nil {
		t.Fatalf("write second report: %v", err)
	}

	report.UpdatedAt = base.Add(6 * time.Second)
	report.Network.TotalUp = 20
	report.Network.TotalDown = 30
	if _, err := WriteReport(ctx, report); err != nil {
		t.Fatalf("write reset report: %v", err)
	}

	assertMetricValues(t, s, MetricTrafficUp, report.UUID, base.Add(-time.Second), base.Add(time.Minute), []float64{0, 50, 0})
	assertMetricValues(t, s, MetricTrafficDown, report.UUID, base.Add(-time.Second), base.Add(time.Minute), []float64{0, 60, 0})
	assertMetricValues(t, s, MetricNetTotalUp, report.UUID, base.Add(-time.Second), base.Add(time.Minute), []float64{100, 150, 20})

	gpuPoints, err := s.Query(ctx, metric.Query{
		MetricName: MetricGPUDeviceUsage,
		EntityID:   report.UUID,
		Start:      base.Add(-time.Second),
		End:        base.Add(time.Minute),
		Tags:       map[string]string{"device_index": "0"},
		Order:      metric.OrderAsc,
	})
	if err != nil {
		t.Fatalf("query GPU points: %v", err)
	}
	if len(gpuPoints) != 3 || gpuPoints[0].Timestamp != base || gpuPoints[0].Tags["device_name"] != "GPU 0" {
		t.Fatalf("unexpected GPU points: %#v", gpuPoints)
	}

	if _, err := s.Compact(ctx, now); err != nil {
		t.Fatalf("compact reports: %v", err)
	}
	deleteReportTrafficState(report.UUID)
	report.UpdatedAt = now
	report.Network.TotalUp = 35
	report.Network.TotalDown = 50
	if _, err := WriteReport(ctx, report); err != nil {
		t.Fatalf("write after restoring rollup baseline: %v", err)
	}
	assertMetricValues(t, s, MetricTrafficUp, report.UUID, now.Add(-time.Second), now.Add(time.Second), []float64{15})
	assertMetricValues(t, s, MetricTrafficDown, report.UUID, now.Add(-time.Second), now.Add(time.Second), []float64{20})
}

func TestWriteReportRebasesTrafficAfterAgentRestart(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	base := time.Now().UTC().Truncate(time.Minute).Add(5 * time.Second)
	report := v2.Report{
		UUID:      "restarted-node",
		UpdatedAt: base,
		Uptime:    1000,
		Network:   v2.NetworkReport{TotalUp: 100, TotalDown: 200},
	}
	if _, err := WriteReport(ctx, report); err != nil {
		t.Fatalf("write first report: %v", err)
	}

	report.UpdatedAt = base.Add(3 * time.Second)
	report.Uptime = 1003
	report.Network.TotalUp = 150
	report.Network.TotalDown = 260
	if _, err := WriteReport(ctx, report); err != nil {
		t.Fatalf("write continuous report: %v", err)
	}

	report.UpdatedAt = base.Add(6 * time.Second)
	report.Uptime = 1
	report.Network.TotalUp = 155
	report.Network.TotalDown = 265
	if _, err := WriteReport(ctx, report); err != nil {
		t.Fatalf("write report after agent restart: %v", err)
	}

	report.UpdatedAt = base.Add(9 * time.Second)
	report.Uptime = 4
	report.Network.TotalUp = 180
	report.Network.TotalDown = 300
	if _, err := WriteReport(ctx, report); err != nil {
		t.Fatalf("write report after new baseline: %v", err)
	}

	assertMetricValues(t, s, MetricTrafficUp, report.UUID, base.Add(-time.Second), base.Add(time.Minute), []float64{0, 50, 0, 25})
	assertMetricValues(t, s, MetricTrafficDown, report.UUID, base.Add(-time.Second), base.Add(time.Minute), []float64{0, 60, 0, 35})
}

func TestWriteReportSkipsMetricsWithoutAgentData(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	timestamp := time.Now().UTC()
	if _, err := WriteReport(ctx, v2.Report{
		UUID: "node-without-gpu", UpdatedAt: timestamp,
	}); err != nil {
		t.Fatalf("write report: %v", err)
	}
	points, err := s.Query(ctx, metric.Query{
		MetricName: MetricGPU, EntityID: "node-without-gpu",
		Start: timestamp.Add(-time.Second), End: timestamp.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("query GPU metric: %v", err)
	}
	if len(points) != 0 {
		t.Fatalf("GPU metric was written without GPU data: %#v", points)
	}
}

func TestReportBatcherFlushesQueuedReports(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	StartReportBatcher()
	t.Cleanup(func() {
		if err := StopReportBatcher(ctx); err != nil {
			t.Errorf("stop report batcher: %v", err)
		}
	})

	base := time.Now().UTC().Truncate(time.Second)
	first := v2.Report{
		UUID:      "batched-node",
		UpdatedAt: base,
		CPU:       v2.CPUReport{Usage: 10},
		Network:   v2.NetworkReport{TotalUp: 100, TotalDown: 200},
	}
	second := first
	second.UpdatedAt = base.Add(3 * time.Second)
	second.CPU.Usage = 20
	second.Network.TotalUp = 150
	second.Network.TotalDown = 260

	if _, err := WriteReport(ctx, first); err != nil {
		t.Fatalf("queue first report: %v", err)
	}
	if _, err := WriteReport(ctx, second); err != nil {
		t.Fatalf("queue second report: %v", err)
	}
	points, err := s.Query(ctx, metric.Query{
		MetricName: MetricCPU,
		EntityID:   first.UUID,
		Start:      base.Add(-time.Second),
		End:        base.Add(time.Minute),
		Order:      metric.OrderAsc,
	})
	if err != nil {
		t.Fatalf("query before flush: %v", err)
	}
	if len(points) != 0 {
		t.Fatalf("queued reports were written before flush: %#v", points)
	}

	if err := FlushReportBatch(ctx); err != nil {
		t.Fatalf("flush report batch: %v", err)
	}
	assertMetricValues(t, s, MetricCPU, first.UUID, base.Add(-time.Second), base.Add(time.Minute), []float64{10, 20})
	assertMetricValues(t, s, MetricTrafficUp, first.UUID, base.Add(-time.Second), base.Add(time.Minute), []float64{0, 50})
	assertMetricValues(t, s, MetricTrafficDown, first.UUID, base.Add(-time.Second), base.Add(time.Minute), []float64{0, 60})
}

func TestFullReportQueueBlocksUntilFlushed(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	worker := &reportBatchWorker{
		queue:          make(chan v2.Report, 1),
		pingQueue:      make(chan queuedPingRecord, 1),
		requests:       make(chan reportBatchRequest, 1),
		flushNudge:     make(chan struct{}, 1),
		pingFlushNudge: make(chan struct{}, 1),
		stopCh:         make(chan struct{}),
		done:           make(chan struct{}),
	}
	reportBatcherMu.Lock()
	previous := reportBatcher
	reportBatcher = worker
	reportBatcherMu.Unlock()
	t.Cleanup(func() {
		_ = StopReportBatcher(ctx)
		reportBatcherMu.Lock()
		reportBatcher = previous
		reportBatcherMu.Unlock()
	})
	go worker.run()

	first := v2.Report{UUID: "queued-node", UpdatedAt: time.Now().UTC(), CPU: v2.CPUReport{Usage: 1}}
	second := v2.Report{UUID: "blocked-node", UpdatedAt: time.Now().UTC().Add(time.Second), CPU: v2.CPUReport{Usage: 2}}
	worker.queue <- first
	done := make(chan error, 1)
	go func() {
		done <- worker.enqueueReport(ctx, second)
	}()
	if err := FlushReportBatch(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("second enqueue: %v", err)
	}
	if err := FlushReportBatch(ctx); err != nil {
		t.Fatalf("flush second: %v", err)
	}
	assertMetricValues(t, s, MetricCPU, first.UUID, first.UpdatedAt.Add(-time.Second), second.UpdatedAt.Add(time.Second), []float64{1})
	assertMetricValues(t, s, MetricCPU, second.UUID, first.UpdatedAt.Add(-time.Second), second.UpdatedAt.Add(time.Second), []float64{2})
}

func TestReportsSurviveStopWhileQueueBlocked(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	worker := &reportBatchWorker{
		queue:          make(chan v2.Report, 1),
		pingQueue:      make(chan queuedPingRecord, 1),
		requests:       make(chan reportBatchRequest, 1),
		flushNudge:     make(chan struct{}, 1),
		pingFlushNudge: make(chan struct{}, 1),
		stopCh:         make(chan struct{}),
		done:           make(chan struct{}),
	}
	reportBatcherMu.Lock()
	previous := reportBatcher
	reportBatcher = worker
	reportBatcherMu.Unlock()
	t.Cleanup(func() {
		_ = StopReportBatcher(ctx)
		reportBatcherMu.Lock()
		reportBatcher = previous
		reportBatcherMu.Unlock()
	})
	go worker.run()

	first := v2.Report{UUID: "stop-queued", UpdatedAt: time.Now().UTC(), CPU: v2.CPUReport{Usage: 3}}
	second := v2.Report{UUID: "stop-blocked", UpdatedAt: time.Now().UTC().Add(time.Second), CPU: v2.CPUReport{Usage: 4}}
	worker.queue <- first
	done := make(chan error, 1)
	go func() {
		done <- worker.enqueueReport(ctx, second)
	}()
	if err := StopReportBatcher(ctx); err != nil {
		t.Fatalf("stop report batcher: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("blocked enqueue during stop: %v", err)
	}
	assertMetricValues(t, s, MetricCPU, first.UUID, first.UpdatedAt.Add(-time.Second), second.UpdatedAt.Add(time.Second), []float64{3})
	assertMetricValues(t, s, MetricCPU, second.UUID, first.UpdatedAt.Add(-time.Second), second.UpdatedAt.Add(time.Second), []float64{4})
}

func TestPingDoesNotWaitForQueuedReports(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	StartReportBatcher()
	t.Cleanup(func() {
		if err := StopReportBatcher(ctx); err != nil {
			t.Errorf("stop report batcher: %v", err)
		}
	})
	reportTime := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := WriteReport(ctx, v2.Report{
		UUID: "report-node", UpdatedAt: reportTime, CPU: v2.CPUReport{Usage: 9},
	}); err != nil {
		t.Fatalf("queue report: %v", err)
	}
	pingTime := reportTime.Add(time.Millisecond)
	if err := WritePingRecord(ctx, models.PingRecord{
		Client: "ping-ahead", TaskId: 3, Time: pingTime, Value: 8,
	}); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	reportBatcherMu.Lock()
	activeWorker := reportBatcher
	reportBatcherMu.Unlock()
	activeWorker.nudgePingFlush()
	var points []metric.Point
	deadline := time.Now().Add(2 * time.Second)
	for {
		var err error
		points, err = s.Query(ctx, metric.Query{
			MetricName: MetricPingLatency, EntityID: "ping-ahead",
			Start: pingTime.Add(-time.Second), End: pingTime.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("query ping: %v", err)
		}
		if len(points) == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(points) != 1 || points[0].Value != 8 {
		t.Fatalf("ping points = %#v, want one 8ms sample before reports flush", points)
	}
	reports, err := s.Query(ctx, metric.Query{
		MetricName: MetricCPU, EntityID: "report-node",
		Start: reportTime.Add(-time.Second), End: reportTime.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("query queued report: %v", err)
	}
	if len(reports) != 0 {
		t.Fatalf("queued report was written before its 5s batch: %#v", reports)
	}
}

func TestWritePingRecordBatchesAndFlushesDurably(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	now := time.Now().UTC().Truncate(time.Millisecond)

	// Without batcher running, WritePingRecord writes synchronously.
	if err := WritePingRecord(ctx, models.PingRecord{
		Client: "ping-direct", TaskId: 7, Time: now, Value: 9.5,
	}); err != nil {
		t.Fatalf("direct write ping: %v", err)
	}
	directPoints, err := s.Query(ctx, metric.Query{
		MetricName: MetricPingLatency, EntityID: "ping-direct",
		Start: now.Add(-time.Second), End: now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("query direct ping: %v", err)
	}
	if len(directPoints) != 1 || directPoints[0].Value != 9.5 {
		t.Fatalf("direct ping points = %#v, want one 9.5 sample", directPoints)
	}

	StartReportBatcher()
	t.Cleanup(func() {
		if err := StopReportBatcher(ctx); err != nil {
			t.Errorf("stop report batcher: %v", err)
		}
	})
	if err := WritePingRecord(ctx, models.PingRecord{
		Client: "ping-node", TaskId: 7, Time: now, Value: 12.5,
	}); err != nil {
		t.Fatalf("write batched ping: %v", err)
	}
	beforeFlush, err := s.Query(ctx, metric.Query{
		MetricName: MetricPingLatency, EntityID: "ping-node",
		Start: now.Add(-time.Second), End: now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("query ping before flush: %v", err)
	}
	if len(beforeFlush) != 0 {
		t.Fatalf("batched ping was written synchronously before flush: %#v", beforeFlush)
	}
	if err := FlushReportBatch(ctx); err != nil {
		t.Fatalf("flush report batch: %v", err)
	}
	points, err := s.Query(ctx, metric.Query{
		MetricName: MetricPingLatency, EntityID: "ping-node",
		Start: now.Add(-time.Second), End: now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("query ping after flush: %v", err)
	}
	if len(points) != 1 || points[0].Value != 12.5 {
		t.Fatalf("ping points = %#v, want one 12.5 sample after flush", points)
	}

	// Queued pings must also flush durably during StopReportBatcher.
	if err := WritePingRecord(ctx, models.PingRecord{
		Client: "ping-stop", TaskId: 7, Time: now.Add(time.Millisecond), Value: 15,
	}); err != nil {
		t.Fatalf("write ping before stop: %v", err)
	}
	if err := StopReportBatcher(ctx); err != nil {
		t.Fatalf("stop report batcher: %v", err)
	}
	stopPoints, err := s.Query(ctx, metric.Query{
		MetricName: MetricPingLatency, EntityID: "ping-stop",
		Start: now.Add(-time.Second), End: now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("query ping after stop: %v", err)
	}
	if len(stopPoints) != 1 || stopPoints[0].Value != 15 {
		t.Fatalf("stop ping points = %#v, want one 15 sample", stopPoints)
	}
}

func TestPingBatcherDropsBlockedRecordsAndPreventsAssignmentResurrection(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	StartReportBatcher()
	t.Cleanup(func() {
		if err := StopReportBatcher(ctx); err != nil {
			t.Errorf("stop report batcher: %v", err)
		}
	})
	now := time.Now().UTC().Truncate(time.Millisecond)
	assignment := PingAssignment{Client: "removed-client", TaskID: 42}

	// Enqueue a ping before the assignment is removed, plus a ping for a surviving client.
	if err := WritePingRecord(ctx, models.PingRecord{
		Client: assignment.Client, TaskId: assignment.TaskID, Time: now, Value: 11,
	}); err != nil {
		t.Fatalf("enqueue removed assignment ping: %v", err)
	}
	if err := WritePingRecord(ctx, models.PingRecord{
		Client: "kept-client", TaskId: assignment.TaskID, Time: now, Value: 22,
	}); err != nil {
		t.Fatalf("enqueue kept client ping: %v", err)
	}

	// Simulate EditPingTask + ProcessPendingCleanupJobs: block assignment, delete
	// its series, then unblock so future re-assignment works.
	staleEpoch, ok := capturePingWriteEpoch(models.PingRecord{Client: assignment.Client, TaskId: assignment.TaskID, Time: now, Value: 99})
	if !ok {
		t.Fatal("expected pre-delete assignment epoch capture to succeed")
	}
	BlockPingAssignmentWrites([]PingAssignment{assignment})
	if err := DeletePingRecordsByAssignments(ctx, []PingAssignment{assignment}); err != nil {
		UnblockPingAssignmentWrites([]PingAssignment{assignment})
		t.Fatalf("delete ping assignment: %v", err)
	}
	UnblockPingAssignmentWrites([]PingAssignment{assignment})

	// Even if a pre-delete goroutine finishes enqueuing its stale record AFTER
	// unblock, the epoch mismatch must still drop it without resurrection.
	reportBatcherMu.Lock()
	activeWorker := reportBatcher
	reportBatcherMu.Unlock()
	if err := activeWorker.enqueuePing(ctx, queuedPingRecord{
		record: models.PingRecord{Client: assignment.Client, TaskId: assignment.TaskID, Time: now.Add(time.Millisecond), Value: 99},
		epoch:  staleEpoch,
	}); err != nil {
		t.Fatalf("enqueue simulated late pre-delete ping: %v", err)
	}

	if err := FlushReportBatch(ctx); err != nil {
		t.Fatalf("flush after assignment unblock: %v", err)
	}
	removedPoints, err := s.Query(ctx, metric.Query{
		MetricName: MetricPingLatency, EntityID: assignment.Client,
		Tags:  map[string]string{"task_id": "42"},
		Start: now.Add(-time.Second), End: now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("query removed assignment: %v", err)
	}
	if len(removedPoints) != 0 {
		t.Fatalf("queued ping resurrected removed assignment after unblock: %#v", removedPoints)
	}
	keptPoints, err := s.Query(ctx, metric.Query{
		MetricName: MetricPingLatency, EntityID: "kept-client",
		Tags:  map[string]string{"task_id": "42"},
		Start: now.Add(-time.Second), End: now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("query kept client: %v", err)
	}
	if len(keptPoints) != 1 || keptPoints[0].Value != 22 {
		t.Fatalf("kept client points = %#v, want one 22 sample", keptPoints)
	}

	// Re-assigning the same (client, task) later must accept new pings cleanly.
	if err := WritePingRecord(ctx, models.PingRecord{
		Client: assignment.Client, TaskId: assignment.TaskID, Time: now.Add(2 * time.Millisecond), Value: 33,
	}); err != nil {
		t.Fatalf("write post-reassign ping: %v", err)
	}
	if err := FlushReportBatch(ctx); err != nil {
		t.Fatalf("flush post-reassign ping: %v", err)
	}
	reassignedPoints, err := s.Query(ctx, metric.Query{
		MetricName: MetricPingLatency, EntityID: assignment.Client,
		Tags:  map[string]string{"task_id": "42"},
		Start: now.Add(-time.Second), End: now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("query reassigned client: %v", err)
	}
	if len(reassignedPoints) != 1 || reassignedPoints[0].Value != 33 {
		t.Fatalf("reassigned client points = %#v, want one 33 sample", reassignedPoints)
	}

	// DeleteAllPingRecords must invalidate queued pre-clear pings so they cannot reappear.
	if err := WritePingRecord(ctx, models.PingRecord{
		Client: "clear-me", TaskId: 42, Time: now.Add(3 * time.Millisecond), Value: 44,
	}); err != nil {
		t.Fatalf("enqueue pre-clear ping: %v", err)
	}
	if err := DeleteAllPingRecords(ctx); err != nil {
		t.Fatalf("delete all ping records: %v", err)
	}
	if err := FlushReportBatch(ctx); err != nil {
		t.Fatalf("flush after clear all: %v", err)
	}
	clearedPoints, err := s.Query(ctx, metric.Query{
		MetricName: MetricPingLatency, EntityID: "clear-me",
		Start: now.Add(-time.Second), End: now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("query cleared ping: %v", err)
	}
	if len(clearedPoints) != 0 {
		t.Fatalf("pre-clear queued ping resurrected after DeleteAllPingRecords: %#v", clearedPoints)
	}
}

func TestWritePingRecordValidationAndBatchDeduplication(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	StartReportBatcher()
	t.Cleanup(func() {
		if err := StopReportBatcher(ctx); err != nil {
			t.Errorf("stop report batcher: %v", err)
		}
	})
	now := time.Now().UTC().Truncate(time.Millisecond)

	// Invalid records (including extreme floats that would overflow RoundLatencyMS
	// or rollup sumSq) must be rejected at enqueue time before entering pingQueue.
	for _, invalid := range []models.PingRecord{
		{Client: "", TaskId: 1, Time: now, Value: 10},
		{Client: "node-a", TaskId: 1, Value: 10},
		{Client: "node-a", TaskId: 1, Time: now, Value: math.NaN()},
		{Client: "node-a", TaskId: 1, Time: now, Value: math.Inf(1)},
		{Client: "node-a", TaskId: 1, Time: now, Value: 1e307},
		{Client: "node-a", TaskId: 1, Time: now, Value: 1e200},
		{Client: "node-a", TaskId: 1, Time: now, Value: maxPingLatencyMS + 1},
	} {
		if err := WritePingRecord(ctx, invalid); !errors.Is(err, metric.ErrInvalidArgument) {
			t.Fatalf("WritePingRecord(%#v) error = %v, want ErrInvalidArgument", invalid, err)
		}
	}

	// Arbitrary negative loss values must normalize to the V8 -1 sentinel.
	if err := WritePingRecord(ctx, models.PingRecord{Client: "loss-node", TaskId: 5, Time: now, Value: -1e300}); err != nil {
		t.Fatalf("write negative loss ping: %v", err)
	}
	if err := FlushReportBatch(ctx); err != nil {
		t.Fatalf("flush negative loss ping: %v", err)
	}
	assertMetricValues(t, s, MetricPingLatency, "loss-node", now.Add(-time.Second), now.Add(time.Second), []float64{-1})

	// Defense-in-depth: even if an invalid record enters a mixed batch alongside
	// an innocent node's valid ping, the innocent node must still persist cleanly.
	innocentRec := models.PingRecord{Client: "innocent-node", TaskId: 5, Time: now, Value: 12.5}
	innocentEpoch, ok := capturePingWriteEpoch(innocentRec)
	if !ok {
		t.Fatal("capture epoch for innocent ping")
	}
	poisonRec := models.PingRecord{Client: "poison-node", TaskId: 5, Time: now, Value: 1e307}
	poisonEpoch, _ := capturePingWriteEpoch(poisonRec)
	mixed := []queuedPingRecord{
		{record: poisonRec, epoch: poisonEpoch},
		{record: innocentRec, epoch: innocentEpoch},
	}
	if err := writePendingPings(ctx, &mixed); err != nil {
		t.Fatalf("writePendingPings on mixed batch: %v", err)
	}
	if len(mixed) != 0 {
		t.Fatalf("mixed pending slice was not drained: %#v", mixed)
	}
	assertMetricValues(t, s, MetricPingLatency, "innocent-node", now.Add(-time.Second), now.Add(time.Second), []float64{12.5})
	poisonPoints, err := s.Query(ctx, metric.Query{
		MetricName: MetricPingLatency, EntityID: "poison-node",
		Start: now.Add(-time.Second), End: now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("query poison node: %v", err)
	}
	if len(poisonPoints) != 0 {
		t.Fatalf("poison ping unexpectedly persisted: %#v", poisonPoints)
	}

	// Duplicate (client, task, timestamp) in the same batch must deduplicate keeping the last value.
	deduped := dedupPingRecords([]models.PingRecord{
		{Client: "dup-node", TaskId: 5, Time: now, Value: 10},
		{Client: "other-node", TaskId: 5, Time: now, Value: 20},
		{Client: "dup-node", TaskId: 5, Time: now, Value: 15},
	})
	if len(deduped) != 2 || deduped[0].Client != "other-node" || deduped[1].Client != "dup-node" || deduped[1].Value != 15 {
		t.Fatalf("dedupPingRecords = %#v", deduped)
	}
	if err := WritePingRecord(ctx, models.PingRecord{Client: "dup-node", TaskId: 5, Time: now, Value: 10}); err != nil {
		t.Fatalf("write first duplicate ping: %v", err)
	}
	if err := WritePingRecord(ctx, models.PingRecord{Client: "dup-node", TaskId: 5, Time: now, Value: 15}); err != nil {
		t.Fatalf("write second duplicate ping: %v", err)
	}
	if err := FlushReportBatch(ctx); err != nil {
		t.Fatalf("flush duplicate pings: %v", err)
	}
	assertMetricValues(t, s, MetricPingLatency, "dup-node", now.Add(-time.Second), now.Add(time.Second), []float64{15})
}

func TestStopReportBatcherConcurrentFlushAndMigrationCancel(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	StartReportBatcher()
	t.Cleanup(func() {
		_ = StopReportBatcher(context.Background())
	})

	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := WritePingRecord(ctx, models.PingRecord{Client: "mig-node", TaskId: 9, Time: now, Value: 7}); err != nil {
		t.Fatalf("enqueue ping before migration stop: %v", err)
	}

	// Simulate an active async store migration holding storeOperations exclusively.
	migrationCtx, cancelMigration := context.WithCancel(context.Background())
	migDone := make(chan struct{})
	if !storeOperations.TryAcquire() {
		t.Fatal("acquire storeOperations for simulated migration")
	}
	storeMigMu.Lock()
	storeMigCancel = cancelMigration
	storeMigDone = migDone
	storeMigMu.Unlock()
	go func() {
		<-migrationCtx.Done()
		storeOperations.Release()
		storeMigMu.Lock()
		storeMigCancel = nil
		storeMigDone = nil
		close(migDone)
		storeMigMu.Unlock()
	}()

	// Concurrent FlushReportBatch + dual StopReportBatcher must never deadlock.
	flushDone := make(chan error, 1)
	stop2Done := make(chan error, 1)
	go func() {
		flushDone <- FlushReportBatch(ctx)
	}()
	stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	go func() {
		stop2Done <- StopReportBatcher(stopCtx)
	}()
	if err := StopReportBatcher(stopCtx); err != nil {
		t.Fatalf("StopReportBatcher with active migration: %v", err)
	}
	if err := <-stop2Done; err != nil {
		t.Fatalf("second concurrent StopReportBatcher: %v", err)
	}
	if err := <-flushDone; err != nil && !errors.Is(err, ErrReportBatchStopped) {
		t.Fatalf("concurrent FlushReportBatch = %v, want nil or ErrReportBatchStopped", err)
	}
	if migrationCtx.Err() == nil {
		t.Fatal("expected StopReportBatcher to cancel active store migration")
	}
	assertMetricValues(t, s, MetricPingLatency, "mig-node", now.Add(-time.Second), now.Add(time.Second), []float64{7})

	// Restarting after stop must succeed (no zombie reportBatcher).
	StartReportBatcher()
	reportBatcherMu.Lock()
	restarted := reportBatcher != nil
	reportBatcherMu.Unlock()
	if !restarted {
		t.Fatal("StartReportBatcher after stop did not initialize a new worker")
	}
}

func TestStopReportBatcherCanceledContextDoesNotZombieOrDeadlock(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	StartReportBatcher()
	t.Cleanup(func() {
		_ = StopReportBatcher(context.Background())
	})
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := WritePingRecord(ctx, models.PingRecord{Client: "canceled-stop-node", TaskId: 1, Time: now, Value: 5}); err != nil {
		t.Fatalf("enqueue ping: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := StopReportBatcher(canceledCtx); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("StopReportBatcher(canceledCtx) = %v, want nil or context.Canceled", err)
	}

	// Follow-up stop with a live context must converge cleanly (never deadlock)
	// and must flush the queued ping before clearing reportBatcher.
	followCtx, followCancel := context.WithTimeout(ctx, 2*time.Second)
	defer followCancel()
	if err := StopReportBatcher(followCtx); err != nil {
		t.Fatalf("follow-up StopReportBatcher: %v", err)
	}
	assertMetricValues(t, s, MetricPingLatency, "canceled-stop-node", now.Add(-time.Second), now.Add(time.Second), []float64{5})

	// Worker must be cleared before StopReportBatcher returned so immediate restart succeeds.
	StartReportBatcher()
	reportBatcherMu.Lock()
	restarted := reportBatcher != nil
	reportBatcherMu.Unlock()
	if !restarted {
		t.Fatal("StartReportBatcher after canceled-context stop failed to create a new worker")
	}
}

func TestWritePendingReportsCapsBacklogOnPersistentError(t *testing.T) {
	storeMu.Lock()
	previous := store
	store = nil
	storeMu.Unlock()
	t.Cleanup(func() {
		storeMu.Lock()
		store = previous
		storeMu.Unlock()
	})

	now := time.Now().UTC()
	pending := make([]v2.Report, reportBatchQueueSize+128)
	for i := range pending {
		pending[i] = v2.Report{UUID: fmt.Sprintf("node-%d", i), UpdatedAt: now}
	}
	if err := writePendingReports(context.Background(), &pending); err == nil {
		t.Fatal("expected writePendingReports to fail when store is nil")
	}
	if len(pending) != reportBatchQueueSize {
		t.Fatalf("retained pending reports = %d, want capped at %d", len(pending), reportBatchQueueSize)
	}
	if pending[0].UUID != "node-128" || pending[len(pending)-1].UUID != fmt.Sprintf("node-%d", reportBatchQueueSize+127) {
		t.Fatalf("expected newest %d reports retained, got first=%s last=%s", reportBatchQueueSize, pending[0].UUID, pending[len(pending)-1].UUID)
	}

	// Filtering a blocked entity inside writeReportBatch must not mutate or
	// duplicate live entries in the caller's pending slice when the write fails.
	BlockEntityWrites("blocked-report-node")
	t.Cleanup(func() { UnblockEntityWrites("blocked-report-node") })
	mixed := []v2.Report{
		{UUID: "blocked-report-node", UpdatedAt: now},
		{UUID: "live-report-1", UpdatedAt: now},
		{UUID: "live-report-2", UpdatedAt: now},
	}
	if err := writePendingReports(context.Background(), &mixed); err == nil {
		t.Fatal("expected writePendingReports to fail when store is nil")
	}
	if len(mixed) != 3 || mixed[0].UUID != "blocked-report-node" || mixed[1].UUID != "live-report-1" || mixed[2].UUID != "live-report-2" {
		t.Fatalf("caller pending slice was mutated on write failure: %#v", mixed)
	}
}

func TestPingsSurviveStopWhileQueueBlocked(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	worker := &reportBatchWorker{
		queue:          make(chan v2.Report, 1),
		pingQueue:      make(chan queuedPingRecord, 1),
		requests:       make(chan reportBatchRequest, 1),
		flushNudge:     make(chan struct{}, 1),
		pingFlushNudge: make(chan struct{}, 1),
		stopCh:         make(chan struct{}),
		done:           make(chan struct{}),
	}
	reportBatcherMu.Lock()
	previous := reportBatcher
	reportBatcher = worker
	reportBatcherMu.Unlock()
	t.Cleanup(func() {
		_ = StopReportBatcher(ctx)
		reportBatcherMu.Lock()
		reportBatcher = previous
		reportBatcherMu.Unlock()
	})
	go worker.run()

	now := time.Now().UTC().Truncate(time.Millisecond)
	first := models.PingRecord{Client: "ping-stop-queued", TaskId: 1, Time: now, Value: 3}
	second := models.PingRecord{Client: "ping-stop-blocked", TaskId: 1, Time: now.Add(time.Millisecond), Value: 4}
	firstEpoch, _ := capturePingWriteEpoch(first)
	secondEpoch, _ := capturePingWriteEpoch(second)
	worker.pingQueue <- queuedPingRecord{record: first, epoch: firstEpoch}
	done := make(chan error, 1)
	go func() {
		done <- worker.enqueuePing(ctx, queuedPingRecord{record: second, epoch: secondEpoch})
	}()
	if err := StopReportBatcher(ctx); err != nil {
		t.Fatalf("stop report batcher: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("blocked ping enqueue during stop: %v", err)
	}
	assertMetricValues(t, s, MetricPingLatency, first.Client, now.Add(-time.Second), now.Add(time.Second), []float64{3})
	assertMetricValues(t, s, MetricPingLatency, second.Client, now.Add(-time.Second), now.Add(time.Second), []float64{4})
}

func TestConcurrentPingRecordsAllPersist(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	StartReportBatcher()
	t.Cleanup(func() {
		if err := StopReportBatcher(ctx); err != nil {
			t.Errorf("stop report batcher: %v", err)
		}
	})
	now := time.Now().UTC().Truncate(time.Millisecond)
	const n = 32
	errCh := make(chan error, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			errCh <- WritePingRecord(ctx, models.PingRecord{
				Client: fmt.Sprintf("ping-%d", i), TaskId: 1,
				Time: now.Add(time.Duration(i) * time.Millisecond), Value: float64(i),
			})
		}(i)
	}
	for i := 0; i < n; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("write ping: %v", err)
		}
	}
	if err := FlushReportBatch(ctx); err != nil {
		t.Fatalf("flush ping batch: %v", err)
	}
	for i := 0; i < n; i++ {
		points, err := s.Query(ctx, metric.Query{
			MetricName: MetricPingLatency, EntityID: fmt.Sprintf("ping-%d", i),
			Start: now.Add(-time.Second), End: now.Add(time.Minute),
		})
		if err != nil {
			t.Fatalf("query ping %d: %v", i, err)
		}
		if len(points) != 1 {
			t.Fatalf("ping %d points = %#v", i, points)
		}
	}
}

func TestDrainReportQueueUsesCurrentDepthAndHonorsLimit(t *testing.T) {
	empty := make(chan v2.Report, 8_192)
	if got := drainQueue(empty, 8_192); got != nil {
		t.Fatalf("empty queue drain = %#v, want nil", got)
	}
	if allocations := testing.AllocsPerRun(1_000, func() {
		_ = drainQueue(empty, 8_192)
	}); allocations != 0 {
		t.Fatalf("empty queue drain allocations = %v, want 0", allocations)
	}

	queue := make(chan v2.Report, 8_192)
	for _, uuid := range []string{"a", "b", "c"} {
		queue <- v2.Report{UUID: uuid}
	}
	got := drainQueue(queue, 2)
	if len(got) != 2 || cap(got) != 2 || got[0].UUID != "a" || got[1].UUID != "b" {
		t.Fatalf("limited queue drain = %#v (cap %d)", got, cap(got))
	}
	remaining := drainQueue(queue, 8_192)
	if len(remaining) != 1 || cap(remaining) != 1 || remaining[0].UUID != "c" {
		t.Fatalf("remaining queue drain = %#v (cap %d)", remaining, cap(remaining))
	}
}

func TestRecordReconstructionUsesMetricSpecificAggregation(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	base := time.Now().UTC().Truncate(time.Minute)
	entityID := "node-aggregation"
	points := []metric.Point{
		{MetricName: MetricCPU, EntityID: entityID, Timestamp: base.Add(time.Second), Value: 10},
		{MetricName: MetricCPU, EntityID: entityID, Timestamp: base.Add(2 * time.Second), Value: 30},
		{MetricName: MetricNetTotalUp, EntityID: entityID, Timestamp: base.Add(time.Second), Value: 100},
		{MetricName: MetricNetTotalUp, EntityID: entityID, Timestamp: base.Add(2 * time.Second), Value: 200},
		{MetricName: MetricTrafficUp, EntityID: entityID, Timestamp: base.Add(time.Second), Value: 10},
		{MetricName: MetricTrafficUp, EntityID: entityID, Timestamp: base.Add(2 * time.Second), Value: 20},
	}
	if err := s.WriteBatch(ctx, points); err != nil {
		t.Fatalf("write points: %v", err)
	}

	records, err := GetRecordsByClientAndTimeForLoadType(ctx, entityID, base, base.Add(time.Hour), "all")
	if err != nil {
		t.Fatalf("reconstruct records: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("records = %#v, want one bucket", records)
	}
	if records[0].Cpu != 20 || records[0].NetTotalUp != 200 || records[0].TrafficUp != 30 {
		t.Fatalf("unexpected aggregation result: %#v", records[0])
	}
}

func TestLoadMetricProjectionKeepsAverageAggregation(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	base := time.Now().UTC().Truncate(time.Hour)
	entityID := "node-load-projection"
	if err := s.WriteBatch(ctx, []metric.Point{
		{MetricName: MetricCPU, EntityID: entityID, Timestamp: base.Add(time.Second), Value: 10},
		{MetricName: MetricCPU, EntityID: entityID, Timestamp: base.Add(2 * time.Second), Value: 90},
		{MetricName: MetricRAM, EntityID: entityID, Timestamp: base.Add(time.Second), Value: 999},
	}); err != nil {
		t.Fatalf("write projected metrics: %v", err)
	}

	records, err := GetRecordsByClientAndTimeForLoadType(ctx, entityID, base, base.Add(48*time.Hour), "cpu")
	if err != nil {
		t.Fatalf("query CPU projection: %v", err)
	}
	if len(records) != 1 || records[0].Cpu != 50 {
		t.Fatalf("CPU projection = %#v, want average 50", records)
	}
	if records[0].Ram != 0 {
		t.Fatalf("CPU projection unexpectedly decoded RAM: %#v", records[0])
	}
}

func TestRecordPerEntityMaxPointsUsesBoundedOversampling(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	tests := []struct {
		name       string
		maxPoints  int
		entities   int
		wantPoints int
	}{
		{name: "five nodes preserve full resolution", maxPoints: 4000, entities: 5, wantPoints: 500},
		{name: "eighty nodes avoid forty thousand temporary rows", maxPoints: 4000, entities: 80, wantPoints: 100},
		{name: "very large fleets keep a useful floor", maxPoints: 4000, entities: 800, wantPoints: 16},
		{name: "unlimited keeps compatibility limit", maxPoints: -1, entities: 80, wantPoints: 500},
		{name: "largest budget does not overflow", maxPoints: maxInt, entities: 1, wantPoints: 500},
		{name: "largest fleet count does not overflow", maxPoints: maxInt, entities: maxInt, wantPoints: 16},
	}
	for _, item := range tests {
		t.Run(item.name, func(t *testing.T) {
			if got := recordPerEntityMaxPoints(item.maxPoints, item.entities); got != item.wantPoints {
				t.Fatalf("recordPerEntityMaxPoints(%d, %d) = %d, want %d", item.maxPoints, item.entities, got, item.wantPoints)
			}
		})
	}
}

func TestRecordClientMaxPointsPreservesLegacyCap(t *testing.T) {
	tests := []struct {
		input int
		want  int
	}{
		{input: -1, want: 500},
		{input: 100, want: 100},
		{input: 500, want: 500},
		{input: 4000, want: 500},
	}
	for _, item := range tests {
		if got := recordClientMaxPoints(item.input); got != item.want {
			t.Fatalf("recordClientMaxPoints(%d) = %d, want %d", item.input, got, item.want)
		}
	}
}

func TestTrafficCounterDelta(t *testing.T) {
	tests := []struct {
		name     string
		current  int64
		previous int64
		want     int64
	}{
		{name: "previous zero", current: 120, previous: 0, want: 120},
		{name: "monotonic counter", current: 250, previous: 200, want: 50},
		{name: "unchanged counter", current: 100, previous: 100, want: 0},
		{name: "counter reset", current: 15, previous: 250, want: 0},
		{name: "negative current", current: -1, previous: 100, want: 0},
		{name: "negative previous", current: 15, previous: -1, want: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := TrafficCounterDelta(test.current, test.previous); got != test.want {
				t.Fatalf("TrafficCounterDelta(%d, %d) = %d, want %d", test.current, test.previous, got, test.want)
			}
		})
	}
}

func TestReportTrafficCounterDeltaRejectsUnexplainedPositiveJump(t *testing.T) {
	const gib = int64(1024 * 1024 * 1024)
	const mib = int64(1024 * 1024)

	if got := ReportTrafficCounterDelta(2*gib, gib, 0, 3*time.Second); got != 0 {
		t.Fatalf("unexplained positive jump = %d, want 0", got)
	}
	if got := ReportTrafficCounterDelta(2*gib, gib, 300*mib, time.Second); got != gib {
		t.Fatalf("rate-supported positive jump = %d, want %d", got, gib)
	}
	if got := ReportTrafficCounterDelta(gib/2, gib, 300*mib, time.Second); got != 0 {
		t.Fatalf("counter decrease = %d, want 0", got)
	}
	// After a longer disconnect gap (e.g. 2 min), legitimate traffic whose transfer
	// finished before reconnect (current rate = 0) should be preserved, while a huge
	// unrelated counter jump is still rejected.
	if got := ReportTrafficCounterDelta(gib+500*mib, gib, 0, 2*time.Minute); got != 500*mib {
		t.Fatalf("long-gap reconnect traffic = %d, want %d", got, 500*mib)
	}
	if got := ReportTrafficCounterDelta(gib+20*gib, gib, 0, 2*time.Minute); got != 0 {
		t.Fatalf("long-gap bogus jump = %d, want 0", got)
	}
	// Extreme elapsed durations must never overflow and must stay capped by long-gap max allowance.
	if got := reportTrafficDeltaUpperBound(0, math.MaxInt64); got != reportTrafficLongGapMaxAllowance {
		t.Fatalf("max-duration upper bound = %d, want %d", got, reportTrafficLongGapMaxAllowance)
	}
}

func TestWriteReportPreservesBurstEndingRightBeforeSample(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	const mib = int64(1024 * 1024)
	base := time.Date(2026, 7, 17, 10, 0, 0, 0, time.UTC)

	// Report 1: active 100 MiB/s transfer.
	_, err := WriteReport(ctx, v2.Report{
		UUID:      "burst-node",
		UpdatedAt: base,
		Uptime:    1000,
		Network:   v2.NetworkReport{Up: 100 * mib, Down: 100 * mib, TotalUp: 100 * mib, TotalDown: 100 * mib},
	})
	if err != nil {
		t.Fatalf("write report 1: %v", err)
	}

	// Report 2 (3s later): 250 MiB transferred during the interval, then transfer ended
	// right before sampling so instantaneous Up/Down dropped to 0.
	_, err = WriteReport(ctx, v2.Report{
		UUID:      "burst-node",
		UpdatedAt: base.Add(3 * time.Second),
		Uptime:    1003,
		Network:   v2.NetworkReport{Up: 0, Down: 0, TotalUp: 350 * mib, TotalDown: 350 * mib},
	})
	if err != nil {
		t.Fatalf("write report 2: %v", err)
	}

	assertMetricValues(t, s, MetricTrafficUp, "burst-node", base.Add(-time.Second), base.Add(5*time.Second), []float64{0, float64(250 * mib)})
	assertMetricValues(t, s, MetricTrafficDown, "burst-node", base.Add(-time.Second), base.Add(5*time.Second), []float64{0, float64(250 * mib)})
}

func TestWriteReportNormalizesReceiveTimeToUTC(t *testing.T) {
	ctx := context.Background()
	s := useReportTestStore(t, nil)
	local := time.FixedZone("UTC+8", 8*60*60)
	receiveTime := time.Date(2026, 7, 17, 9, 30, 0, 123456789, local)
	report := v2.Report{
		UUID:      "utc-report",
		UpdatedAt: receiveTime,
		CPU:       v2.CPUReport{Usage: 10},
		Network:   v2.NetworkReport{TotalUp: 1, TotalDown: 2},
	}

	saved, err := WriteReport(ctx, report)
	if err != nil {
		t.Fatalf("write report: %v", err)
	}
	if !saved.UpdatedAt.Equal(receiveTime) || saved.UpdatedAt.Location() != time.UTC {
		t.Fatalf("saved receive time = %s (%s), want UTC", saved.UpdatedAt, saved.UpdatedAt.Location())
	}
	points, err := s.Query(ctx, metric.Query{
		MetricName: MetricCPU,
		EntityID:   report.UUID,
		Start:      receiveTime.Add(-time.Nanosecond),
		End:        receiveTime.Add(time.Nanosecond),
	})
	if err != nil {
		t.Fatalf("query stored point: %v", err)
	}
	if len(points) != 1 || points[0].Timestamp.Location() != time.UTC || points[0].Timestamp.Nanosecond() != 123456789 {
		t.Fatalf("stored points = %#v, want one UTC nanosecond point", points)
	}
}

func assertMetricValues(t *testing.T, s *metric.Store, metricName, entityID string, start, end time.Time, want []float64) {
	t.Helper()
	points, err := s.Query(context.Background(), metric.Query{
		MetricName: metricName,
		EntityID:   entityID,
		Start:      start,
		End:        end,
		Order:      metric.OrderAsc,
	})
	if err != nil {
		t.Fatalf("query %s: %v", metricName, err)
	}
	if len(points) != len(want) {
		t.Fatalf("%s point count = %d, want %d: %#v", metricName, len(points), len(want), points)
	}
	for i := range want {
		if points[i].Value != want[i] {
			t.Fatalf("%s point %d = %v, want %v", metricName, i, points[i].Value, want[i])
		}
	}
}
