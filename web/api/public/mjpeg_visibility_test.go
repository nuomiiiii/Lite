package public

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/pkg/config"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	"github.com/nuomiiiii/lite/web/agent"
)

func TestMJPEGUsesGuestProjection(t *testing.T) {
	db := dbcore.GetDBInstance()
	id := uuid.NewString()
	node := models.Client{UUID: id, Token: uuid.NewString(), Name: "visible", Price: 123}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	agent.RecordReport(v2.Report{UUID: id, CPU: v2.CPUReport{Usage: 24}, Network: v2.NetworkReport{TotalDown: 1234}})
	t.Cleanup(func() {
		db.Delete(&node)
		agent.DeleteLatestReport(id)
		db.Where("key IN ?", []string{"guest_show_price", "guest_show_traffic"}).Delete(&config.ConfigItem{})
		config.InvalidateCache()
	})
	if err := config.SetMany(map[string]any{"guest_show_price": false, "guest_show_traffic": false}); err != nil {
		t.Fatal(err)
	}
	nodes, statuses, err := fetchNodeData(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].Name != "visible" || nodes[0].Price != 0 || statuses[id].NetTotalDown != 0 || statuses[id].CPU != 24 {
		t.Fatalf("unexpected guest data: %+v, %+v", nodes, statuses)
	}
}
