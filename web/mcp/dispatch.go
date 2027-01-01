package mcp

import (
	"time"

	"github.com/nuomiiiii/lite/database/models"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
	"github.com/nuomiiiii/lite/web/api/remote"
)

func enqueueAndPushV2Event(uuid, method string, params any) (bool, func()) {
	event, flushExpired := agent_runtime.EnqueueV2EventDeferred(uuid, method, params)
	if event.ID == "" {
		return false, flushExpired
	}
	if conn := agent_runtime.GetConnectedClient(uuid); conn != nil {
		payload := v2.Request{JSONRPC: v2.Version, Method: event.Method, Params: event.Params, ID: event.ID}
		if err := conn.WriteJSON(payload); err == nil {
			agent_runtime.MarkV2EventHandedOff(uuid, event.ID)
		}
	}
	return true, flushExpired
}

func dispatchGuardedMCPEvent(uuid, leaseID string, expiresAt time.Time, method string, params any, guardedCommit func(enqueue func() bool) bool) bool {
	dispatched := false
	var flushExpired []func()
	accepted := agent_runtime.GuardRemoteDelivery(func() bool {
		allowed, flushes := mcpDispatchAllowedDeferred(leaseID, uuid, expiresAt)
		flushExpired = append(flushExpired, flushes...)
		return allowed
	}, func() {
		enqueue := func() bool {
			ok, flush := enqueueAndPushV2Event(uuid, method, params)
			if flush != nil {
				flushExpired = append(flushExpired, flush)
			}
			return ok
		}
		if guardedCommit != nil {
			dispatched = guardedCommit(enqueue)
		} else {
			dispatched = enqueue()
		}
	})
	flushDeferredCallbacks(flushExpired)
	return accepted && dispatched
}

func dispatchMCPExec(uuid string, params v2.MCPExecParams) bool {
	return dispatchGuardedMCPEvent(uuid, params.LeaseID, params.ExpiresAt, v2.MethodAgentMCPExec, params, nil)
}

func dispatchMCPFile(uuid string, params v2.MCPFileParams) bool {
	return dispatchGuardedMCPEvent(uuid, params.LeaseID, params.ExpiresAt, v2.MethodAgentMCPFile, params, nil)
}

var (
	dispatchMCPFileFn     = dispatchMCPFile
	dispatchMCPTransferFn = dispatchMCPTransfer
	isRemoteMgmtEnabled   = remote.RemoteManagementEnabled
)

// dispatchMCPTransfer enforces the global lock ordering:
//
//	remoteDeliveryMu -> tr.dispatchMu -> mcpTransfersMu -> tr.mu
//
// Callers must NOT hold tr.dispatchMu when invoking dispatchMCPTransfer; instead
// pass guardedCommit to acquire tr.dispatchMu inside the remoteDeliveryMu
// critical section and decide whether to enqueue. tr.ioMu is never acquired
// inside remoteDeliveryMu or terminateTransferWithDispatch.
func dispatchMCPTransfer(uuid string, params v2.MCPTransferParams, guardedCommit func(enqueue func() bool) bool) bool {
	return dispatchGuardedMCPEvent(uuid, params.LeaseID, params.ExpiresAt, v2.MethodAgentMCPTransfer, params, guardedCommit)
}

func mcpDispatchAllowedDeferred(leaseID, uuid string, expiresAt time.Time) (bool, []func()) {
	if !isRemoteMgmtEnabled() || !isMCPEnabled() {
		return false, nil
	}
	lease, flushes, err := loadLiveLeaseDeferred(leaseID, time.Now().UTC())
	if err != nil {
		return false, flushes
	}
	return mcpDispatchMatchesLease(lease, uuid, expiresAt), flushes
}

func mcpDispatchMatchesLease(lease models.MCPLease, uuid string, expiresAt time.Time) bool {
	if expiresAt.IsZero() || !leaseContainsNode(lease, uuid) {
		return false
	}
	// In-flight params may still carry an earlier expiry after an extension.
	// Reject only work that claims to outlive the current grant.
	return !expiresAt.After(lease.ExpiresAt)
}

func mcpMethods() []string {
	return []string{
		v2.MethodAgentMCPExec,
		v2.MethodAgentMCPCancel,
		v2.MethodAgentMCPRenew,
		v2.MethodAgentMCPRevoke,
		v2.MethodAgentMCPFile,
		v2.MethodAgentMCPTransfer,
	}
}

func DrainMCPDelivery() []agent_runtime.RemovedV2Event {
	var flushExpired []func()
	removed := agent_runtime.DrainRemoteDelivery(func() []agent_runtime.RemovedV2Event {
		cancelAllTransfers(transferStateRevoked, "MCP is disabled")
		flushes, _ := revokeActiveLeasesDeferred("", "", reasonMCPOff)
		flushExpired = flushes
		return agent_runtime.RemoveAllV2EventsByMethods(mcpMethods()...)
	})
	flushDeferredCallbacks(flushExpired)
	return removed
}
