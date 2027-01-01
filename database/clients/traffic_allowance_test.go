package clients

import (
	"math"
	"testing"
	"time"

	"github.com/nuomiiiii/lite/database/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func trafficDay(day int) *int { return &day }

type legacyTrafficClient struct {
	UUID             string `gorm:"type:varchar(36);primaryKey"`
	Token            string `gorm:"type:varchar(64);not null"`
	Name             string
	Region           string
	TrafficLimit     int64
	TrafficLimitType string
	TrafficResetDay  *int
}

func (legacyTrafficClient) TableName() string { return "clients" }

func TestCurrentTrafficCycleUsesMostRecentBeijingResetDay(t *testing.T) {
	assert.Equal(t, "2026-07-26", currentTrafficCycle(trafficDay(26), time.Date(2026, 8, 1, 2, 0, 0, 0, time.UTC)))
	assert.Equal(t, "2026-08-01", currentTrafficCycle(trafficDay(1), time.Date(2026, 8, 1, 2, 0, 0, 0, time.UTC)))
	assert.Equal(t, "2026-02-28", currentTrafficCycle(trafficDay(31), time.Date(2026, 3, 1, 2, 0, 0, 0, time.UTC)))
	assert.Empty(t, currentTrafficCycle(trafficDay(0), time.Now()))
}

func TestCurrentTrafficCycleUsesConfiguredTimezoneAndClock(t *testing.T) {
	assert.Equal(t, "2026-08-15T12:38:12Z", currentTrafficCycleAt(trafficDay(15), "12:38:12", "UTC", time.Date(2026, 9, 15, 12, 38, 11, 0, time.UTC)))
	assert.Equal(t, "2026-09-15T12:38:12Z", currentTrafficCycleAt(trafficDay(15), "12:38:12", "UTC", time.Date(2026, 9, 15, 12, 38, 12, 0, time.UTC)))
}

func TestApplyClientDisplayFieldsAddsCurrentCycleResetTraffic(t *testing.T) {
	client := models.Client{
		Region: "🇺🇸", RegionOverride: "🇸🇬",
		TrafficLimit: 100, TrafficLimitType: "max", TrafficResetDay: trafficDay(26),
		TrafficResetAllowance: 50, TrafficResetCycle: "2026-07-26",
	}
	changed := applyClientDisplayFields(&client, time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	assert.False(t, changed)
	assert.Equal(t, "🇸🇬", client.Region)
	assert.Equal(t, int64(150), client.EffectiveTrafficLimit)
	assert.Equal(t, "max", client.EffectiveTrafficType)
}

func TestApplyClientDisplayFieldsExpiresPreviousCycleResetTraffic(t *testing.T) {
	client := models.Client{
		TrafficLimit: 100, TrafficLimitType: "max", TrafficResetDay: trafficDay(1),
		TrafficResetAllowance: 50, TrafficResetCycle: "2026-07-01",
	}
	changed := applyClientDisplayFields(&client, time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	assert.True(t, changed)
	assert.Zero(t, client.TrafficResetAllowance)
	assert.Empty(t, client.TrafficResetCycle)
	assert.Equal(t, int64(100), client.EffectiveTrafficLimit)
	assert.Equal(t, "max", client.EffectiveTrafficType)
}

func TestSaveClientNormalizesRegionAndBindsResetTrafficToCycle(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:traffic-allowance-save?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.Client{}))
	day := 26
	require.NoError(t, db.Create(&models.Client{UUID: "node-a", Token: "token-a", TrafficLimit: 100, TrafficResetDay: &day}).Error)

	require.NoError(t, saveClient(db, map[string]interface{}{
		"uuid": "node-a", "region_override": "sg", "traffic_reset_allowance": float64(50),
	}))
	var client models.Client
	require.NoError(t, db.First(&client, "uuid = ?", "node-a").Error)
	assert.Equal(t, "🇸🇬", client.RegionOverride)
	assert.Equal(t, int64(50), client.TrafficResetAllowance)
	assert.NotEmpty(t, client.TrafficResetCycle)
}

func TestSaveClientRebindsAllowanceWhenResetDayChanges(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:traffic-allowance-rebind?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.Client{}))
	oldDay := 26
	require.NoError(t, db.Create(&models.Client{
		UUID: "node-a", Token: "token-a", TrafficLimit: 100,
		TrafficResetDay: &oldDay, TrafficResetAllowance: 50, TrafficResetCycle: "2026-07-26",
	}).Error)

	require.NoError(t, saveClient(db, map[string]interface{}{
		"uuid": "node-a", "traffic_reset_day": float64(1),
	}))
	var client models.Client
	require.NoError(t, db.First(&client, "uuid = ?", "node-a").Error)
	require.NotNil(t, client.TrafficResetDay)
	assert.Equal(t, 1, *client.TrafficResetDay)
	assert.Equal(t, int64(50), client.TrafficResetAllowance)
	assert.Equal(t, currentTrafficCycle(trafficDay(1), time.Now().UTC()), client.TrafficResetCycle)
}

func TestSaveClientClearsAllowanceWhenResetDayIsDisabled(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:traffic-allowance-disable?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.Client{}))
	day := 26
	require.NoError(t, db.Create(&models.Client{
		UUID: "node-a", Token: "token-a", TrafficLimit: 100,
		TrafficResetDay: &day, TrafficResetAllowance: 50, TrafficResetCycle: "2026-07-26",
	}).Error)

	require.NoError(t, saveClient(db, map[string]interface{}{
		"uuid": "node-a", "traffic_reset_day": float64(0),
	}))
	var client models.Client
	require.NoError(t, db.First(&client, "uuid = ?", "node-a").Error)
	assert.Zero(t, client.TrafficResetAllowance)
	assert.Empty(t, client.TrafficResetCycle)
}

func TestToInt64RejectsFloatOutsideInt64Range(t *testing.T) {
	_, ok := toInt64(math.Exp2(63))
	assert.False(t, ok)
	_, ok = toInt64(math.Inf(1))
	assert.False(t, ok)
}

func TestLegacyClientTableMigratesResetAllowanceAndRegionOverride(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:traffic-allowance-legacy?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&legacyTrafficClient{}))
	day := 15
	require.NoError(t, db.Create(&legacyTrafficClient{
		UUID: "legacy-node", Token: "legacy-token", Name: "Legacy", Region: "US",
		TrafficLimit: 1024, TrafficLimitType: "max", TrafficResetDay: &day,
	}).Error)

	require.NoError(t, db.AutoMigrate(&models.Client{}))
	var migrated models.Client
	require.NoError(t, db.First(&migrated, "uuid = ?", "legacy-node").Error)
	assert.Equal(t, "Legacy", migrated.Name)
	assert.Equal(t, int64(1024), migrated.TrafficLimit)
	assert.Empty(t, migrated.RegionOverride)
	assert.Zero(t, migrated.TrafficResetAllowance)
	assert.Empty(t, migrated.TrafficResetCycle)
}

func TestApplyClientDisplayFieldsKeepsCurrentCustomCycleAllowance(t *testing.T) {
	client := models.Client{
		TrafficLimit: 100, TrafficLimitType: "sum", TrafficResetDay: trafficDay(15),
		TrafficResetTime: "12:38:12", TrafficResetTimezone: "UTC",
		TrafficResetAllowance: 50, TrafficResetCycle: "2026-09-15",
	}
	changed := applyClientDisplayFields(&client, time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC))
	assert.True(t, changed)
	assert.Equal(t, int64(50), client.TrafficResetAllowance)
	assert.Equal(t, "2026-09-15T12:38:12Z", client.TrafficResetCycle)
	assert.Equal(t, int64(150), client.EffectiveTrafficLimit)
}

func TestApplyClientDisplayFieldsDoesNotReuseOldPlanAfterClockChange(t *testing.T) {
	client := models.Client{
		TrafficLimit: 100, TrafficResetDay: trafficDay(15),
		TrafficResetTime: "12:38:12", TrafficResetTimezone: "UTC",
		TrafficResetAllowance: 50, TrafficResetCycle: "2026-09-15T00:00:00Z",
	}
	changed := applyClientDisplayFields(&client, time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC))
	assert.True(t, changed)
	assert.Zero(t, client.TrafficResetAllowance)
	assert.Empty(t, client.TrafficResetCycle)
}

func TestApplyClientDisplayFieldsKeepsDefaultBeijingDateKey(t *testing.T) {
	client := models.Client{
		TrafficLimit: 100, TrafficResetDay: trafficDay(15),
		TrafficResetAllowance: 50, TrafficResetCycle: "2026-09-15",
	}
	changed := applyClientDisplayFields(&client, time.Date(2026, 9, 20, 8, 0, 0, 0, time.UTC))
	assert.False(t, changed)
	assert.Equal(t, int64(50), client.TrafficResetAllowance)
	assert.Equal(t, "2026-09-15", client.TrafficResetCycle)
}

func TestSaveClientRebindsAllowanceWhenResetTimeChanges(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:traffic-allowance-rebind-time?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.Client{}))
	day := 15
	require.NoError(t, db.Create(&models.Client{
		UUID: "node-a", Token: "token-a", TrafficLimit: 100,
		TrafficResetDay: &day, TrafficResetTime: "00:00:00", TrafficResetTimezone: "UTC",
		TrafficResetAllowance: 50, TrafficResetCycle: "2026-09-15T00:00:00Z",
	}).Error)

	require.NoError(t, saveClient(db, map[string]interface{}{
		"uuid":               "node-a",
		"traffic_reset_time": "12:38:12",
	}))
	var client models.Client
	require.NoError(t, db.First(&client, "uuid = ?", "node-a").Error)
	assert.Equal(t, int64(50), client.TrafficResetAllowance)
	assert.Equal(t, currentTrafficCycleAt(trafficDay(15), "12:38:12", "UTC", time.Now().UTC()), client.TrafficResetCycle)
	assert.NotEqual(t, "2026-09-15T00:00:00Z", client.TrafficResetCycle)
}

func TestApplyClientDisplayFieldsAndPersistBatchesRollover(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:traffic-allowance-batch-rollover?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.Client{}))

	day1 := 1
	require.NoError(t, db.Create(&models.Client{
		UUID: "expired-1", Token: "tok-1", TrafficLimit: 100, TrafficResetDay: &day1,
		TrafficResetAllowance: 50, TrafficResetCycle: "2026-07-01",
	}).Error)
	require.NoError(t, db.Create(&models.Client{
		UUID: "expired-2", Token: "tok-2", TrafficLimit: 200, TrafficResetDay: &day1,
		TrafficResetAllowance: 75, TrafficResetCycle: "2026-07-01",
	}).Error)
	require.NoError(t, db.Create(&models.Client{
		UUID: "current-1", Token: "tok-3", TrafficLimit: 300, TrafficResetDay: &day1,
		TrafficResetAllowance: 25, TrafficResetCycle: "2026-08-01",
	}).Error)
	require.NoError(t, db.Create(&models.Client{
		UUID: "plain-1", Token: "tok-4", TrafficLimit: 400, TrafficResetDay: &day1,
	}).Error)

	var candidates []models.Client
	require.NoError(t, db.
		Select("uuid", "traffic_reset_day", "traffic_reset_time", "traffic_reset_timezone", "traffic_reset_allowance", "traffic_reset_cycle").
		Where("traffic_reset_allowance != 0 OR traffic_reset_cycle != ''").
		Find(&candidates).Error)
	assert.Len(t, candidates, 3, "plain clients without reset allowance/cycle must be skipped")

	now := time.Date(2026, time.August, 2, 0, 0, 0, 0, time.UTC)
	require.NoError(t, applyClientDisplayFieldsAndPersist(db, candidates, now))

	var expired1, expired2, current1 models.Client
	require.NoError(t, db.First(&expired1, "uuid = ?", "expired-1").Error)
	require.NoError(t, db.First(&expired2, "uuid = ?", "expired-2").Error)
	require.NoError(t, db.First(&current1, "uuid = ?", "current-1").Error)
	assert.Zero(t, expired1.TrafficResetAllowance)
	assert.Empty(t, expired1.TrafficResetCycle)
	assert.Zero(t, expired2.TrafficResetAllowance)
	assert.Empty(t, expired2.TrafficResetCycle)
	assert.Equal(t, int64(25), current1.TrafficResetAllowance)
	assert.Equal(t, "2026-08-01", current1.TrafficResetCycle)

	// Second pass with no pending rollovers is a clean no-op.
	require.NoError(t, applyClientDisplayFieldsAndPersist(db, []models.Client{current1}, now))
}
