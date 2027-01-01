package mcp

import (
	"testing"
	"time"

	"github.com/nuomiiiii/lite/database/models"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestMCPResultWeakRecognizesDeliveryTimeout(t *testing.T) {
	if !mcpResultWeak(v2.TaskResultParams{Result: v2.DeliveryTimeoutTaskResult}) {
		t.Fatal("delivery timeout should be a weak MCP result")
	}
	if mcpResultWeak(v2.TaskResultParams{Result: "ok", ExitCode: 0}) {
		t.Fatal("successful output should not be weak")
	}
	if !mcpOutputWeak(v2.DeliveryTimeoutTaskResult) {
		t.Fatal("stored delivery timeout should be weak")
	}
	if mcpOutputWeak("hostname\n") {
		t.Fatal("real command output should not be weak")
	}
}

func TestCancelOperationToolReturnsDBErrorWithoutDispatchingCancel(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:mcp-cancel-dberr?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.MCPOperation{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	oldDB := database
	database = func() *gorm.DB { return db }
	t.Cleanup(func() { database = oldDB })

	agentUUID := "agent-cancel-dberr"
	t.Cleanup(func() { agent_runtime.RemoveV2EventQueue(agentUUID) })

	now := time.Now().UTC()
	lease := models.MCPLease{ID: "ls_cancel_err"}
	op := models.MCPOperation{
		ID:        "op_cancel_err",
		LeaseID:   lease.ID,
		AgentUUID: agentUUID,
		ToolName:  "exec",
		State:     opRunning,
		CreatedAt: now,
		Deadline:  now.Add(time.Minute),
	}
	if err := db.Create(&op).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`
		CREATE TRIGGER block_mcp_op_update
		BEFORE UPDATE ON mcp_operations
		BEGIN
			SELECT RAISE(FAIL, 'simulated db update error');
		END;
	`).Error; err != nil {
		t.Fatal(err)
	}

	if _, err := cancelOperationTool(lease, op.ID); err == nil {
		t.Fatal("expected cancelOperationTool to return DB update error")
	}
	if events := agent_runtime.TakeV2Events(agentUUID, nil, 8); len(events) != 0 {
		t.Fatalf("cancel event dispatched despite DB update error: %#v", events)
	}
}
