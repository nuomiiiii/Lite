package notifier

import (
	"testing"
	"time"

	"github.com/nuomiiiii/lite/database/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func intPointer(value int) *int {
	return &value
}

func TestNextTrafficReminderPercentUsesConfiguredStep(t *testing.T) {
	mark, reached := nextTrafficReminderPercent(79.9, 80, 5)
	assert.False(t, reached)
	assert.Equal(t, 0, mark)

	mark, reached = nextTrafficReminderPercent(80, 80, 5)
	assert.True(t, reached)
	assert.Equal(t, 80, mark)

	mark, reached = nextTrafficReminderPercent(84.9, 80, 5)
	assert.Equal(t, 80, mark)

	mark, reached = nextTrafficReminderPercent(85, 80, 5)
	assert.Equal(t, 85, mark)

	mark, reached = nextTrafficReminderPercent(87, 80, 8)
	assert.Equal(t, 80, mark)
	mark, reached = nextTrafficReminderPercent(88, 80, 8)
	assert.Equal(t, 88, mark)

	mark, reached = nextTrafficReminderPercent(89, 80, 10)
	assert.Equal(t, 80, mark)
	mark, reached = nextTrafficReminderPercent(90, 80, 10)
	assert.Equal(t, 90, mark)

	mark, reached = nextTrafficReminderPercent(100, 80, 8)
	assert.Equal(t, 100, mark)

	mark, reached = nextTrafficReminderPercent(96, 80, 8)
	assert.Equal(t, 96, mark)

	// The historical 5-point ladder from 80 stays on the same marks.
	for _, pct := range []float64{80, 84, 85, 89, 90, 94, 95, 99, 100} {
		mark, reached = nextTrafficReminderPercent(pct, 80, 5)
		assert.True(t, reached)
		switch {
		case pct >= 100:
			assert.Equal(t, 100, mark)
		case pct >= 95:
			assert.Equal(t, 95, mark)
		case pct >= 90:
			assert.Equal(t, 90, mark)
		case pct >= 85:
			assert.Equal(t, 85, mark)
		default:
			assert.Equal(t, 80, mark)
		}
	}
}

func TestCurrentTrafficUsageIncludesCurrentCycleResetAllowance(t *testing.T) {
	const gib = int64(1024 * 1024 * 1024)
	client := models.Client{
		TrafficLimit:          100 * gib,
		TrafficLimitType:      "sum",
		TrafficResetDay:       intPointer(26),
		TrafficResetAllowance: 50 * gib,
		TrafficResetCycle:     "2026-07-26",
	}

	usage := currentTrafficUsage(
		client,
		70*gib,
		50*gib,
		time.Date(2026, time.August, 1, 0, 0, 0, 0, time.UTC),
	)

	assert.Equal(t, int64(120*gib), usage.Used)
	assert.Equal(t, int64(150*gib), usage.Limit)
	assert.Equal(t, "sum", usage.Type)
	assert.Equal(t, 80.0, float64(usage.Used)/float64(usage.Limit)*100)
}

func TestCurrentTrafficUsageDropsExpiredResetAllowance(t *testing.T) {
	client := models.Client{
		TrafficLimit:          100,
		TrafficLimitType:      "max",
		TrafficResetDay:       intPointer(26),
		TrafficResetAllowance: 50,
		TrafficResetCycle:     "2026-07-26",
	}

	usage := currentTrafficUsage(
		client,
		40,
		60,
		time.Date(2026, time.August, 26, 0, 0, 0, 0, time.UTC),
	)

	assert.Equal(t, int64(60), usage.Used)
	assert.Equal(t, int64(100), usage.Limit)
	assert.Equal(t, "max", usage.Type)
}

func TestCurrentTrafficUsageUsesConfiguredCountingMethod(t *testing.T) {
	tests := []struct {
		name     string
		typeName string
		want     int64
	}{
		{name: "sum", typeName: "sum", want: 100},
		{name: "maximum", typeName: "max", want: 70},
		{name: "minimum", typeName: "min", want: 30},
		{name: "upload", typeName: "up", want: 30},
		{name: "download", typeName: "down", want: 70},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usage := currentTrafficUsage(
				models.Client{TrafficLimit: 200, TrafficLimitType: tt.typeName},
				30,
				70,
				time.Date(2026, time.August, 1, 0, 0, 0, 0, time.UTC),
			)
			assert.Equal(t, tt.want, usage.Used)
			assert.Equal(t, int64(200), usage.Limit)
			assert.Equal(t, tt.typeName, usage.Type)
		})
	}
}

func TestTrafficReminderPersistsAcrossRestartAndResetsOnNewCycle(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:traffic-reminder-persist?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.Client{}, &models.TrafficReminderState{}))

	client := models.Client{
		UUID:            "node-persist-1",
		Name:            "node-persist-1",
		TrafficLimit:    1000,
		TrafficResetDay: intPointer(15),
	}
	require.NoError(t, db.Create(&client).Error)

	trafficCache.Flush()
	t1 := time.Date(2026, time.August, 20, 10, 0, 0, 0, time.UTC)
	usage85 := trafficUsageSnapshot{Used: 850, Limit: 1000, Type: "sum"}

	mark, notify := evaluateTrafficReminder(db, client, usage85, 80, 5, t1)
	assert.True(t, notify)
	assert.Equal(t, 85, mark)

	// Simulate server restart by clearing the in-memory cache.
	trafficCache.Flush()
	mark, notify = evaluateTrafficReminder(db, client, usage85, 80, 5, t1.Add(time.Minute))
	assert.False(t, notify, "restart must not re-send already notified threshold")
	assert.Equal(t, 0, mark)

	// Reaching the next step after restart must still notify.
	usage90 := trafficUsageSnapshot{Used: 900, Limit: 1000, Type: "sum"}
	mark, notify = evaluateTrafficReminder(db, client, usage90, 80, 5, t1.Add(2*time.Minute))
	assert.True(t, notify)
	assert.Equal(t, 90, mark)

	// Entering the next billing cycle resets persisted step and notifies again.
	trafficCache.Flush()
	tNextCycle := time.Date(2026, time.September, 16, 10, 0, 0, 0, time.UTC)
	mark, notify = evaluateTrafficReminder(db, client, usage85, 80, 5, tNextCycle)
	assert.True(t, notify)
	assert.Equal(t, 85, mark)

	// Downward calibration (90% -> 85%) lowers watermark without re-alerting, and rising back to 90% alerts again.
	mark, notify = evaluateTrafficReminder(db, client, usage90, 80, 5, tNextCycle.Add(time.Minute))
	assert.True(t, notify)
	assert.Equal(t, 90, mark)
	mark, notify = evaluateTrafficReminder(db, client, usage85, 80, 5, tNextCycle.Add(2*time.Minute))
	assert.False(t, notify, "downward adjustment must not re-alert")
	assert.Equal(t, 0, mark)
	mark, notify = evaluateTrafficReminder(db, client, usage90, 80, 5, tNextCycle.Add(3*time.Minute))
	assert.True(t, notify, "rising again after downward calibration should alert")
	assert.Equal(t, 90, mark)

	// Resetting usage to 0 clears persisted watermark so subsequent 85% alerts again.
	mark, notify = evaluateTrafficReminder(db, client, trafficUsageSnapshot{Used: 0, Limit: 1000, Type: "sum"}, 80, 5, tNextCycle.Add(4*time.Minute))
	assert.False(t, notify)
	trafficCache.Flush()
	mark, notify = evaluateTrafficReminder(db, client, usage85, 80, 5, tNextCycle.Add(5*time.Minute))
	assert.True(t, notify)
	assert.Equal(t, 85, mark)

	// Transient DB error must skip alerting rather than resetting Step to 0.
	brokenDB, err := gorm.Open(sqlite.Open("file:traffic-reminder-broken?mode=memory"), &gorm.Config{})
	require.NoError(t, err)
	trafficCache.Flush()
	mark, notify = evaluateTrafficReminder(brokenDB, client, usage85, 80, 5, tNextCycle.Add(6*time.Minute))
	assert.False(t, notify)
	assert.Equal(t, 0, mark)
}

func TestLoadTrafficReminderStateCachesNotFoundForUnlimitedNodes(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:traffic-reminder-negcache?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.Client{}, &models.TrafficReminderState{}))

	client := models.Client{UUID: "unlimited-node", Name: "unlimited-node"}
	require.NoError(t, db.Create(&client).Error)

	trafficCache.Flush()
	now := time.Date(2026, time.August, 20, 10, 0, 0, 0, time.UTC)
	_, mark, notify := planTrafficReminder(db, client, trafficUsageSnapshot{Used: 500, Limit: 0, Type: "sum"}, 80, 5, now)
	assert.False(t, notify)
	assert.Equal(t, 0, mark)

	// Second lookup must hit trafficCache (zero DB queries), verified by passing a DB without the table.
	brokenDB, err := gorm.Open(sqlite.Open("file:traffic-reminder-negcache-broken?mode=memory"), &gorm.Config{})
	require.NoError(t, err)
	state, err := loadTrafficReminderState(brokenDB, client.UUID)
	require.NoError(t, err)
	assert.False(t, state.Persisted)
	assert.Zero(t, state.Step)

	// ForgetClient must evict the negative cache entry cleanly.
	ForgetClient(client.UUID)
	_, err = loadTrafficReminderState(brokenDB, client.UUID)
	assert.Error(t, err)
}
