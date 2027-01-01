package api

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/nuomiiiii/lite/database/metricstore"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/database/trafficledger"
	"github.com/nuomiiiii/lite/pkg/metric"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestWSClientMetadataFailsClosedOnDBError(t *testing.T) {
	// Open an empty in-memory DB without migrating the clients table so the query fails.
	brokenDB, err := gorm.Open(sqlite.Open("file:ws-meta-fail-closed?mode=memory"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	wsClientMetaMu.Lock()
	prev := wsClientMetaCache
	wsClientMetaCache = wsClientMetaCacheEntry{}
	wsClientMetaMu.Unlock()
	t.Cleanup(func() {
		wsClientMetaMu.Lock()
		wsClientMetaCache = prev
		wsClientMetaMu.Unlock()
	})

	if _, _, err := loadWSClientMetadata(brokenDB); err == nil {
		t.Fatal("expected error from broken DB metadata query")
	}
	wsClientMetaMu.RLock()
	cached := wsClientMetaCache.hidden != nil
	wsClientMetaMu.RUnlock()
	if cached {
		t.Fatal("failed DB query must not populate wsClientMetaCache")
	}

	// Anonymous payload building must fail closed rather than exposing hidden nodes.
	if _, err := buildWSClientsPayload(context.Background(), brokenDB, false, "", ""); err == nil {
		t.Fatal("expected anonymous buildWSClientsPayload to fail closed on DB error")
	}

	// Valid DB with hidden node caches and filters correctly.
	goodDB, err := gorm.Open(sqlite.Open("file:ws-meta-good?mode=memory"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := goodDB.AutoMigrate(&models.Client{}); err != nil {
		t.Fatal(err)
	}
	if err := goodDB.Create(&models.Client{UUID: "secret-node", Name: "secret", Hidden: true, Group: "ops"}).Error; err != nil {
		t.Fatal(err)
	}
	hidden, groups, err := loadWSClientMetadata(goodDB)
	if err != nil {
		t.Fatalf("loadWSClientMetadata(goodDB): %v", err)
	}
	if !hidden["secret-node"] || groups["secret-node"] != "ops" {
		t.Fatalf("unexpected metadata: hidden=%v groups=%v", hidden, groups)
	}
}

func TestWSClientsPayloadIncludesOfflineCalibratedNodeAndInvalidatesCache(t *testing.T) {
	ctx := context.Background()
	store, err := metric.Open(ctx, metric.SQLite(
		fmt.Sprintf("file:ws-cal-metrics-%d?mode=memory&cache=shared", time.Now().UnixNano()),
		metric.WithMaxOpenConns(1),
	))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		metricstore.MetricNetTotalUp,
		metricstore.MetricNetTotalDown,
		metricstore.MetricTrafficUp,
		metricstore.MetricTrafficDown,
	} {
		if err := store.CreateMetric(ctx, metric.Definition{Name: name, Type: metric.TypeGauge, Unit: "bytes", RetentionDays: 2}); err != nil {
			t.Fatal(err)
		}
	}
	restoreStore := metricstore.SwapStoreForTest(store)
	t.Cleanup(func() {
		restoreStore()
		_ = store.Close()
	})

	db, err := gorm.Open(sqlite.Open("file:ws-calibrated-offline?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(
		&models.Client{},
		&models.TrafficDailyLedger{},
		&models.TrafficCycleFirstDay{},
		&models.TrafficCalibrationAdjustment{},
	); err != nil {
		t.Fatal(err)
	}
	resetDay := time.Now().In(trafficledger.BeijingLocation).Day()
	visible := models.Client{UUID: "ws-cal-visible", Token: "tok-ws-cal-visible", Name: "visible", Group: "prod", TrafficResetDay: &resetDay}
	secret := models.Client{UUID: "ws-cal-hidden", Token: "tok-ws-cal-hidden", Name: "secret", Hidden: true, Group: "prod", TrafficResetDay: &resetDay}
	if err := db.Create(&visible).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&secret).Error; err != nil {
		t.Fatal(err)
	}
	agent_runtime.DeleteLatestReport(visible.UUID)
	agent_runtime.DeleteLatestReport(secret.UUID)

	now := time.Now().UTC()
	_, cycle, err := trafficledger.CurrentTrafficCycleFor(visible, now)
	if err != nil {
		t.Fatal(err)
	}
	today := trafficledger.BeijingDay(now).Format(time.DateOnly)
	if err := db.Create(&models.TrafficCalibrationAdjustment{
		CalibrationID: "ws-cal-1",
		Client:        visible.UUID,
		Cycle:         cycle,
		Day:           today,
		UpDelta:       12345,
		DownDelta:     67890,
		TargetUp:      12345,
		TargetDown:    67890,
		CreatedAt:     now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.TrafficCalibrationAdjustment{
		CalibrationID: "ws-cal-2",
		Client:        secret.UUID,
		Cycle:         cycle,
		Day:           today,
		UpDelta:       999,
		DownDelta:     888,
		TargetUp:      999,
		TargetDown:    888,
		CreatedAt:     now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	trafficledger.InvalidateCalibratedCycleCache()
	t.Cleanup(trafficledger.InvalidateCalibratedCycleCache)

	// Guest snapshot must include visible offline calibrated node and exclude hidden node.
	raw, err := getCachedWSClientsSnapshot(context.Background(), db, false, "prod")
	if err != nil {
		t.Fatalf("getCachedWSClientsSnapshot: %v", err)
	}
	var parsed struct {
		Data wsClientsPayload `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal ws payload: %v", err)
	}
	rep, ok := parsed.Data.Data[visible.UUID]
	if !ok {
		t.Fatalf("expected offline calibrated node %s in ws payload", visible.UUID)
	}
	if rep.Network.TotalUp != 12345 || rep.Network.TotalDown != 67890 {
		t.Fatalf("unexpected calibrated totals: up=%d down=%d", rep.Network.TotalUp, rep.Network.TotalDown)
	}
	if _, leaked := parsed.Data.Data[secret.UUID]; leaked {
		t.Fatalf("hidden calibrated node %s must not be exposed to guests", secret.UUID)
	}

	// Updating calibration and invalidating must clear wsSnapshotCache immediately.
	if err := db.Create(&models.TrafficCalibrationAdjustment{
		CalibrationID: "ws-cal-3",
		Client:        visible.UUID,
		Cycle:         cycle,
		Day:           today,
		UpDelta:       10000,
		DownDelta:     20000,
		TargetUp:      22345,
		TargetDown:    87890,
		CreatedAt:     now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	trafficledger.InvalidateCalibratedCycleCache()

	rawAfter, err := getCachedWSClientsSnapshot(context.Background(), db, false, "prod")
	if err != nil {
		t.Fatalf("getCachedWSClientsSnapshot after invalidation: %v", err)
	}
	var parsedAfter struct {
		Data wsClientsPayload `json:"data"`
	}
	if err := json.Unmarshal(rawAfter, &parsedAfter); err != nil {
		t.Fatalf("unmarshal ws payload after invalidation: %v", err)
	}
	afterRep := parsedAfter.Data.Data[visible.UUID]
	if afterRep.Network.TotalUp != 22345 || afterRep.Network.TotalDown != 87890 {
		t.Fatalf("ws cache returned stale values: up=%d down=%d", afterRep.Network.TotalUp, afterRep.Network.TotalDown)
	}
}
