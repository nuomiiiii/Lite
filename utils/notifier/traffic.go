package notifier

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/nuomiiiii/lite/database/clients"
	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/database/trafficledger"
	"github.com/nuomiiiii/lite/pkg/config"
	"github.com/nuomiiiii/lite/pkg/trafficreset"
	logger "github.com/nuomiiiii/lite/utils/log"
	"github.com/nuomiiiii/lite/utils/messageSender"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
	cache "github.com/patrickmn/go-cache"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// trafficCache 用于记录每个客户端已触发的阈值步进，避免重复提醒
// key: "traffic:"+clientUUID, value: trafficReminderState
var trafficCache = cache.New(30*24*time.Hour, time.Hour) // 30天缓存，1小时清理

type trafficUsageSnapshot struct {
	Used  int64
	Limit int64
	Type  string
}

type trafficReminderState struct {
	Cycle     string
	Step      int
	Limit     int64
	Type      string
	Persisted bool
}

func loadTrafficReminderState(db *gorm.DB, clientUUID string) (trafficReminderState, error) {
	key := "traffic:" + clientUUID
	if last, ok := trafficCache.Get(key); ok {
		if state, ok := last.(trafficReminderState); ok {
			return state, nil
		}
	}
	if db == nil {
		return trafficReminderState{}, nil
	}
	var stored models.TrafficReminderState
	err := db.Where("client = ?", clientUUID).First(&stored).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			trafficCache.SetDefault(key, trafficReminderState{})
			return trafficReminderState{}, nil
		}
		logger.Error("notifier", "failed to load traffic reminder state", "client", clientUUID, "error", err)
		return trafficReminderState{}, err
	}
	state := trafficReminderState{
		Cycle:     stored.Cycle,
		Step:      stored.Step,
		Limit:     stored.Limit,
		Type:      stored.Type,
		Persisted: true,
	}
	trafficCache.SetDefault(key, state)
	return state, nil
}

func saveTrafficReminderState(db *gorm.DB, clientUUID string, state trafficReminderState, now time.Time) error {
	if db == nil {
		trafficCache.SetDefault("traffic:"+clientUUID, state)
		return nil
	}
	row := models.TrafficReminderState{
		Client:    clientUUID,
		Cycle:     state.Cycle,
		Step:      state.Step,
		Limit:     state.Limit,
		Type:      state.Type,
		UpdatedAt: now.UTC(),
	}
	if err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "client"}},
		DoUpdates: clause.AssignmentColumns([]string{"cycle", "step", "limit", "type", "updated_at"}),
	}).Create(&row).Error; err != nil {
		logger.Error("notifier", "failed to persist traffic reminder state", "client", clientUUID, "error", err)
		return err
	}
	state.Persisted = true
	trafficCache.SetDefault("traffic:"+clientUUID, state)
	return nil
}

func updateTrafficReminderState(db *gorm.DB, clientUUID string, state trafficReminderState, now time.Time) {
	if state.Persisted {
		_ = saveTrafficReminderState(db, clientUUID, state, now)
	} else {
		trafficCache.SetDefault("traffic:"+clientUUID, state)
	}
}

func planTrafficReminder(db *gorm.DB, c models.Client, usage trafficUsageSnapshot, startThreshold, step float64, now time.Time) (trafficReminderState, int, bool) {
	state, err := loadTrafficReminderState(db, c.UUID)
	if err != nil {
		return trafficReminderState{}, 0, false
	}
	cycleKey := trafficreset.FromFields(c.TrafficResetDay, c.TrafficResetTime, c.TrafficResetTimezone).CycleKey(now)
	if usage.Limit <= 0 || usage.Used <= 0 {
		if state.Step != 0 {
			state.Cycle = cycleKey
			state.Limit = usage.Limit
			state.Type = usage.Type
			state.Step = 0
			updateTrafficReminderState(db, c.UUID, state, now)
		}
		return state, 0, false
	}

	if state.Cycle != cycleKey || state.Limit != usage.Limit || state.Type != usage.Type {
		state = trafficReminderState{
			Cycle:     cycleKey,
			Limit:     usage.Limit,
			Type:      usage.Type,
			Persisted: state.Persisted,
		}
		updateTrafficReminderState(db, c.UUID, state, now)
	}

	pct := float64(usage.Used) / float64(usage.Limit) * 100.0
	curStep, reached := nextTrafficReminderPercent(pct, startThreshold, step)
	if !reached {
		if state.Step != 0 {
			state.Step = 0
			updateTrafficReminderState(db, c.UUID, state, now)
		}
		return state, 0, false
	}

	// 当检测到当前进度小于历史记录时（例如流量校准下调或步长调整），仅回落水位不再重复告警。
	if curStep < state.Step {
		state.Step = curStep
		updateTrafficReminderState(db, c.UUID, state, now)
		return state, 0, false
	}

	if curStep > state.Step { // 只在进入新步进时提醒一次
		nextState := state
		nextState.Step = curStep
		return nextState, curStep, true
	}
	return state, 0, false
}

func evaluateTrafficReminder(db *gorm.DB, c models.Client, usage trafficUsageSnapshot, startThreshold, step float64, now time.Time) (int, bool) {
	nextState, curStep, shouldNotify := planTrafficReminder(db, c, usage, startThreshold, step, now)
	if !shouldNotify {
		return 0, false
	}
	_ = saveTrafficReminderState(db, c.UUID, nextState, now)
	return curStep, true
}

// nextTrafficReminderPercent reports the reminder mark for the current usage.
// The first mark is the configured start percentage. Later marks advance by step.
// Reaching the quota reports 100 even when that is not on the step grid.
func nextTrafficReminderPercent(usagePercent, startThreshold, step float64) (int, bool) {
	if startThreshold <= 0 || usagePercent < startThreshold {
		return 0, false
	}
	if step < 1 || step > 100 {
		step = 5
	}
	if usagePercent >= 100 {
		return 100, true
	}
	steps := int(math.Floor((usagePercent-startThreshold)/step + 1e-9))
	mark := int(math.Floor(startThreshold + float64(steps)*step + 1e-9))
	if mark < 1 {
		mark = 1
	}
	if mark > 99 {
		mark = 99
	}
	return mark, true
}

func currentTrafficUsage(client models.Client, up, down int64, now time.Time) trafficUsageSnapshot {
	limit, typeName := clients.EffectiveTrafficLimit(client, now)
	return trafficUsageSnapshot{
		Used:  computeUsedByType(typeName, up, down),
		Limit: limit,
		Type:  typeName,
	}
}

// CheckTraffic 检查各客户端流量使用情况。用量达到起始比例时提醒一次，之后每增加一个提醒幅度再提醒一次；满额时再提醒一次。
// 由外部协程每分钟调用一次
func CheckTraffic() {
	if err := clients.PersistTrafficDisplayFields(); err != nil {
		logger.Error("notifier", "failed to persist traffic cycle display fields", "error", err)
	}
	enabled, err := config.GetAs[bool](config.NotificationEnabledKey, false)
	if err != nil || !enabled {
		return
	}
	// 获取最新上报与客户端配置
	reports := agent_runtime.GetLatestReport()
	if len(reports) == 0 {
		return
	}
	cfg, err := config.GetAs[float64](config.TrafficLimitPercentageKey, 80.0)
	if err != nil {
		logger.Error("notifier", "failed to get traffic limit percentage", "error", err)
	}

	if cfg <= 0 {
		return
	}

	startThreshold := cfg
	if startThreshold < 0 {
		startThreshold = 0
	}
	step, stepErr := config.GetAs[float64](config.TrafficReminderStepKey, 5.0)
	if stepErr != nil || step < 1 || step > 100 {
		step = 5
	}

	allClients, err := clients.GetAllClientBasicInfo()
	if err != nil {
		return
	}

	db := dbcore.GetDBInstance()
	now := time.Now().UTC()
	calibrated, unavailable, err := trafficledger.CurrentCalibratedCycleState(context.Background(), db, now)
	if err != nil {
		logger.Error("notifier", "failed to read calibrated traffic usage", "error", err)
		return
	}
	for _, c := range allClients {
		if _, skip := unavailable[c.UUID]; skip {
			continue
		}
		r, ok := reports[c.UUID]
		if !ok || r == nil {
			continue
		}

		up, down := r.Network.TotalUp, r.Network.TotalDown
		if value, ok := calibrated[c.UUID]; ok {
			up, down = value.Up, value.Down
		}
		usage := currentTrafficUsage(c, up, down, now)
		if nextState, curStep, shouldNotify := planTrafficReminder(db, c, usage, startThreshold, step, now); shouldNotify {
			msg := fmt.Sprintf("used %d%% (%s / %s), type=%s", curStep, humanBytes(usage.Used), humanBytes(usage.Limit), usage.Type)
			if sendErr := messageSender.SendEvent(models.EventMessage{
				Kind:    messageSender.KindTraffic,
				Event:   "Traffic",
				Clients: []models.Client{c},
				Time:    time.Now().UTC(),
				Emoji:   "⚠️",
				Message: msg,
			}); sendErr == nil {
				_ = saveTrafficReminderState(db, c.UUID, nextState, now)
			}
		}
	}
}

func computeUsedByType(t string, up, down int64) int64 {
	return trafficledger.BillableUsage(t, up, down)
}

func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	// KMGTPE
	prefixes := []string{"K", "M", "G", "T", "P", "E"}
	if exp >= len(prefixes) {
		exp = len(prefixes) - 1
	}
	return fmt.Sprintf("%.2f %sB", float64(b)/float64(div), prefixes[exp])
}
