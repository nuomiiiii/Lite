package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/nuomiiiii/lite/database/models"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
	"github.com/nuomiiiii/lite/web/api/remote"
	"gorm.io/gorm"
)

const (
	transientOutputTTL           = 2 * time.Minute
	maxTransientOutputBytes      = 2 << 20
	maxTransientOutputEntries    = 32
	maxTransientOutputTotalBytes = 32 << 20
)

type transientOperationOutput struct {
	output    string
	truncated bool
	expiresAt time.Time
}

var (
	opWaitMu            sync.Mutex
	opWait              = map[string]chan struct{}{}
	createOpMu          sync.Mutex
	opTransientMu       sync.Mutex
	opTransientOutput   = map[string]transientOperationOutput{}
	opTransientBytesSum int64
)

func deleteTransientOutputLocked(opID string) {
	if prev, ok := opTransientOutput[opID]; ok {
		opTransientBytesSum -= int64(len(prev.output))
		if opTransientBytesSum < 0 {
			opTransientBytesSum = 0
		}
		delete(opTransientOutput, opID)
	}
}

func storeTransientOutput(opID, output string, truncated bool, now time.Time) {
	opTransientMu.Lock()
	defer opTransientMu.Unlock()
	for id, entry := range opTransientOutput {
		if !entry.expiresAt.After(now) {
			deleteTransientOutputLocked(id)
		}
	}
	deleteTransientOutputLocked(opID)
	newBytes := int64(len(output))
	for len(opTransientOutput) >= maxTransientOutputEntries ||
		(opTransientBytesSum+newBytes > maxTransientOutputTotalBytes && len(opTransientOutput) > 0) {
		var oldestID string
		var oldestExp time.Time
		for id, entry := range opTransientOutput {
			if oldestID == "" || entry.expiresAt.Before(oldestExp) {
				oldestID = id
				oldestExp = entry.expiresAt
			}
		}
		if oldestID == "" {
			break
		}
		deleteTransientOutputLocked(oldestID)
	}
	opTransientOutput[opID] = transientOperationOutput{
		output:    output,
		truncated: truncated,
		expiresAt: now.Add(transientOutputTTL),
	}
	opTransientBytesSum += newBytes
}

func peekTransientOutput(opID string) (string, bool, bool) {
	opTransientMu.Lock()
	entry, ok := opTransientOutput[opID]
	opTransientMu.Unlock()
	if !ok || time.Now().UTC().After(entry.expiresAt) {
		return "", false, false
	}
	return entry.output, entry.truncated, true
}

func downloadReadOmitted(raw string) bool {
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return false
	}
	if payload["content_omitted"] == true || payload["omitted"] == true {
		return true
	}
	if nested, ok := payload["data"].(map[string]any); ok && nested["content_omitted"] == true {
		return true
	}
	return false
}

func takeTransientOutput(opID string) (string, bool, bool) {
	opTransientMu.Lock()
	entry, ok := opTransientOutput[opID]
	if ok {
		deleteTransientOutputLocked(opID)
	}
	opTransientMu.Unlock()
	if !ok || time.Now().UTC().After(entry.expiresAt) {
		return "", false, false
	}
	return entry.output, entry.truncated, true
}

func pruneTransientOutputs(now time.Time) {
	opTransientMu.Lock()
	for id, entry := range opTransientOutput {
		if !entry.expiresAt.After(now) {
			deleteTransientOutputLocked(id)
		}
	}
	opTransientMu.Unlock()
}

func summarizeDownloadReadOutput(raw string) string {
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return `{"omitted":true}`
	}
	delete(payload, "content")
	if nested, ok := payload["data"].(map[string]any); ok {
		delete(nested, "content")
		nested["content_omitted"] = true
	} else {
		payload["content_omitted"] = true
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return `{"omitted":true}`
	}
	if len(encoded) > AdminOutputPreviewMax {
		return string(encoded[:AdminOutputPreviewMax])
	}
	return string(encoded)
}

func waitOperation(id string) <-chan struct{} {
	opWaitMu.Lock()
	defer opWaitMu.Unlock()
	ch, ok := opWait[id]
	if !ok {
		ch = make(chan struct{})
		opWait[id] = ch
	}
	return ch
}

func signalOperation(id string) {
	opWaitMu.Lock()
	ch := opWait[id]
	delete(opWait, id)
	opWaitMu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
}

func clearOperationWaiter(id string, ch <-chan struct{}) {
	if ch == nil {
		return
	}
	opWaitMu.Lock()
	var toClose chan struct{}
	if existing, ok := opWait[id]; ok && existing == ch {
		delete(opWait, id)
		toClose = existing
	}
	opWaitMu.Unlock()
	if toClose != nil {
		select {
		case <-toClose:
		default:
			close(toClose)
		}
	}
}

func runningOperationCount(leaseID string) int {
	var count int64
	_ = database().Model(&models.MCPOperation{}).
		Where("lease_id = ? AND finished_at IS NULL AND state IN ?", leaseID, []string{opAccepted, opRunning, opCancelRequested}).
		Count(&count).Error
	count += int64(remote.CountMCPLeaseSessions(leaseID))
	return int(count)
}

func createOperation(lease models.MCPLease, agentUUID, tool, idempotencyKey, digest string, deadline time.Time) (models.MCPOperation, bool, error) {
	return reserveOperation(lease, agentUUID, tool, idempotencyKey, digest, deadline, true)
}

func rememberIdempotentOperation(lease models.MCPLease, agentUUID, tool, idempotencyKey, digest string, deadline time.Time) (models.MCPOperation, bool, error) {
	return reserveOperation(lease, agentUUID, tool, idempotencyKey, digest, deadline, false)
}

func reserveOperation(lease models.MCPLease, agentUUID, tool, idempotencyKey, digest string, deadline time.Time, occupySlot bool) (models.MCPOperation, bool, error) {
	createOpMu.Lock()
	defer createOpMu.Unlock()
	now := time.Now().UTC()
	if idempotencyKey != "" {
		var existing models.MCPOperation
		err := database().Where("lease_id = ? AND idempotency_key = ?", lease.ID, idempotencyKey).First(&existing).Error
		if err == nil {
			if existing.RequestDigest != digest {
				return models.MCPOperation{}, false, errIdempotencyConflict
			}
			return existing, true, nil
		}
		if err != nil && err != gorm.ErrRecordNotFound {
			return models.MCPOperation{}, false, err
		}
	}
	if occupySlot && runningOperationCount(lease.ID) >= lease.MaxConcurrency {
		return models.MCPOperation{}, false, ErrConcurrency
	}
	id, err := newID("op_")
	if err != nil {
		return models.MCPOperation{}, false, err
	}
	op := models.MCPOperation{
		ID:             id,
		LeaseID:        lease.ID,
		AgentUUID:      agentUUID,
		ToolName:       tool,
		IdempotencyKey: idempotencyKey,
		RequestDigest:  digest,
		State:          opAccepted,
		Deadline:       deadline,
		CreatedAt:      now,
	}
	if err := database().Create(&op).Error; err != nil {
		if idempotencyKey != "" && isUniqueConflict(err) {
			var existing models.MCPOperation
			if findErr := database().Where("lease_id = ? AND idempotency_key = ?", lease.ID, idempotencyKey).First(&existing).Error; findErr == nil {
				if existing.RequestDigest != digest {
					return models.MCPOperation{}, false, errIdempotencyConflict
				}
				return existing, true, nil
			}
		}
		return models.MCPOperation{}, false, err
	}
	waitOperation(op.ID)
	return op, false, nil
}

func isUniqueConflict(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "duplicate")
}

var errIdempotencyConflict = errTool("idempotency key was reused with different arguments")

func CompleteOperation(taskID, agentUUID string, params v2.TaskResultParams) bool {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return false
	}
	var op models.MCPOperation
	if err := database().Where("id = ?", taskID).First(&op).Error; err != nil {
		return false
	}
	if op.AgentUUID != agentUUID {
		return false
	}
	agent_runtime.RemoveV2EventsByTaskID(agentUUID, taskID)
	if op.FinishedAt != nil && mcpResultWeak(params) {
		return true
	}
	if op.FinishedAt != nil && !mcpOutputWeak(op.Output) {
		return true
	}
	now := params.FinishedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	state := classifyTaskResult(params)
	output := params.Result
	truncated := false
	if op.ToolName == "file.download.read" {
		raw := params.Result
		if len(raw) > maxTransientOutputBytes {
			raw = raw[:maxTransientOutputBytes]
			truncated = true
		}
		storeTransientOutput(op.ID, raw, truncated, time.Now().UTC())
		if truncated {
			output = `{"omitted":true,"truncated":true}`
		} else {
			output = summarizeDownloadReadOutput(raw)
		}
	} else if len(output) > MaxOutputCache {
		output = output[:MaxOutputCache]
		truncated = true
	}
	if op.ToolName == "file.transfer.upload" || op.ToolName == "file.transfer.download" {
		if tr := findTransferByOperationID(op.LeaseID, op.ID); tr != nil && !tr.isTerminal() {
			tr.mu.Lock()
			curState := tr.State
			tr.mu.Unlock()
			if curState == transferStateReady {
				// Download has already been finalized and staged for client retrieval;
				// ignore any late agent task result so it cannot retroactively fail it.
				return true
			}
			if mcpResultWeak(params) && tr.isAgentActivated() {
				// Ignore stale delivery-timeout events once the agent has already
				// connected to the HTTP transfer data plane.
				return true
			}
			finalState := transferStateFailed
			opState := state
			if state == opExpired || state == opUnknown || mcpResultWeak(params) {
				finalState = transferStateExpired
				opState = opExpired
			} else if state == opCancelled {
				finalState = transferStateCancelled
			} else if finalState == transferStateFailed {
				opState = opFailed
			}
			terminateTransfer(tr, finalState, params.Result, opState)
			return true
		}
	}
	started := op.StartedAt
	if started == nil {
		started = &now
	}
	_ = database().Model(&op).Updates(map[string]any{
		"state":       state,
		"exit_code":   params.ExitCode,
		"output":      output,
		"truncated":   truncated || op.Truncated,
		"started_at":  started,
		"finished_at": now,
	}).Error
	signalOperation(op.ID)
	return true
}

func mcpResultWeak(params v2.TaskResultParams) bool {
	status := strings.ToLower(strings.TrimSpace(params.Status))
	result := strings.ToLower(strings.TrimSpace(params.Result))
	return status == v2.TaskResultStatusInterrupted ||
		result == strings.ToLower(v2.DeliveryTimeoutTaskResult) ||
		result == "execution status unknown"
}

func mcpOutputWeak(output string) bool {
	result := strings.ToLower(strings.TrimSpace(output))
	return result == "" || result == strings.ToLower(v2.DeliveryTimeoutTaskResult) || result == "execution status unknown"
}

func classifyTaskResult(params v2.TaskResultParams) string {
	status := strings.ToLower(strings.TrimSpace(params.Status))
	result := strings.ToLower(params.Result)
	switch {
	case status == v2.TaskResultStatusInterrupted || strings.Contains(result, "unknown"):
		return opUnknown
	case strings.Contains(result, "cancelled"):
		return opCancelled
	case strings.Contains(result, "expired") || strings.Contains(result, "deadline"):
		return opExpired
	case params.ExitCode == 0:
		return opSucceeded
	default:
		return opFailed
	}
}

func markOperationRunning(id string) {
	now := time.Now().UTC()
	_ = database().Model(&models.MCPOperation{}).Where("id = ? AND state = ?", id, opAccepted).Updates(map[string]any{
		"state":      opRunning,
		"started_at": now,
	}).Error
}

func expireOperation(id, message string) {
	now := time.Now().UTC()
	_ = database().Model(&models.MCPOperation{}).Where("id = ? AND finished_at IS NULL", id).Updates(map[string]any{
		"state":       opExpired,
		"output":      message,
		"exit_code":   -1,
		"finished_at": now,
	}).Error
	signalOperation(id)
}

func failOperation(id, message string) {
	now := time.Now().UTC()
	_ = database().Model(&models.MCPOperation{}).Where("id = ? AND finished_at IS NULL", id).Updates(map[string]any{
		"state":       opFailed,
		"output":      message,
		"exit_code":   -1,
		"finished_at": now,
	}).Error
	signalOperation(id)
}

func operationSucceeded(op models.MCPOperation) bool {
	return op.FinishedAt != nil && op.State == opSucceeded
}

func operationRetryable(op models.MCPOperation) bool {
	return op.FinishedAt != nil && (op.State == opFailed || op.State == opExpired)
}

func waitIfUnfinished(leaseID string, op models.MCPOperation) models.MCPOperation {
	if op.FinishedAt != nil {
		return op
	}
	select {
	case <-waitOperation(op.ID):
	case <-time.After(25 * time.Second):
	}
	if updated, err := loadOperation(leaseID, op.ID); err == nil {
		return updated
	}
	return op
}

func finishedOperationError(op models.MCPOperation) error {
	message := strings.TrimSpace(op.Output)
	if message == "" {
		message = op.State
	}
	return errTool(message)
}

func reopenRetryableOperation(id string) (bool, error) {
	result := database().Model(&models.MCPOperation{}).
		Where("id = ? AND finished_at IS NOT NULL AND state IN ?", id, []string{opFailed, opExpired}).
		Select("state", "output", "exit_code", "started_at", "finished_at").
		Updates(map[string]any{
			"state":       opAccepted,
			"output":      "",
			"exit_code":   0,
			"started_at":  gorm.Expr("NULL"),
			"finished_at": gorm.Expr("NULL"),
		})
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected != 1 {
		return false, nil
	}
	waitOperation(id)
	return true, nil
}

func claimRetryableOperation(lease models.MCPLease, opID string, occupySlot bool) (bool, error) {
	if occupySlot {
		createOpMu.Lock()
		defer createOpMu.Unlock()
		var current models.MCPOperation
		if err := database().Where("id = ?", opID).First(&current).Error; err != nil {
			return false, err
		}
		if !operationRetryable(current) {
			return false, nil
		}
		if runningOperationCount(lease.ID) >= lease.MaxConcurrency {
			return false, ErrConcurrency
		}
	}
	return reopenRetryableOperation(opID)
}

func resolveIdempotentReuse(lease models.MCPLease, op models.MCPOperation, occupySlot bool) (models.MCPOperation, bool, error) {
	op = waitIfUnfinished(lease.ID, op)
	if operationSucceeded(op) {
		return op, false, nil
	}
	if operationRetryable(op) {
		claimed, err := claimRetryableOperation(lease, op.ID, occupySlot)
		if err != nil {
			return op, false, err
		}
		if claimed {
			return op, true, nil
		}
		if updated, loadErr := loadOperation(lease.ID, op.ID); loadErr == nil {
			op = updated
		}
		op = waitIfUnfinished(lease.ID, op)
		if operationSucceeded(op) || op.FinishedAt == nil {
			return op, false, nil
		}
	}
	if op.FinishedAt == nil {
		return op, false, nil
	}
	return op, false, finishedOperationError(op)
}

func flushDeferredCallbacks(flushes []func()) {
	for _, fn := range flushes {
		if fn != nil {
			fn()
		}
	}
}

func cancelLeaseOperations(leaseID string) {
	stopLeaseOperations(leaseID, true)
}

func cancelLeaseOperationsDeferred(leaseID string) []func() {
	return stopLeaseOperationsDeferred(leaseID, true)
}

func stopLeaseOperations(leaseID string, revoke bool) {
	flushDeferredCallbacks(stopLeaseOperationsDeferred(leaseID, revoke))
}

func stopLeaseOperationsDeferred(leaseID string, revoke bool) []func() {
	// Terminate active transfers first so their terminal audit summaries are
	// persisted on MCPOperation before the generic loop stamps finished_at.
	cancelLeaseTransfers(leaseID, revoke)

	var ops []models.MCPOperation
	_ = database().Where("lease_id = ? AND state IN ?", leaseID, []string{opAccepted, opRunning, opCancelRequested}).Find(&ops).Error
	now := time.Now().UTC()
	agents := map[string]struct{}{}
	state := opCancelRequested
	if !revoke {
		state = opCancelled
	}
	var flushes []func()
	for _, op := range ops {
		_ = database().Model(&op).Updates(map[string]any{
			"state":       state,
			"finished_at": now,
		}).Error
		if _, flush := agent_runtime.DispatchV2EventDeferred(op.AgentUUID, v2.MethodAgentMCPCancel, v2.MCPCancelParams{
			OperationID: op.ID,
			LeaseID:     leaseID,
		}); flush != nil {
			flushes = append(flushes, flush)
		}
		agent_runtime.RemoveV2EventsByTaskID(op.AgentUUID, op.ID)
		agents[op.AgentUUID] = struct{}{}
		signalOperation(op.ID)
	}
	if revoke {
		// Include completed file/terminal operations on dynamically authorized nodes.
		var usedNodes []string
		_ = database().Model(&models.MCPOperation{}).Where("lease_id = ?", leaseID).
			Distinct("agent_uuid").Pluck("agent_uuid", &usedNodes).Error
		for _, uuid := range usedNodes {
			if uuid != "" {
				agents[uuid] = struct{}{}
			}
		}
		var lease models.MCPLease
		if err := database().Where("id = ?", leaseID).First(&lease).Error; err == nil {
			for _, uuid := range parseTargetUUIDs(lease.TargetUUIDs) {
				agents[uuid] = struct{}{}
			}
		}
		for uuid := range agents {
			if _, flush := agent_runtime.DispatchV2EventDeferred(uuid, v2.MethodAgentMCPRevoke, v2.MCPRevokeParams{LeaseID: leaseID}); flush != nil {
				flushes = append(flushes, flush)
			}
		}
	}
	forgetLeaseDownloads(leaseID)
	remote.CloseMCPLeaseSessions(leaseID)
	return flushes
}

func fileRequestID(opID string) string {
	sum := sha256.Sum256([]byte(opID))
	return hex.EncodeToString(sum[:8])
}

func loadOperation(leaseID, operationID string) (models.MCPOperation, error) {
	var op models.MCPOperation
	if err := database().Where("id = ? AND lease_id = ?", operationID, leaseID).First(&op).Error; err != nil {
		return models.MCPOperation{}, errTool("operation not found")
	}
	return op, nil
}

func outputSlice(output string, cursor, maxBytes int) (chunk string, next int, truncated bool) {
	if cursor < 0 {
		cursor = 0
	}
	if maxBytes <= 0 {
		maxBytes = DefaultReadBytes
	}
	if maxBytes > MaxReadBytes {
		maxBytes = MaxReadBytes
	}
	if cursor > len(output) {
		cursor = len(output)
	}
	end := cursor + maxBytes
	if end > len(output) {
		end = len(output)
	}
	return output[cursor:end], end, end < len(output)
}
