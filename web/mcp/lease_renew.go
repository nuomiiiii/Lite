package mcp

import (
	"strings"
	"sync"
	"time"

	"github.com/nuomiiiii/lite/database/models"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
	"github.com/nuomiiiii/lite/web/api/remote"
)

const executionLeaseWindow = 15 * time.Second

var mcpBGOnce sync.Once

func startMCPBackground() {
	mcpBGOnce.Do(func() {
		go runExecutionLeaseRenewal()
	})
}

func runExecutionLeaseRenewal() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	cleanupCounter := 0
	for range ticker.C {
		renewRunningExecutionLeases()
		cleanupCounter++
		if cleanupCounter >= 6 {
			cleanupCounter = 0
			now := time.Now().UTC()
			expireTimedOutOperations(now)
			pruneExpiredDownloads(now)
			pruneTransientOutputs(now)
			pruneExpiredTransfers(now)
		}
	}
}

const operationDeadlineExpiryGrace = 30 * time.Second

func expireTimedOutOperations(now time.Time) {
	cutoff := now.Add(-operationDeadlineExpiryGrace)
	var expired []models.MCPOperation
	if err := database().Where("state IN ? AND finished_at IS NULL AND deadline <= ?", []string{opAccepted, opRunning, opCancelRequested}, cutoff).
		Find(&expired).Error; err != nil {
		return
	}
	for _, op := range expired {
		CompleteOperation(op.ID, op.AgentUUID, v2.TaskResultParams{
			TaskID:     op.ID,
			Result:     "MCP execution deadline exceeded",
			ExitCode:   124,
			FinishedAt: now,
		})
	}
}

func renewRunningExecutionLeases() {
	if !mcpEnabled() || !remote.RemoteManagementEnabled() {
		return
	}
	now := time.Now().UTC()
	var ops []models.MCPOperation
	_ = database().Where("state IN ? AND finished_at IS NULL", []string{opAccepted, opRunning, opCancelRequested}).Find(&ops).Error
	grouped := map[string][]models.MCPOperation{}
	for _, op := range ops {
		key := op.LeaseID + "\n" + op.AgentUUID
		grouped[key] = append(grouped[key], op)
	}
	for key, group := range grouped {
		leaseID, agentUUID, _ := strings.Cut(key, "\n")
		if !groupHasLiveOperation(group, now) {
			continue
		}
		lease, err := loadLiveLease(leaseID, now)
		if err != nil || !leaseContainsNode(lease, agentUUID) {
			continue
		}
		deadline := minTime(lease.ExpiresAt, now.Add(executionLeaseWindow))
		if deadline.IsZero() || !deadline.After(now) {
			continue
		}
		agent_runtime.DispatchV2Event(agentUUID, v2.MethodAgentMCPRenew, v2.MCPRenewParams{
			LeaseID:                lease.ID,
			ExecutionLeaseDeadline: deadline,
		})
	}
}

func groupHasLiveOperation(ops []models.MCPOperation, now time.Time) bool {
	for _, op := range ops {
		if !op.Deadline.After(now) {
			continue
		}
		if op.ToolName == "file.transfer.download" {
			if tr := findTransferByOperationID(op.LeaseID, op.ID); tr != nil && tr.isDownloadReady() {
				continue
			}
		}
		return true
	}
	return false
}
