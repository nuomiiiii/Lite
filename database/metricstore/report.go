package metricstore

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	logger "github.com/nuomiiiii/lite/utils/log"

	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/pkg/metric"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
)

type reportTrafficState struct {
	mu sync.Mutex

	reportTrafficValues
}

type reportTrafficValues struct {
	initialized  bool
	timestamp    time.Time
	hasUp        bool
	totalUp      int64
	lastUpRate   int64
	hasDown      bool
	totalDown    int64
	lastDownRate int64
	hasUptime    bool
	uptime       int64
}

var reportTrafficStates sync.Map

const (
	reportBatchInterval              = 5 * time.Second
	pingBatchInterval                = 2 * time.Second
	reportBatchQueueSize             = 512
	pingBatchQueueSize               = 4096
	pingBatchMaxFlushSize            = 500
	reportBatchWriteTimeout          = 10 * time.Second
	reportTrafficRateMultiplier      = int64(4)
	reportTrafficRateAllowance       = int64(64 * 1024 * 1024)
	reportTrafficLongGapThreshold    = 15 * time.Second
	reportTrafficLongGapBytesPerSec  = int64(16 * 1024 * 1024)
	reportTrafficLongGapMaxAllowance = int64(64 * 1024 * 1024 * 1024)
)

var (
	reportBatcherMu sync.Mutex
	reportBatcher   *reportBatchWorker
)

var (
	ErrReportBatchStopped = errors.New("metric report batcher is stopped")
)

type reportBatchRequest struct {
	ctx  context.Context
	done chan error
}

type queuedPingRecord struct {
	record models.PingRecord
	epoch  pingWriteEpoch
}

type reportBatchWorker struct {
	mu             sync.Mutex
	queue          chan v2.Report
	pingQueue      chan queuedPingRecord
	requests       chan reportBatchRequest
	flushNudge     chan struct{}
	pingFlushNudge chan struct{}
	stopCh         chan struct{}
	done           chan struct{}
	reportInflight atomic.Int64
	pingInflight   atomic.Int64
	stopping       bool
	stopErr        error
}

// StartReportBatcher starts the shared report and ping batch writer.
func StartReportBatcher() {
	reportBatcherMu.Lock()
	defer reportBatcherMu.Unlock()
	if reportBatcher != nil {
		return
	}
	worker := &reportBatchWorker{
		queue:          make(chan v2.Report, reportBatchQueueSize),
		pingQueue:      make(chan queuedPingRecord, pingBatchQueueSize),
		requests:       make(chan reportBatchRequest, 1),
		flushNudge:     make(chan struct{}, 1),
		pingFlushNudge: make(chan struct{}, 1),
		stopCh:         make(chan struct{}),
		done:           make(chan struct{}),
	}
	reportBatcher = worker
	go worker.run()
}

// StopReportBatcher stops the report writer after flushing all queued reports
// and ping records. Signaling via stopCh is atomic and non-blocking so a
// canceled caller context can never leave a zombie worker behind.
func StopReportBatcher(ctx context.Context) error {
	reportBatcherMu.Lock()
	worker := reportBatcher
	if worker == nil {
		reportBatcherMu.Unlock()
		return nil
	}
	worker.mu.Lock()
	alreadyStopping := worker.stopping
	if !alreadyStopping {
		worker.stopping = true
		close(worker.stopCh)
	}
	worker.mu.Unlock()
	reportBatcherMu.Unlock()

	if !alreadyStopping {
		if err := stopStoreMigration(ctx, false); err != nil {
			logger.Warnf("metricstore", "Failed to cancel active store migration before stopping metric report batcher: %v", err)
		}
	}

	select {
	case <-worker.done:
		return worker.stopErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// FlushReportBatch synchronously flushes queued load reports and ping records.
func FlushReportBatch(ctx context.Context) error {
	reportBatcherMu.Lock()
	worker := reportBatcher
	reportBatcherMu.Unlock()
	if worker == nil {
		return nil
	}
	request := reportBatchRequest{ctx: ctx, done: make(chan error, 1)}
	worker.mu.Lock()
	stopping := worker.stopping
	worker.mu.Unlock()
	if stopping {
		return ErrReportBatchStopped
	}
	select {
	case worker.requests <- request:
	case <-worker.done:
		return ErrReportBatchStopped
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-request.done:
		return err
	case <-worker.done:
		return ErrReportBatchStopped
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WriteReport persists one agent report as raw metric points sharing the same
// server receive time. Traffic deltas are derived from the previous counters
// and stored alongside the raw counters so they remain summable after rollup.
func WriteReport(ctx context.Context, report v2.Report) (v2.Report, error) {
	if report.UUID == "" {
		return v2.Report{}, fmt.Errorf("report UUID is required")
	}
	if report.UpdatedAt.IsZero() {
		return v2.Report{}, fmt.Errorf("report receive time is required")
	}
	if EntityWritesBlocked(report.UUID) {
		return v2.Report{}, ErrMetricWriteBlocked
	}
	report.UpdatedAt = report.UpdatedAt.UTC()
	if GetStore() == nil {
		return v2.Report{}, fmt.Errorf("metric store not enabled")
	}

	reportBatcherMu.Lock()
	worker := reportBatcher
	reportBatcherMu.Unlock()
	if worker != nil {
		if err := worker.enqueueReport(ctx, report); err != nil {
			return v2.Report{}, err
		}
		return report, nil
	}

	saved, err := writeReportBatch(ctx, []v2.Report{report})
	if err != nil {
		return v2.Report{}, err
	}
	if len(saved) == 0 {
		return v2.Report{}, ErrMetricWriteBlocked
	}
	return saved[0], nil
}

func (w *reportBatchWorker) enqueueReport(ctx context.Context, report v2.Report) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w.mu.Lock()
	if w.stopping {
		w.mu.Unlock()
		_, err := writeReportBatch(ctx, []v2.Report{report})
		return err
	}
	select {
	case <-w.done:
		w.mu.Unlock()
		_, err := writeReportBatch(ctx, []v2.Report{report})
		return err
	default:
	}
	w.reportInflight.Add(1)
	w.mu.Unlock()
	defer w.reportInflight.Add(-1)
	select {
	case w.queue <- report:
		if len(w.queue)*4 >= cap(w.queue)*3 {
			w.nudgeFlush()
		}
		return nil
	default:
	}
	w.nudgeFlush()
	select {
	case w.queue <- report:
		return nil
	case <-w.done:
		_, err := writeReportBatch(ctx, []v2.Report{report})
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *reportBatchWorker) enqueuePing(ctx context.Context, item queuedPingRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w.mu.Lock()
	if w.stopping {
		w.mu.Unlock()
		return writePingRecords(ctx, []queuedPingRecord{item})
	}
	select {
	case <-w.done:
		w.mu.Unlock()
		return writePingRecords(ctx, []queuedPingRecord{item})
	default:
	}
	w.pingInflight.Add(1)
	w.mu.Unlock()
	defer w.pingInflight.Add(-1)
	select {
	case w.pingQueue <- item:
		nudgeAt := pingBatchMaxFlushSize
		if q := cap(w.pingQueue) * 3 / 4; q > 0 && q < nudgeAt {
			nudgeAt = q
		}
		if len(w.pingQueue) >= nudgeAt {
			w.nudgePingFlush()
		}
		return nil
	default:
	}
	w.nudgePingFlush()
	select {
	case w.pingQueue <- item:
		return nil
	case <-w.done:
		return writePingRecords(ctx, []queuedPingRecord{item})
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *reportBatchWorker) nudgeFlush() {
	select {
	case w.flushNudge <- struct{}{}:
	default:
	}
}

func (w *reportBatchWorker) nudgePingFlush() {
	select {
	case w.pingFlushNudge <- struct{}{}:
	default:
	}
}

func (w *reportBatchWorker) run() {
	defer func() {
		reportBatcherMu.Lock()
		if reportBatcher == w {
			reportBatcher = nil
		}
		reportBatcherMu.Unlock()
		close(w.done)
	}()

	reportTicker := time.NewTicker(reportBatchInterval)
	defer reportTicker.Stop()
	pingTicker := time.NewTicker(pingBatchInterval)
	defer pingTicker.Stop()

	var pending []v2.Report
	var pendingPings []queuedPingRecord
	flushReports := func(ctx context.Context) error {
		pending = append(pending, drainQueue(w.queue, cap(w.queue))...)
		return writePendingReports(ctx, &pending)
	}
	flushPings := func(ctx context.Context) error {
		pendingPings = append(pendingPings, drainQueue(w.pingQueue, cap(w.pingQueue))...)
		return writePendingPings(ctx, &pendingPings)
	}
	shutdownFlush := func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), reportBatchWriteTimeout)
		defer cancel()
		var pingErr, reportErr error
		for {
			if pingErr == nil {
				pingErr = flushPings(stopCtx)
			} else {
				_ = drainQueue(w.pingQueue, cap(w.pingQueue))
			}
			if reportErr == nil {
				reportErr = flushReports(stopCtx)
			} else {
				_ = drainQueue(w.queue, cap(w.queue))
			}
			w.mu.Lock()
			idle := w.pingInflight.Load() == 0 && len(w.pingQueue) == 0 &&
				w.reportInflight.Load() == 0 && len(w.queue) == 0
			if idle {
				w.mu.Unlock()
				break
			}
			w.mu.Unlock()
			runtime.Gosched()
		}
		err := errors.Join(pingErr, reportErr)
		if err != nil {
			logger.Errorf("metricstore", "failed to flush metric report batch during shutdown: %v", err)
		}
		w.stopErr = err
	}

	for {
		select {
		case <-w.stopCh:
			shutdownFlush()
			return
		default:
		}
		select {
		case <-w.stopCh:
			shutdownFlush()
			return
		case request := <-w.requests:
			pingErr := flushPings(request.ctx)
			reportErr := flushReports(request.ctx)
			request.done <- errors.Join(pingErr, reportErr)
		case <-w.pingFlushNudge:
			if err := flushPings(context.Background()); err != nil {
				logger.Errorf("metricstore", "failed to flush metric ping batch: %v", err)
			}
		case <-pingTicker.C:
			if err := flushPings(context.Background()); err != nil {
				logger.Errorf("metricstore", "failed to flush metric ping batch: %v", err)
			}
		case <-w.flushNudge:
			if err := flushReports(context.Background()); err != nil {
				logger.Errorf("metricstore", "failed to flush metric report batch: %v", err)
			}
		case <-reportTicker.C:
			if err := flushReports(context.Background()); err != nil {
				logger.Errorf("metricstore", "failed to flush metric report batch: %v", err)
			}
		}
	}
}

func drainQueue[T any](queue <-chan T, limit int) []T {
	if limit <= 0 {
		return nil
	}
	capacity := len(queue)
	if capacity == 0 {
		return nil
	}
	if capacity > limit {
		capacity = limit
	}
	items := make([]T, 0, capacity)
	for len(items) < limit {
		select {
		case item := <-queue:
			items = append(items, item)
		default:
			return items
		}
	}
	return items
}

func writePendingPings(ctx context.Context, pending *[]queuedPingRecord) error {
	if len(*pending) == 0 {
		return nil
	}
	for len(*pending) > 0 {
		batchSize := len(*pending)
		if batchSize > pingBatchMaxFlushSize {
			batchSize = pingBatchMaxFlushSize
		}
		chunk := (*pending)[:batchSize]
		writeCtx, cancel := context.WithTimeout(ctx, reportBatchWriteTimeout)
		err := writePingRecords(writeCtx, chunk)
		cancel()
		if err != nil && !errors.Is(err, ErrMetricWriteBlocked) {
			if errors.Is(err, metric.ErrInvalidArgument) {
				// Isolate invalid record(s) without discarding innocent clients or swallowing transient errors.
				for i, item := range chunk {
					itemCtx, itemCancel := context.WithTimeout(ctx, reportBatchWriteTimeout)
					itemErr := writePingRecords(itemCtx, []queuedPingRecord{item})
					itemCancel()
					if itemErr == nil || errors.Is(itemErr, ErrMetricWriteBlocked) {
						continue
					}
					if errors.Is(itemErr, metric.ErrInvalidArgument) {
						logger.Errorf("metricstore", "dropping invalid metric ping record (client=%s task=%d): %v", item.record.Client, item.record.TaskId, itemErr)
						continue
					}
					*pending = (*pending)[i:]
					if len(*pending) > pingBatchQueueSize {
						*pending = append([]queuedPingRecord(nil), (*pending)[len(*pending)-pingBatchQueueSize:]...)
					}
					return itemErr
				}
				*pending = (*pending)[batchSize:]
				continue
			}
			// Cap retained backlog on persistent write errors so memory cannot grow unbounded.
			if len(*pending) > pingBatchQueueSize {
				*pending = append([]queuedPingRecord(nil), (*pending)[len(*pending)-pingBatchQueueSize:]...)
			}
			return err
		}
		*pending = (*pending)[batchSize:]
	}
	*pending = nil
	return nil
}

func writePendingReports(ctx context.Context, pending *[]v2.Report) error {
	if len(*pending) == 0 {
		return nil
	}
	for len(*pending) > 0 {
		batchSize := len(*pending)
		if batchSize > reportBatchQueueSize {
			batchSize = reportBatchQueueSize
		}
		writeCtx, cancel := context.WithTimeout(ctx, reportBatchWriteTimeout)
		_, err := writeReportBatch(writeCtx, (*pending)[:batchSize])
		cancel()
		if err != nil {
			// Cap retained backlog on persistent write errors so memory cannot grow unbounded.
			if len(*pending) > reportBatchQueueSize {
				*pending = append([]v2.Report(nil), (*pending)[len(*pending)-reportBatchQueueSize:]...)
			}
			return err
		}
		*pending = (*pending)[batchSize:]
	}
	*pending = nil
	return nil
}

func writeReportBatch(ctx context.Context, reports []v2.Report) ([]v2.Report, error) {
	if len(reports) == 0 {
		return nil, nil
	}
	prepared := make([]v2.Report, 0, len(reports))
	for _, report := range reports {
		if !EntityWritesBlocked(report.UUID) {
			prepared = append(prepared, report)
		}
	}
	if len(prepared) == 0 {
		return nil, nil
	}
	if err := storeOperations.AcquireShared(ctx); err != nil {
		return nil, fmt.Errorf("wait for metric store operation before writing reports: %w", err)
	}
	defer storeOperations.ReleaseShared()
	active := prepared[:0]
	for _, report := range prepared {
		if !EntityWritesBlocked(report.UUID) {
			active = append(active, report)
		}
	}
	prepared = active
	if len(prepared) == 0 {
		return nil, nil
	}

	s := GetStore()
	if s == nil {
		return nil, fmt.Errorf("metric store not enabled")
	}

	points := make([]metric.Point, 0, len(prepared)*20)
	pendingStates := make(map[*reportTrafficState]reportTrafficValues)
	for i, report := range prepared {
		stateValue, _ := reportTrafficStates.LoadOrStore(report.UUID, &reportTrafficState{})
		state := stateValue.(*reportTrafficState)
		values, ok := pendingStates[state]
		if !ok {
			state.mu.Lock()
			values = state.reportTrafficValues
			state.mu.Unlock()
		}
		if !values.initialized {
			totalUp, upTime, hasUp, err := latestReportCounter(ctx, s, MetricNetTotalUp, report.UUID, report.UpdatedAt)
			if err == nil {
				values.totalUp = totalUp
				values.hasUp = hasUp
				if hasUp && upTime.After(values.timestamp) {
					values.timestamp = upTime
				}
			} else if ctx.Err() == nil {
				logger.Errorf("metricstore", "failed to restore previous upload counter for %s: %v", report.UUID, err)
			}
			totalDown, downTime, hasDown, err := latestReportCounter(ctx, s, MetricNetTotalDown, report.UUID, report.UpdatedAt)
			if err == nil {
				values.totalDown = totalDown
				values.hasDown = hasDown
				if hasDown && downTime.After(values.timestamp) {
					values.timestamp = downTime
				}
			} else if ctx.Err() == nil {
				logger.Errorf("metricstore", "failed to restore previous download counter for %s: %v", report.UUID, err)
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			values.initialized = true
		}

		if !values.timestamp.IsZero() && !report.UpdatedAt.After(values.timestamp) {
			report.UpdatedAt = values.timestamp.Add(time.Nanosecond)
		}
		elapsed := report.UpdatedAt.Sub(values.timestamp)
		agentRestart := values.hasUptime && report.Uptime < values.uptime
		carryPrevRate := elapsed > 0 && elapsed <= reportTrafficLongGapThreshold
		effectiveUpRate := report.Network.Up
		if carryPrevRate && values.lastUpRate > effectiveUpRate {
			effectiveUpRate = values.lastUpRate
		}
		effectiveDownRate := report.Network.Down
		if carryPrevRate && values.lastDownRate > effectiveDownRate {
			effectiveDownRate = values.lastDownRate
		}
		trafficUp := int64(0)
		if values.hasUp && !agentRestart {
			trafficUp = ReportTrafficCounterDelta(report.Network.TotalUp, values.totalUp, effectiveUpRate, elapsed)
		}
		trafficDown := int64(0)
		if values.hasDown && !agentRestart {
			trafficDown = ReportTrafficCounterDelta(report.Network.TotalDown, values.totalDown, effectiveDownRate, elapsed)
		}
		points = append(points, reportMetricPoints(report, trafficUp, trafficDown)...)
		values.timestamp = report.UpdatedAt
		values.hasUp = true
		values.totalUp = report.Network.TotalUp
		values.lastUpRate = report.Network.Up
		values.hasDown = true
		values.totalDown = report.Network.TotalDown
		values.lastDownRate = report.Network.Down
		values.hasUptime = true
		values.uptime = report.Uptime
		pendingStates[state] = values
		prepared[i] = report
	}

	if err := s.WriteBatch(ctx, points); err != nil {
		return nil, err
	}
	for state, values := range pendingStates {
		state.mu.Lock()
		state.reportTrafficValues = values
		state.mu.Unlock()
	}
	return prepared, nil
}

const maxDistinctGPUDeviceNamesPerEntity = 32

var (
	gpuDeviceNameCacheMu sync.Mutex
	gpuDeviceNameCache   = make(map[string]map[string]struct{})
)

func boundedGPUDeviceName(entityID string, deviceIndex int, rawName string) string {
	name := strings.TrimSpace(rawName)
	if len(name) > 128 {
		name = name[:128]
	}
	if name == "" {
		return "gpu-" + strconv.Itoa(deviceIndex)
	}
	gpuDeviceNameCacheMu.Lock()
	defer gpuDeviceNameCacheMu.Unlock()
	seen := gpuDeviceNameCache[entityID]
	if seen == nil {
		seen = make(map[string]struct{}, 4)
		gpuDeviceNameCache[entityID] = seen
	}
	if _, ok := seen[name]; ok {
		return name
	}
	if len(seen) >= maxDistinctGPUDeviceNamesPerEntity {
		return "gpu-" + strconv.Itoa(deviceIndex)
	}
	seen[name] = struct{}{}
	return name
}

func reportMetricPoints(report v2.Report, trafficUp, trafficDown int64) []metric.Point {
	entityID := report.UUID
	ts := report.UpdatedAt
	points := []metric.Point{
		{MetricName: MetricCPU, EntityID: entityID, Timestamp: ts, Value: report.CPU.Usage},
		{MetricName: MetricRAM, EntityID: entityID, Timestamp: ts, Value: float64(report.Ram.Used)},
		{MetricName: MetricSwap, EntityID: entityID, Timestamp: ts, Value: float64(report.Swap.Used)},
		{MetricName: MetricLoad, EntityID: entityID, Timestamp: ts, Value: report.Load.Load1},
		{MetricName: MetricDisk, EntityID: entityID, Timestamp: ts, Value: float64(report.Disk.Used)},
		{MetricName: MetricNetIn, EntityID: entityID, Timestamp: ts, Value: float64(report.Network.Down)},
		{MetricName: MetricNetOut, EntityID: entityID, Timestamp: ts, Value: float64(report.Network.Up)},
		{MetricName: MetricNetTotalUp, EntityID: entityID, Timestamp: ts, Value: float64(report.Network.TotalUp)},
		{MetricName: MetricNetTotalDown, EntityID: entityID, Timestamp: ts, Value: float64(report.Network.TotalDown)},
		{MetricName: MetricTrafficUp, EntityID: entityID, Timestamp: ts, Value: float64(trafficUp)},
		{MetricName: MetricTrafficDown, EntityID: entityID, Timestamp: ts, Value: float64(trafficDown)},
		{MetricName: MetricProcess, EntityID: entityID, Timestamp: ts, Value: float64(report.Process)},
		{MetricName: MetricConnections, EntityID: entityID, Timestamp: ts, Value: float64(report.Connections.TCP)},
		{MetricName: MetricConnectionsUDP, EntityID: entityID, Timestamp: ts, Value: float64(report.Connections.UDP)},
	}
	if report.GPU == nil {
		return points
	}
	points = append(points, metric.Point{MetricName: MetricGPU, EntityID: entityID, Timestamp: ts, Value: report.GPU.AverageUsage})
	for deviceIndex, gpu := range report.GPU.DetailedInfo {
		tags := map[string]string{
			"device_index": strconv.Itoa(deviceIndex),
			"device_name":  boundedGPUDeviceName(entityID, deviceIndex, gpu.Name),
		}
		points = append(points,
			metric.Point{MetricName: MetricGPUMem, EntityID: entityID, Timestamp: ts, Value: float64(gpu.MemoryUsed), Tags: tags},
			metric.Point{MetricName: MetricGPUMemTotal, EntityID: entityID, Timestamp: ts, Value: float64(gpu.MemoryTotal), Tags: tags},
			metric.Point{MetricName: MetricGPUDeviceUsage, EntityID: entityID, Timestamp: ts, Value: gpu.Utilization, Tags: tags},
			metric.Point{MetricName: MetricGPUTemp, EntityID: entityID, Timestamp: ts, Value: float64(gpu.Temperature), Tags: tags},
		)
	}
	return points
}

func latestReportCounter(ctx context.Context, s *metric.Store, metricName, entityID string, before time.Time) (int64, time.Time, bool, error) {
	point, ok, err := s.LatestBefore(ctx, metricName, entityID, before)
	if err != nil {
		return 0, time.Time{}, false, err
	}
	if !ok {
		return 0, time.Time{}, false, nil
	}
	return int64(point.Value), point.Timestamp.UTC(), true, nil
}

// GetLatestTrafficBefore returns the latest retained upload/download counters
// before a boundary, transparently reading raw points or rollups.
func GetLatestTrafficBefore(ctx context.Context, entityIDs []string, before time.Time) (map[string]models.Record, error) {
	s := GetStore()
	if s == nil {
		return nil, fmt.Errorf("metric store not enabled")
	}
	result := make(map[string]models.Record, len(entityIDs))
	for _, entityID := range entityIDs {
		if entityID == "" {
			continue
		}
		up, _, hasUp, err := latestReportCounter(ctx, s, MetricNetTotalUp, entityID, before)
		if err != nil {
			return nil, err
		}
		down, _, hasDown, err := latestReportCounter(ctx, s, MetricNetTotalDown, entityID, before)
		if err != nil {
			return nil, err
		}
		if !hasUp && !hasDown {
			continue
		}
		result[entityID] = models.Record{
			Client:       entityID,
			Time:         before.UTC().Add(-time.Nanosecond),
			NetTotalUp:   up,
			NetTotalDown: down,
		}
	}
	return result, nil
}

// TrafficCounterDelta returns the increase between two counters. A decrease
// starts a new continuity epoch; the first value in that epoch is a baseline,
// not traffic that can safely be attributed to the current report interval.
func TrafficCounterDelta(current, previous int64) int64 {
	if current < 0 || previous < 0 {
		return 0
	}
	if current >= previous {
		return current - previous
	}
	return 0
}

// ReportTrafficCounterDelta rejects positive jumps that cannot be explained by
// the Agent's measured transfer rate. This protects interface additions and
// Agent restarts without imposing a fixed link-speed limit.
func ReportTrafficCounterDelta(current, previous, bytesPerSecond int64, elapsed time.Duration) int64 {
	delta := TrafficCounterDelta(current, previous)
	if delta == 0 || elapsed <= 0 {
		return delta
	}
	if delta > reportTrafficDeltaUpperBound(bytesPerSecond, elapsed) {
		return 0
	}
	return delta
}

func reportTrafficDeltaUpperBound(bytesPerSecond int64, elapsed time.Duration) int64 {
	if elapsed <= 0 {
		return reportTrafficRateAllowance
	}
	seconds := int64(elapsed / time.Second)
	if elapsed%time.Second != 0 {
		seconds++
	}
	rateBound := reportTrafficRateAllowance
	if bytesPerSecond > 0 && seconds > 0 {
		if bytesPerSecond > math.MaxInt64/seconds {
			rateBound = math.MaxInt64
		} else {
			expected := bytesPerSecond * seconds
			if expected > (math.MaxInt64-reportTrafficRateAllowance)/reportTrafficRateMultiplier {
				rateBound = math.MaxInt64
			} else {
				rateBound = expected*reportTrafficRateMultiplier + reportTrafficRateAllowance
			}
		}
	}
	if elapsed > reportTrafficLongGapThreshold && seconds > 0 {
		gapBound := reportTrafficLongGapMaxAllowance
		if seconds <= (reportTrafficLongGapMaxAllowance-reportTrafficRateAllowance)/reportTrafficLongGapBytesPerSec {
			gapBound = seconds*reportTrafficLongGapBytesPerSec + reportTrafficRateAllowance
		}
		if gapBound > rateBound {
			return gapBound
		}
	}
	return rateBound
}

func deleteReportTrafficState(entityID string) {
	reportTrafficStates.Delete(entityID)
	gpuDeviceNameCacheMu.Lock()
	delete(gpuDeviceNameCache, entityID)
	gpuDeviceNameCacheMu.Unlock()
}

func clearReportTrafficStates() {
	reportTrafficStates.Range(func(key, _ any) bool {
		reportTrafficStates.Delete(key)
		return true
	})
	gpuDeviceNameCacheMu.Lock()
	gpuDeviceNameCache = make(map[string]map[string]struct{})
	gpuDeviceNameCacheMu.Unlock()
}
