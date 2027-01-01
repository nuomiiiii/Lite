package trafficledger

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
	"time"

	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/pkg/trafficreset"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const calibratedCycleCacheTTL = 15 * time.Second

type SignedUsage struct {
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
}

type CalibrationHistory struct {
	CalibrationID string      `json:"calibration_id"`
	Target        Usage       `json:"target"`
	Adjustment    SignedUsage `json:"adjustment"`
	Operator      string      `json:"operator,omitempty"`
	CreatedAt     time.Time   `json:"created_at"`
}

type CalibrationSnapshot struct {
	Client          string               `json:"client"`
	Cycle           string               `json:"cycle"`
	CycleStart      time.Time            `json:"cycle_start"`
	CycleEnd        time.Time            `json:"cycle_end"`
	Raw             Usage                `json:"raw"`
	Adjustment      SignedUsage          `json:"adjustment"`
	Effective       Usage                `json:"effective"`
	History         []CalibrationHistory `json:"history"`
	HistoryComplete bool                 `json:"history_complete"`
}

type calibrationDay struct {
	Day        string
	Raw        Usage
	Adjustment SignedUsage
	Effective  Usage
}

type calibratedCycleCacheState struct {
	sync.Mutex
	db          *gorm.DB
	generation  uint64
	expires     time.Time
	values      map[string]Usage
	unavailable map[string]struct{}
}

type calibratedCycleSnapshot struct {
	values      map[string]Usage
	unavailable map[string]struct{}
}

func cloneStringSet(src map[string]struct{}) map[string]struct{} {
	if len(src) == 0 {
		return map[string]struct{}{}
	}
	dst := make(map[string]struct{}, len(src))
	for k := range src {
		dst[k] = struct{}{}
	}
	return dst
}

var (
	calibratedCycleCache    calibratedCycleCacheState
	calibratedCycleFlight   singleflight.Group
	calibrationInvalidation struct {
		sync.RWMutex
		callbacks []func()
	}
)

// OnCalibrationInvalidated registers a callback invoked whenever calibrated
// cycle data is invalidated so downstream dashboard and websocket caches drop
// stale traffic snapshots immediately.
func OnCalibrationInvalidated(fn func()) {
	if fn == nil {
		return
	}
	calibrationInvalidation.Lock()
	calibrationInvalidation.callbacks = append(calibrationInvalidation.callbacks, fn)
	calibrationInvalidation.Unlock()
}

var metricUsageForCalibration = MetricUsage

func cycleClosedEnd(schedule trafficreset.Schedule, cycleStart time.Time) time.Time {
	next := schedule.Next(cycleStart)
	if next.IsZero() {
		return time.Time{}
	}
	return next.Add(-time.Nanosecond)
}

func isBeijingMidnight(t time.Time) bool {
	return !t.IsZero() && t.In(BeijingLocation).Equal(BeijingDay(t))
}

func clientSchedule(client models.Client) trafficreset.Schedule {
	return trafficreset.FromFields(client.TrafficResetDay, client.TrafficResetTime, client.TrafficResetTimezone)
}

func scheduleForDay(resetDay int) trafficreset.Schedule {
	day := resetDay
	return trafficreset.FromFields(&day, "", "")
}

func NormalizedResetDay(resetDay *int) int {
	if resetDay == nil || *resetDay < 1 || *resetDay > 31 {
		return 1
	}
	return *resetDay
}

func CurrentTrafficCycleFor(client models.Client, now time.Time) (time.Time, string, error) {
	schedule := clientSchedule(client)
	if !schedule.Active() {
		return time.Time{}, "", fmt.Errorf("traffic reset day must be configured before calibration")
	}
	start := schedule.Last(now)
	return start, schedule.CycleKey(now), nil
}

func loadCalibrationSummary(ctx context.Context, db *gorm.DB, client models.Client, now time.Time) (CalibrationSnapshot, error) {
	days, snapshot, err := loadCalibrationDays(ctx, db, client, now)
	if err != nil {
		return CalibrationSnapshot{}, err
	}
	for _, day := range days {
		snapshot.Raw = addUsage(snapshot.Raw, day.Raw)
		snapshot.Adjustment = addSignedUsage(snapshot.Adjustment, day.Adjustment)
		snapshot.Effective = addUsage(snapshot.Effective, day.Effective)
	}
	return snapshot, nil
}

func LoadCalibrationSnapshot(ctx context.Context, db *gorm.DB, client models.Client, now time.Time) (CalibrationSnapshot, error) {
	snapshot, err := loadCalibrationSummary(ctx, db, client, now)
	if err != nil {
		return CalibrationSnapshot{}, err
	}
	history, err := loadCalibrationHistory(ctx, db, client.UUID, snapshot.Cycle)
	if err != nil {
		return CalibrationSnapshot{}, err
	}
	snapshot.History = history
	return snapshot, nil
}

// calibrationDaysByKey walks Beijing calendar days from the cycle start through
// today. Walking the vendor reset instant with AddDate skips today when that
// instant is later the same Beijing day (for example UTC 12:38 after 00:00 CST).
func calibrationDaysByKey(cycleStart, today time.Time) (map[string]*calibrationDay, []string) {
	today = BeijingDay(today)
	startDay := BeijingDay(cycleStart)
	if startDay.IsZero() || startDay.After(today) {
		startDay = today
	}
	n := dayCount(startDay, today.AddDate(0, 0, 1))
	if n < 1 {
		n = 1
	}
	daysByKey := make(map[string]*calibrationDay, n)
	dayKeys := make([]string, 0, n)
	for day := startDay; !day.After(today); day = day.AddDate(0, 0, 1) {
		key := dayKey(day)
		daysByKey[key] = &calibrationDay{Day: key}
		dayKeys = append(dayKeys, key)
	}
	return daysByKey, dayKeys
}

func applyCurrentDayUsage(daysByKey map[string]*calibrationDay, dayKeys []string, today time.Time, current Usage) []string {
	key := dayKey(today)
	day := daysByKey[key]
	if day == nil {
		day = &calibrationDay{Day: key}
		daysByKey[key] = day
		dayKeys = append(dayKeys, key)
	}
	day.Raw = current
	return dayKeys
}

func cycleEndDay(client models.Client, cycleStart time.Time) time.Time {
	schedule := clientSchedule(client)
	if !schedule.Active() {
		schedule = scheduleForDay(NormalizedResetDay(client.TrafficResetDay))
	}
	return cycleClosedEnd(schedule, cycleStart)
}

func cycleFirstDayWindow(cycleStart time.Time) (start, end, startDay time.Time, ok bool) {
	if isBeijingMidnight(cycleStart) {
		return time.Time{}, time.Time{}, time.Time{}, false
	}
	startDay = BeijingDay(cycleStart)
	return cycleStart, startDay.AddDate(0, 0, 1).Add(-time.Nanosecond), startDay, true
}

func loadStoredCycleFirstDay(ctx context.Context, db *gorm.DB, clientID, cycle string) (models.TrafficCycleFirstDay, bool, error) {
	var row models.TrafficCycleFirstDay
	err := db.WithContext(ctx).Where("client = ? AND cycle = ?", clientID, cycle).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return models.TrafficCycleFirstDay{}, false, nil
	}
	if err != nil {
		return models.TrafficCycleFirstDay{}, false, fmt.Errorf("read stored first-day traffic: %w", err)
	}
	return row, true, nil
}

func upsertCycleFirstDay(ctx context.Context, db *gorm.DB, row models.TrafficCycleFirstDay) error {
	return db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "client"}, {Name: "cycle"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"day", "up_bytes", "down_bytes", "covered_until", "sealed", "recovered", "updated_at",
		}),
	}).Create(&row).Error
}

func firstDayHistoryStillRetained(cycleStart, now time.Time) bool {
	if cycleStart.IsZero() || now.Before(cycleStart) {
		return false
	}
	return !now.After(cycleStart.Add(24 * time.Hour))
}

func firstDayUsage(row models.TrafficCycleFirstDay) Usage {
	return Usage{Up: row.UpBytes, Down: row.DownBytes}
}

// syncCycleFirstDay writes confirmed first-day traffic while that Beijing day
// is still open, then seals the row after the day ends. A missing row after
// the first day has ended is treated as unavailable history, not a real zero.
func syncCycleFirstDay(ctx context.Context, db *gorm.DB, client models.Client, now time.Time) (Usage, bool, error) {
	cycleStart, cycle, err := CurrentTrafficCycleFor(client, now)
	if err != nil {
		return Usage{}, false, nil
	}
	_, end, startDay, ok := cycleFirstDayWindow(cycleStart)
	if !ok {
		return Usage{}, false, nil
	}
	row, found, err := loadStoredCycleFirstDay(ctx, db, client.UUID, cycle)
	if err != nil {
		return Usage{}, false, err
	}
	if found && (row.Sealed || row.Recovered) {
		return firstDayUsage(row), true, nil
	}

	firstDayEnded := startDay.Before(BeijingDay(now))
	if firstDayEnded && !found && !firstDayHistoryStillRetained(cycleStart, now) {
		return Usage{}, false, nil
	}

	covered := cycleStart
	if found && !row.CoveredUntil.IsZero() {
		covered = row.CoveredUntil
	}
	to := now
	if to.After(end) {
		to = end
	}
	if !covered.After(to) {
		extra, err := metricUsageForCalibration(ctx, client.UUID, covered.UTC(), to.UTC())
		if err != nil {
			return Usage{}, false, err
		}
		if found {
			row.UpBytes = saturatingAdd(row.UpBytes, extra.Up)
			row.DownBytes = saturatingAdd(row.DownBytes, extra.Down)
		} else {
			row = models.TrafficCycleFirstDay{
				Client: client.UUID, Cycle: cycle, Day: dayKey(startDay),
				UpBytes: extra.Up, DownBytes: extra.Down,
			}
		}
		row.CoveredUntil = to.Add(time.Nanosecond)
	} else if !found {
		return Usage{}, false, nil
	}

	row.Client = client.UUID
	row.Cycle = cycle
	row.Day = dayKey(startDay)
	row.Sealed = firstDayEnded || !now.Before(end.Add(time.Nanosecond))
	if err := upsertCycleFirstDay(ctx, db, row); err != nil {
		return Usage{}, false, fmt.Errorf("persist first-day traffic: %w", err)
	}
	return firstDayUsage(row), true, nil
}

func persistCycleFirstDays(ctx context.Context, db *gorm.DB, now time.Time) error {
	var clients []models.Client
	if err := db.WithContext(ctx).
		Select("uuid", "traffic_reset_day", "traffic_reset_time", "traffic_reset_timezone").
		Find(&clients).Error; err != nil {
		return fmt.Errorf("list clients for first-day traffic: %w", err)
	}
	for _, client := range clients {
		if _, _, err := syncCycleFirstDay(ctx, db, client, now); err != nil {
			return fmt.Errorf("settle first-day traffic for client %s: %w", client.UUID, err)
		}
	}
	return nil
}

func markCycleFirstDayRecovered(ctx context.Context, db *gorm.DB, client models.Client, now time.Time) error {
	cycleStart, cycle, err := CurrentTrafficCycleFor(client, now)
	if err != nil {
		return err
	}
	_, end, startDay, ok := cycleFirstDayWindow(cycleStart)
	if !ok {
		return nil
	}
	row, found, err := loadStoredCycleFirstDay(ctx, db, client.UUID, cycle)
	if err != nil {
		return err
	}
	if !found {
		row = models.TrafficCycleFirstDay{
			Client: client.UUID, Cycle: cycle, Day: dayKey(startDay),
		}
	}
	if row.CoveredUntil.IsZero() && !end.IsZero() {
		row.CoveredUntil = end.Add(time.Nanosecond)
	}
	row.Client = client.UUID
	row.Cycle = cycle
	row.Day = dayKey(startDay)
	row.Sealed = true
	row.Recovered = true
	if err := upsertCycleFirstDay(ctx, db, row); err != nil {
		return fmt.Errorf("mark first-day traffic recovered: %w", err)
	}
	return nil
}

func loadCalibrationDays(ctx context.Context, db *gorm.DB, client models.Client, now time.Time) ([]calibrationDay, CalibrationSnapshot, error) {
	cycleStart, cycle, err := CurrentTrafficCycleFor(client, now)
	if err != nil {
		return nil, CalibrationSnapshot{}, err
	}
	today := BeijingDay(now)
	startDay := BeijingDay(cycleStart)
	if startDay.IsZero() || startDay.After(today) {
		startDay = today
	}

	daysByKey, dayKeys := calibrationDaysByKey(cycleStart, today)

	ledgerStart := startDay
	if !isBeijingMidnight(cycleStart) {
		ledgerStart = startDay.AddDate(0, 0, 1)
	}
	if ledgerStart.Before(today) {
		if err := EnsureRange(ctx, db, []string{client.UUID}, ledgerStart, today); err != nil {
			return nil, CalibrationSnapshot{}, fmt.Errorf("settle traffic before calibration: %w", err)
		}
		var rows []models.TrafficDailyLedger
		if err := db.WithContext(ctx).
			Select("day", "up_bytes", "down_bytes").
			Where("client = ? AND day >= ? AND day < ?", client.UUID, dayKey(ledgerStart), dayKey(today)).
			Find(&rows).Error; err != nil {
			return nil, CalibrationSnapshot{}, fmt.Errorf("read settled traffic before calibration: %w", err)
		}
		for _, row := range rows {
			if day := daysByKey[row.Day]; day != nil {
				day.Raw = Usage{Up: row.UpBytes, Down: row.DownBytes}
			}
		}
	}

	historyComplete := true
	if !isBeijingMidnight(cycleStart) && startDay.Before(today) {
		first, available, err := syncCycleFirstDay(ctx, db, client, now)
		if err != nil {
			return nil, CalibrationSnapshot{}, fmt.Errorf("read first-day traffic before calibration: %w", err)
		}
		if available {
			dayKeys = applyCurrentDayUsage(daysByKey, dayKeys, startDay, first)
		} else {
			historyComplete = false
		}
	}

	currentStart := today
	if cycleStart.After(currentStart) {
		currentStart = cycleStart
	}
	current, err := metricUsageForCalibration(ctx, client.UUID, currentStart.UTC(), now.UTC())
	if err != nil {
		return nil, CalibrationSnapshot{}, fmt.Errorf("read current traffic before calibration: %w", err)
	}
	dayKeys = applyCurrentDayUsage(daysByKey, dayKeys, today, current)

	var adjustments []struct {
		Day       string
		UpDelta   int64
		DownDelta int64
	}
	if err := db.WithContext(ctx).Model(&models.TrafficCalibrationAdjustment{}).
		Select("day, SUM(up_delta) AS up_delta, SUM(down_delta) AS down_delta").
		Where("client = ? AND cycle = ?", client.UUID, cycle).
		Group("day").
		Scan(&adjustments).Error; err != nil {
		return nil, CalibrationSnapshot{}, fmt.Errorf("read traffic calibration adjustments: %w", err)
	}
	for _, adjustment := range adjustments {
		if day := daysByKey[adjustment.Day]; day != nil {
			day.Adjustment = SignedUsage{Up: adjustment.UpDelta, Down: adjustment.DownDelta}
		}
	}

	days := make([]calibrationDay, 0, len(dayKeys))
	for _, key := range dayKeys {
		day := daysByKey[key]
		if day == nil {
			continue
		}
		day.Effective = Usage{
			Up:   addSignedNonNegative(day.Raw.Up, day.Adjustment.Up),
			Down: addSignedNonNegative(day.Raw.Down, day.Adjustment.Down),
		}
		days = append(days, *day)
	}
	return days, CalibrationSnapshot{
		Client:          client.UUID,
		Cycle:           cycle,
		CycleStart:      cycleStart.UTC(),
		CycleEnd:        cycleEndDay(client, cycleStart).UTC(),
		HistoryComplete: historyComplete,
	}, nil
}

func CalibrateCurrentCycle(ctx context.Context, db *gorm.DB, client models.Client, target Usage, operator string, now time.Time) (CalibrationSnapshot, error) {
	if target.Up < 0 || target.Down < 0 {
		return CalibrationSnapshot{}, fmt.Errorf("traffic calibration values cannot be negative")
	}
	days, snapshot, err := loadCalibrationDays(ctx, db, client, now)
	if err != nil {
		return CalibrationSnapshot{}, err
	}
	for _, day := range days {
		snapshot.Raw = addUsage(snapshot.Raw, day.Raw)
		snapshot.Adjustment = addSignedUsage(snapshot.Adjustment, day.Adjustment)
		snapshot.Effective = addUsage(snapshot.Effective, day.Effective)
	}
	upDelta := target.Up - snapshot.Effective.Up
	downDelta := target.Down - snapshot.Effective.Down
	if upDelta == 0 && downDelta == 0 {
		var existingCount int64
		if err := db.WithContext(ctx).Model(&models.TrafficCalibrationAdjustment{}).
			Where("client = ? AND cycle = ?", client.UUID, snapshot.Cycle).
			Count(&existingCount).Error; err != nil {
			return CalibrationSnapshot{}, fmt.Errorf("check traffic calibration anchor: %w", err)
		}
		if existingCount == 0 {
			calibrationID, err := newCalibrationID()
			if err != nil {
				return CalibrationSnapshot{}, fmt.Errorf("generate traffic calibration id: %w", err)
			}
			anchor := models.TrafficCalibrationAdjustment{
				CalibrationID: calibrationID,
				Client:        client.UUID,
				Cycle:         snapshot.Cycle,
				Day:           dayKey(BeijingDay(now)),
				UpDelta:       0,
				DownDelta:     0,
				TargetUp:      target.Up,
				TargetDown:    target.Down,
				Operator:      operator,
				CreatedAt:     now.UTC(),
			}
			if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				if err := tx.Create(&anchor).Error; err != nil {
					return err
				}
				return ensureCalibrationFirstDay(ctx, tx, client, snapshot, days, now)
			}); err != nil {
				return CalibrationSnapshot{}, fmt.Errorf("save traffic calibration anchor: %w", err)
			}
			InvalidateCalibratedCycleCache()
			return LoadCalibrationSnapshot(ctx, db, client, now)
		}
		if !snapshot.HistoryComplete {
			if err := markCycleFirstDayRecovered(ctx, db, client, now); err != nil {
				return CalibrationSnapshot{}, err
			}
			InvalidateCalibratedCycleCache()
			return LoadCalibrationSnapshot(ctx, db, client, now)
		}
		history, historyErr := loadCalibrationHistory(ctx, db, client.UUID, snapshot.Cycle)
		if historyErr != nil {
			return CalibrationSnapshot{}, historyErr
		}
		snapshot.History = history
		return snapshot, nil
	}

	upAllocation, err := allocateCalibration(days, upDelta, func(day calibrationDay) int64 { return day.Effective.Up })
	if err != nil {
		return CalibrationSnapshot{}, err
	}
	downAllocation, err := allocateCalibration(days, downDelta, func(day calibrationDay) int64 { return day.Effective.Down })
	if err != nil {
		return CalibrationSnapshot{}, err
	}
	calibrationID, err := newCalibrationID()
	if err != nil {
		return CalibrationSnapshot{}, fmt.Errorf("generate traffic calibration id: %w", err)
	}
	createdAt := now.UTC()
	rows := make([]models.TrafficCalibrationAdjustment, 0, len(days))
	for _, day := range days {
		up := upAllocation[day.Day]
		down := downAllocation[day.Day]
		if up == 0 && down == 0 {
			continue
		}
		rows = append(rows, models.TrafficCalibrationAdjustment{
			CalibrationID: calibrationID,
			Client:        client.UUID,
			Cycle:         snapshot.Cycle,
			Day:           day.Day,
			UpDelta:       up,
			DownDelta:     down,
			TargetUp:      target.Up,
			TargetDown:    target.Down,
			Operator:      operator,
			CreatedAt:     createdAt,
		})
	}
	if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&rows).Error; err != nil {
			return err
		}
		return ensureCalibrationFirstDay(ctx, tx, client, snapshot, days, now)
	}); err != nil {
		return CalibrationSnapshot{}, fmt.Errorf("save traffic calibration: %w", err)
	}
	InvalidateCalibratedCycleCache()
	return LoadCalibrationSnapshot(ctx, db, client, now)
}

func allocateCalibration(days []calibrationDay, delta int64, effective func(calibrationDay) int64) (map[string]int64, error) {
	allocated := make(map[string]int64)
	if delta == 0 || len(days) == 0 {
		return allocated, nil
	}
	if delta > 0 {
		allocated[days[len(days)-1].Day] = delta
		return allocated, nil
	}
	remaining := -delta
	for index := len(days) - 1; index >= 0 && remaining > 0; index-- {
		available := effective(days[index])
		if available <= 0 {
			continue
		}
		take := available
		if take > remaining {
			take = remaining
		}
		allocated[days[index].Day] = -take
		remaining -= take
	}
	if remaining != 0 {
		return nil, fmt.Errorf("traffic calibration would make historical usage negative")
	}
	return allocated, nil
}

func AdjustedMetricUsage(ctx context.Context, db *gorm.DB, clientID string, start, end time.Time) (Usage, error) {
	raw, err := MetricUsage(ctx, clientID, start, end)
	if err != nil {
		return Usage{}, err
	}
	adjustment, err := rangeAdjustment(ctx, db, clientID, BeijingDay(start), BeijingDay(end).AddDate(0, 0, 1))
	if err != nil {
		return Usage{}, err
	}
	return applySignedUsage(raw, adjustment), nil
}

func AdjustedLedgerUsage(ctx context.Context, db *gorm.DB, clientID string, startDay, endDay time.Time) (Usage, error) {
	raw, err := SumRange(ctx, db, clientID, startDay, endDay)
	if err != nil {
		return Usage{}, err
	}
	adjustment, err := rangeAdjustment(ctx, db, clientID, startDay, endDay)
	if err != nil {
		return Usage{}, err
	}
	return applySignedUsage(raw, adjustment), nil
}

func DailyAdjustments(ctx context.Context, db *gorm.DB, startDay, endDay time.Time) (map[string]SignedUsage, error) {
	start, end, err := normalizeRange(startDay, endDay)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Client    string
		Day       string
		UpDelta   int64
		DownDelta int64
	}
	if err := db.WithContext(ctx).Model(&models.TrafficCalibrationAdjustment{}).
		Select("client, day, SUM(up_delta) AS up_delta, SUM(down_delta) AS down_delta").
		Where("day >= ? AND day < ?", dayKey(start), dayKey(end)).
		Group("client, day").
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read daily traffic adjustments: %w", err)
	}
	result := make(map[string]SignedUsage, len(rows))
	for _, row := range rows {
		result[row.Client+"\x00"+row.Day] = SignedUsage{Up: row.UpDelta, Down: row.DownDelta}
	}
	return result, nil
}

func ApplyHourlyAdjustment(hours []HourlyUsage, adjustment SignedUsage, now time.Time) []HourlyUsage {
	return ApplyHourlyAdjustmentIn(hours, adjustment, now, BeijingLocation)
}

func ApplyHourlyAdjustmentIn(hours []HourlyUsage, adjustment SignedUsage, now time.Time, loc *time.Location) []HourlyUsage {
	if loc == nil {
		loc = BeijingLocation
	}
	result := append([]HourlyUsage(nil), hours...)
	local := now.In(loc)
	currentHour := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), 0, 0, 0, loc)
	if len(result) == 0 {
		result = append(result, HourlyUsage{Hour: currentHour})
	}
	applyHourlyDirection(result, adjustment.Up, func(hour *HourlyUsage) *int64 { return &hour.Up })
	applyHourlyDirection(result, adjustment.Down, func(hour *HourlyUsage) *int64 { return &hour.Down })
	return result
}

func ApplyAdjustment(raw Usage, adjustment SignedUsage) Usage {
	return applySignedUsage(raw, adjustment)
}

// ShiftCumulativeCounter preserves a recent cumulative series while making
// its newest point agree with the calibrated cycle usage.
func ShiftCumulativeCounter(value, newestRaw, newestEffective int64) int64 {
	return addSignedNonNegative(value, newestEffective-newestRaw)
}

func applyHourlyDirection(hours []HourlyUsage, delta int64, field func(*HourlyUsage) *int64) {
	if len(hours) == 0 {
		return
	}
	if delta >= 0 {
		*field(&hours[len(hours)-1]) += delta
		return
	}
	remaining := -delta
	for index := len(hours) - 1; index >= 0 && remaining > 0; index-- {
		value := field(&hours[index])
		take := *value
		if take > remaining {
			take = remaining
		}
		*value -= take
		remaining -= take
	}
}

func CurrentCalibratedCycleUsages(ctx context.Context, db *gorm.DB, now time.Time) (map[string]Usage, error) {
	values, _, err := CurrentCalibratedCycleState(ctx, db, now)
	return values, err
}

// CurrentCalibratedCycleState returns calibrated cycle usages together with the
// set of calibrated client UUIDs whose usage could not be computed cleanly in
// this cycle (e.g. missing first-day history or temporary metric read error).
// Alerting callers should skip unavailable clients rather than falling back to
// raw uncalibrated Agent counters.
func CurrentCalibratedCycleState(ctx context.Context, db *gorm.DB, now time.Time) (map[string]Usage, map[string]struct{}, error) {
	calibratedCycleCache.Lock()
	startGen := calibratedCycleCache.generation
	if calibratedCycleCache.db == db && now.Before(calibratedCycleCache.expires) && calibratedCycleCache.values != nil {
		values := cloneUsageMap(calibratedCycleCache.values)
		unavailable := cloneStringSet(calibratedCycleCache.unavailable)
		calibratedCycleCache.Unlock()
		return values, unavailable, nil
	}
	calibratedCycleCache.Unlock()

	sfKey := fmt.Sprintf("%p|%d|%s", db, startGen, BeijingDay(now).Format(time.DateOnly))
	resCh := calibratedCycleFlight.DoChan(sfKey, func() (any, error) {
		calibratedCycleCache.Lock()
		if calibratedCycleCache.generation == startGen && calibratedCycleCache.db == db && now.Before(calibratedCycleCache.expires) && calibratedCycleCache.values != nil {
			snap := calibratedCycleSnapshot{
				values:      cloneUsageMap(calibratedCycleCache.values),
				unavailable: cloneStringSet(calibratedCycleCache.unavailable),
			}
			calibratedCycleCache.Unlock()
			return snap, nil
		}
		calibratedCycleCache.Unlock()

		// Use context.WithoutCancel so one caller's canceled request does not abort
		// the shared refresh for concurrent callers.
		loadCtx := context.WithoutCancel(ctx)
		cutoff := BeijingDay(now).AddDate(0, 0, -35).Format(time.DateOnly)
		var refs []struct {
			Client string
			Cycle  string
		}
		if err := db.WithContext(loadCtx).Model(&models.TrafficCalibrationAdjustment{}).
			Select("client, cycle").
			Where("cycle >= ?", cutoff).
			Group("client, cycle").
			Scan(&refs).Error; err != nil {
			return nil, fmt.Errorf("list active traffic calibrations: %w", err)
		}
		if len(refs) == 0 {
			calibratedCycleCache.Lock()
			if calibratedCycleCache.generation == startGen {
				calibratedCycleCache.db = db
				calibratedCycleCache.values = map[string]Usage{}
				calibratedCycleCache.unavailable = map[string]struct{}{}
				calibratedCycleCache.expires = now.Add(calibratedCycleCacheTTL)
			}
			calibratedCycleCache.Unlock()
			return calibratedCycleSnapshot{
				values:      map[string]Usage{},
				unavailable: map[string]struct{}{},
			}, nil
		}
		ids := make([]string, 0, len(refs))
		for _, ref := range refs {
			ids = append(ids, ref.Client)
		}
		var clients []models.Client
		if err := db.WithContext(loadCtx).Select("uuid", "traffic_reset_day", "traffic_reset_time", "traffic_reset_timezone").Where("uuid IN ?", ids).Find(&clients).Error; err != nil {
			return nil, fmt.Errorf("load calibrated clients: %w", err)
		}
		cycles := make(map[string][]string, len(refs))
		for _, ref := range refs {
			cycles[ref.Client] = append(cycles[ref.Client], ref.Cycle)
		}
		type activeCalibratedClient struct {
			client      models.Client
			cycleStart  time.Time
			cycle       string
			startDay    time.Time
			ledgerStart time.Time
		}
		today := BeijingDay(now)
		activeList := make([]activeCalibratedClient, 0, len(clients))
		activeIDs := make([]string, 0, len(clients))
		activeCycles := make([]string, 0, len(clients))
		ensureGroups := map[string]struct {
			start time.Time
			ids   []string
		}{}
		var minLedgerStart time.Time
		firstDayIDs := make([]string, 0)
		for _, client := range clients {
			cycleStart, current, err := CurrentTrafficCycleFor(client, now)
			if err != nil {
				continue
			}
			active := false
			for _, cycle := range cycles[client.UUID] {
				if current == cycle {
					active = true
					break
				}
			}
			if !active {
				continue
			}
			startDay := BeijingDay(cycleStart)
			if startDay.IsZero() || startDay.After(today) {
				startDay = today
			}
			ledgerStart := startDay
			if !isBeijingMidnight(cycleStart) {
				ledgerStart = startDay.AddDate(0, 0, 1)
			}
			activeList = append(activeList, activeCalibratedClient{
				client:      client,
				cycleStart:  cycleStart,
				cycle:       current,
				startDay:    startDay,
				ledgerStart: ledgerStart,
			})
			activeIDs = append(activeIDs, client.UUID)
			activeCycles = append(activeCycles, current)
			if ledgerStart.Before(today) {
				lk := dayKey(ledgerStart)
				grp := ensureGroups[lk]
				grp.start = ledgerStart
				grp.ids = append(grp.ids, client.UUID)
				ensureGroups[lk] = grp
				if minLedgerStart.IsZero() || ledgerStart.Before(minLedgerStart) {
					minLedgerStart = ledgerStart
				}
			}
			if !isBeijingMidnight(cycleStart) && startDay.Before(today) {
				firstDayIDs = append(firstDayIDs, client.UUID)
			}
		}

		values := make(map[string]Usage, len(activeList))
		unavailable := make(map[string]struct{})
		if len(activeList) > 0 {
			ensureFailed := map[string]bool{}
			for _, grp := range ensureGroups {
				if err := EnsureRange(loadCtx, db, grp.ids, grp.start, today); err != nil {
					for _, id := range grp.ids {
						ensureFailed[id] = true
					}
				}
			}

			ledgerByClient := make(map[string]map[string]Usage, len(activeIDs))
			if !minLedgerStart.IsZero() {
				var ledgerRows []models.TrafficDailyLedger
				if err := db.WithContext(loadCtx).
					Select("client", "day", "up_bytes", "down_bytes").
					Where("client IN ? AND day >= ? AND day < ?", activeIDs, dayKey(minLedgerStart), dayKey(today)).
					Find(&ledgerRows).Error; err != nil {
					return nil, fmt.Errorf("read settled traffic before calibration: %w", err)
				}
				for _, row := range ledgerRows {
					m := ledgerByClient[row.Client]
					if m == nil {
						m = make(map[string]Usage)
						ledgerByClient[row.Client] = m
					}
					m[row.Day] = Usage{Up: row.UpBytes, Down: row.DownBytes}
				}
			}

			adjByClientCycle := make(map[string]map[string]SignedUsage, len(activeIDs))
			var adjRows []struct {
				Client    string
				Cycle     string
				Day       string
				UpDelta   int64
				DownDelta int64
			}
			if err := db.WithContext(loadCtx).Model(&models.TrafficCalibrationAdjustment{}).
				Select("client, cycle, day, SUM(up_delta) AS up_delta, SUM(down_delta) AS down_delta").
				Where("client IN ? AND cycle IN ?", activeIDs, activeCycles).
				Group("client, cycle, day").
				Scan(&adjRows).Error; err != nil {
				return nil, fmt.Errorf("read traffic calibration adjustments: %w", err)
			}
			for _, row := range adjRows {
				key := row.Client + "\x00" + row.Cycle
				m := adjByClientCycle[key]
				if m == nil {
					m = make(map[string]SignedUsage)
					adjByClientCycle[key] = m
				}
				m[row.Day] = SignedUsage{Up: row.UpDelta, Down: row.DownDelta}
			}

			storedFirstDays := make(map[string]models.TrafficCycleFirstDay, len(firstDayIDs))
			if len(firstDayIDs) > 0 {
				var firstRows []models.TrafficCycleFirstDay
				if err := db.WithContext(loadCtx).
					Where("client IN ? AND cycle IN ?", firstDayIDs, activeCycles).
					Find(&firstRows).Error; err != nil {
					return nil, fmt.Errorf("read stored first-day traffic: %w", err)
				}
				for _, row := range firstRows {
					storedFirstDays[row.Client+"\x00"+row.Cycle] = row
				}
			}

			var batchTodayUsage map[string]Usage
			batchTodayFailed := false
			useBatchMetrics := reflect.ValueOf(metricUsageForCalibration).Pointer() == reflect.ValueOf(MetricUsage).Pointer()
			if useBatchMetrics {
				todayBatchIDs := make([]string, 0, len(activeList))
				for _, item := range activeList {
					if ensureFailed[item.client.UUID] || item.cycleStart.After(today) {
						continue
					}
					todayBatchIDs = append(todayBatchIDs, item.client.UUID)
				}
				if len(todayBatchIDs) > 0 {
					var batchErr error
					batchTodayUsage, _, batchErr = MetricUsageByHourBatch(loadCtx, todayBatchIDs, today.UTC(), now.UTC())
					if batchErr != nil {
						batchTodayFailed = true
					}
				}
			}

			for _, item := range activeList {
				client := item.client
				if ensureFailed[client.UUID] {
					unavailable[client.UUID] = struct{}{}
					continue
				}
				daysByKey, dayKeys := calibrationDaysByKey(item.cycleStart, today)
				if item.ledgerStart.Before(today) {
					minDay := dayKey(item.ledgerStart)
					maxDay := dayKey(today)
					for dayStr, u := range ledgerByClient[client.UUID] {
						if dayStr >= minDay && dayStr < maxDay {
							if d := daysByKey[dayStr]; d != nil {
								d.Raw = u
							}
						}
					}
				}

				historyComplete := true
				if !isBeijingMidnight(item.cycleStart) && item.startDay.Before(today) {
					if row, found := storedFirstDays[client.UUID+"\x00"+item.cycle]; found && (row.Sealed || row.Recovered) {
						dayKeys = applyCurrentDayUsage(daysByKey, dayKeys, item.startDay, firstDayUsage(row))
					} else {
						first, available, err := syncCycleFirstDay(loadCtx, db, client, now)
						if err != nil {
							unavailable[client.UUID] = struct{}{}
							continue
						}
						if available {
							dayKeys = applyCurrentDayUsage(daysByKey, dayKeys, item.startDay, first)
						} else {
							historyComplete = false
						}
					}
				}
				if !historyComplete {
					unavailable[client.UUID] = struct{}{}
					continue
				}

				var current Usage
				var metricErr error
				if useBatchMetrics && !item.cycleStart.After(today) {
					if batchTodayFailed {
						metricErr = errors.New("batch metric usage failed")
					} else {
						current = batchTodayUsage[client.UUID]
					}
				} else {
					currentStart := today
					if item.cycleStart.After(currentStart) {
						currentStart = item.cycleStart
					}
					current, metricErr = metricUsageForCalibration(loadCtx, client.UUID, currentStart.UTC(), now.UTC())
				}
				if metricErr != nil {
					unavailable[client.UUID] = struct{}{}
					continue
				}
				dayKeys = applyCurrentDayUsage(daysByKey, dayKeys, today, current)

				for dayStr, adj := range adjByClientCycle[client.UUID+"\x00"+item.cycle] {
					if d := daysByKey[dayStr]; d != nil {
						d.Adjustment = adj
					}
				}
				var effective Usage
				for _, key := range dayKeys {
					d := daysByKey[key]
					if d == nil {
						continue
					}
					effective = addUsage(effective, Usage{
						Up:   addSignedNonNegative(d.Raw.Up, d.Adjustment.Up),
						Down: addSignedNonNegative(d.Raw.Down, d.Adjustment.Down),
					})
				}
				values[client.UUID] = effective
			}
		}
		calibratedCycleCache.Lock()
		if calibratedCycleCache.generation == startGen {
			calibratedCycleCache.db = db
			calibratedCycleCache.values = cloneUsageMap(values)
			calibratedCycleCache.unavailable = cloneStringSet(unavailable)
			calibratedCycleCache.expires = now.Add(calibratedCycleCacheTTL)
		}
		calibratedCycleCache.Unlock()
		return calibratedCycleSnapshot{
			values:      values,
			unavailable: unavailable,
		}, nil
	})

	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case completed := <-resCh:
		if completed.Err != nil {
			return nil, nil, completed.Err
		}
		snap := completed.Val.(calibratedCycleSnapshot)
		return cloneUsageMap(snap.values), cloneStringSet(snap.unavailable), nil
	}
}

func InvalidateCalibratedCycleCache() {
	calibratedCycleCache.Lock()
	calibratedCycleCache.generation++
	calibratedCycleCache.expires = time.Time{}
	calibratedCycleCache.values = nil
	calibratedCycleCache.unavailable = nil
	calibratedCycleCache.Unlock()

	calibrationInvalidation.RLock()
	callbacks := append([]func(){}, calibrationInvalidation.callbacks...)
	calibrationInvalidation.RUnlock()
	for _, fn := range callbacks {
		fn()
	}
}

func ensureCalibrationFirstDay(
	ctx context.Context,
	tx *gorm.DB,
	client models.Client,
	snapshot CalibrationSnapshot,
	days []calibrationDay,
	now time.Time,
) error {
	if !snapshot.HistoryComplete {
		return markCycleFirstDayRecovered(ctx, tx, client, now)
	}
	if isBeijingMidnight(snapshot.CycleStart) {
		return nil
	}
	startDay := BeijingDay(snapshot.CycleStart)
	if !startDay.Equal(BeijingDay(now)) || !tx.Migrator().HasTable(&models.TrafficCycleFirstDay{}) {
		return nil
	}
	_, found, err := loadStoredCycleFirstDay(ctx, tx, client.UUID, snapshot.Cycle)
	if err != nil || found {
		return err
	}
	var raw Usage
	if len(days) > 0 {
		raw = days[0].Raw
	}
	return upsertCycleFirstDay(ctx, tx, models.TrafficCycleFirstDay{
		Client:       client.UUID,
		Cycle:        snapshot.Cycle,
		Day:          dayKey(startDay),
		UpBytes:      raw.Up,
		DownBytes:    raw.Down,
		CoveredUntil: now.Add(time.Nanosecond),
		Sealed:       false,
		Recovered:    false,
	})
}

// RemapCalibrationOnScheduleChange migrates active calibration rows when an
// admin edits a node's traffic reset day, clock, or timezone mid-cycle so the
// calibration stays effective instead of silently falling back to raw Agent
// counters.
func RemapCalibrationOnScheduleChange(ctx context.Context, db *gorm.DB, previous, updated models.Client, now time.Time) error {
	if db == nil || previous.UUID == "" {
		return nil
	}
	if !db.Migrator().HasTable(&models.TrafficCalibrationAdjustment{}) {
		return nil
	}
	_, oldCycle, oldErr := CurrentTrafficCycleFor(previous, now)
	newStart, newCycle, newErr := CurrentTrafficCycleFor(updated, now)
	if oldErr != nil || newErr != nil || oldCycle == "" || newCycle == "" || oldCycle == newCycle {
		InvalidateCalibratedCycleCache()
		return nil
	}
	var oldCount int64
	if err := db.WithContext(ctx).Model(&models.TrafficCalibrationAdjustment{}).
		Where("client = ? AND cycle = ?", previous.UUID, oldCycle).
		Count(&oldCount).Error; err != nil {
		return fmt.Errorf("check existing traffic calibration before schedule change: %w", err)
	}
	if oldCount == 0 {
		InvalidateCalibratedCycleCache()
		return nil
	}
	var newCount int64
	if err := db.WithContext(ctx).Model(&models.TrafficCalibrationAdjustment{}).
		Where("client = ? AND cycle = ?", previous.UUID, newCycle).
		Count(&newCount).Error; err != nil {
		return fmt.Errorf("check target cycle traffic calibration: %w", err)
	}
	if newCount > 0 {
		InvalidateCalibratedCycleCache()
		return nil
	}
	newStartDayKey := dayKey(BeijingDay(newStart))
	if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&models.TrafficCalibrationAdjustment{}).
			Where("client = ? AND cycle = ? AND day >= ?", previous.UUID, oldCycle, newStartDayKey).
			Update("cycle", newCycle)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		if !isBeijingMidnight(newStart) && BeijingDay(newStart).Before(BeijingDay(now)) && !firstDayHistoryStillRetained(newStart, now) && tx.Migrator().HasTable(&models.TrafficCycleFirstDay{}) {
			if _, found, err := loadStoredCycleFirstDay(ctx, tx, updated.UUID, newCycle); err != nil {
				return err
			} else if !found {
				if err := markCycleFirstDayRecovered(ctx, tx, updated, now); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("remap traffic calibration cycle: %w", err)
	}
	InvalidateCalibratedCycleCache()
	return nil
}

func rangeAdjustment(ctx context.Context, db *gorm.DB, clientID string, startDay, endDay time.Time) (SignedUsage, error) {
	start, end, err := normalizeRange(startDay, endDay)
	if err != nil {
		return SignedUsage{}, err
	}
	var result SignedUsage
	if err := db.WithContext(ctx).Model(&models.TrafficCalibrationAdjustment{}).
		Select("COALESCE(SUM(up_delta), 0) AS up, COALESCE(SUM(down_delta), 0) AS down").
		Where("client = ? AND day >= ? AND day < ?", clientID, dayKey(start), dayKey(end)).
		Scan(&result).Error; err != nil {
		return SignedUsage{}, fmt.Errorf("sum traffic calibration adjustments: %w", err)
	}
	return result, nil
}

func loadCalibrationHistory(ctx context.Context, db *gorm.DB, clientID, cycle string) ([]CalibrationHistory, error) {
	var rows []struct {
		CalibrationID string
		TargetUp      int64
		TargetDown    int64
		UpDelta       int64
		DownDelta     int64
		Operator      string
		CreatedAt     time.Time
	}
	if err := db.WithContext(ctx).Model(&models.TrafficCalibrationAdjustment{}).
		Select("calibration_id, target_up, target_down, operator, created_at, SUM(up_delta) AS up_delta, SUM(down_delta) AS down_delta").
		Where("client = ? AND cycle = ?", clientID, cycle).
		Group("calibration_id, target_up, target_down, operator, created_at").
		Order("created_at DESC").
		Limit(10).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read traffic calibration history: %w", err)
	}
	history := make([]CalibrationHistory, 0, len(rows))
	for _, row := range rows {
		history = append(history, CalibrationHistory{
			CalibrationID: row.CalibrationID,
			Target:        Usage{Up: row.TargetUp, Down: row.TargetDown},
			Adjustment:    SignedUsage{Up: row.UpDelta, Down: row.DownDelta},
			Operator:      row.Operator,
			CreatedAt:     row.CreatedAt.UTC(),
		})
	}
	return history, nil
}

func newCalibrationID() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

func addUsage(left, right Usage) Usage {
	return Usage{Up: saturatingAdd(left.Up, right.Up), Down: saturatingAdd(left.Down, right.Down)}
}

func addSignedUsage(left, right SignedUsage) SignedUsage {
	return SignedUsage{Up: saturatingAddSigned(left.Up, right.Up), Down: saturatingAddSigned(left.Down, right.Down)}
}

func applySignedUsage(raw Usage, adjustment SignedUsage) Usage {
	return Usage{
		Up:   addSignedNonNegative(raw.Up, adjustment.Up),
		Down: addSignedNonNegative(raw.Down, adjustment.Down),
	}
}

func addSignedNonNegative(value, delta int64) int64 {
	if delta >= 0 {
		return saturatingAdd(value, delta)
	}
	if delta <= -value {
		return 0
	}
	return value + delta
}

func saturatingAdd(left, right int64) int64 {
	if right > 0 && left > math.MaxInt64-right {
		return math.MaxInt64
	}
	return left + right
}

func saturatingAddSigned(left, right int64) int64 {
	if right > 0 && left > math.MaxInt64-right {
		return math.MaxInt64
	}
	if right < 0 && left < math.MinInt64-right {
		return math.MinInt64
	}
	return left + right
}

func cloneUsageMap(source map[string]Usage) map[string]Usage {
	result := make(map[string]Usage, len(source))
	for key, value := range source {
		result[key] = value
	}
	return result
}
