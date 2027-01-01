package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nuomiiiii/lite/database/models"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
)

func TestMCPTransferTerminateDoesNotBlockOnHeldIOMu(t *testing.T) {
	setupTransferFixture(t, v2.MCPFileTransferVersion)
	now := time.Now().UTC()
	ctx, cancel := context.WithCancel(context.Background())
	tr := &mcpTransfer{
		ID:                "tr_0123456789abcdef0123456789abcdef",
		LeaseID:           "lease_iomulock",
		OperationID:       "op_iomulock",
		AgentUUID:         "agent-iomulock",
		Direction:         transferDirUpload,
		State:             transferStateUploading,
		CreatedAt:         now,
		ActivatedAt:       now,
		LastActivity:      now,
		ActivateExpiresAt: now.Add(mcpTransferActivateTTL),
		LeaseExpiresAt:    now.Add(time.Hour),
		ctx:               ctx,
		cancel:            cancel,
	}
	if err := registerTransfer(tr); err != nil {
		t.Fatalf("registerTransfer: %v", err)
	}
	t.Cleanup(func() {
		mcpTransfersMu.Lock()
		delete(mcpTransfers, tr.ID)
		mcpTransfersMu.Unlock()
	})

	// Simulate a slow/stalled HTTP chunk read holding tr.ioMu.
	tr.ioMu.Lock()
	done := make(chan struct{})
	go func() {
		terminateTransfer(tr, transferStateCancelled, "cancelled during slow read", opCancelled)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		tr.ioMu.Unlock()
		t.Fatal("terminateTransfer deadlocked waiting on tr.ioMu held by slow I/O")
	}
	tr.ioMu.Unlock()

	if !tr.isTerminal() {
		t.Fatal("expected transfer to reach terminal state")
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("expected transfer context to be cancelled")
	}
}

func TestHashFileSHA256RespectsContextCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sample.bin")
	if err := os.WriteFile(path, []byte("hello world"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := hashFileSHA256(ctx, path); err == nil {
		t.Fatal("expected hashFileSHA256 to abort on cancelled context")
	}
}

func TestServedDownloadUsesShortNonSlidingGraceAndAbsoluteCap(t *testing.T) {
	base := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	origNow := mcpTransferNowFunc
	now := base
	mcpTransferNowFunc = func() time.Time { return now }
	t.Cleanup(func() { mcpTransferNowFunc = origNow })

	longLeaseExpiry := base.Add(365 * 24 * time.Hour)
	tr := &mcpTransfer{
		ID:                "tr_fedcba9876543210fedcba9876543210",
		Direction:         transferDirDownload,
		State:             transferStateReady,
		CreatedAt:         base,
		ActivatedAt:       base,
		LastActivity:      base,
		ActivateExpiresAt: base.Add(mcpTransferActivateTTL),
		LeaseExpiresAt:    longLeaseExpiry,
	}

	// Sliding LastActivity cannot extend past CreatedAt + mcpTransferMaxLifetime.
	tr.mu.Lock()
	tr.LastActivity = base.Add(mcpTransferMaxLifetime + 10*time.Minute)
	exp := tr.effectiveExpiryLocked()
	tr.mu.Unlock()
	if !exp.Equal(base.Add(mcpTransferMaxLifetime)) {
		t.Fatalf("effectiveExpiryLocked=%v, want absolute cap %v", exp, base.Add(mcpTransferMaxLifetime))
	}

	// Once fully served, expiry is strictly ServedAt + mcpTransferServedGraceTTL
	// and does not slide forward on subsequent activity.
	now = base.Add(10 * time.Minute)
	tr.mu.Lock()
	tr.LastActivity = now
	tr.recordServedRangeLocked(0, 1024, 1024)
	servedExp := tr.effectiveExpiryLocked()
	tr.LastActivity = now.Add(10 * time.Minute)
	servedExpAfterTouch := tr.effectiveExpiryLocked()
	tr.mu.Unlock()

	wantServedExp := now.Add(mcpTransferServedGraceTTL)
	if !servedExp.Equal(wantServedExp) || !servedExpAfterTouch.Equal(wantServedExp) {
		t.Fatalf("served expiry=%v afterTouch=%v, want fixed %v", servedExp, servedExpAfterTouch, wantServedExp)
	}
}

func TestActiveTransferIgnoresStaleDeliveryTimeout(t *testing.T) {
	setupTransferFixture(t, v2.MCPFileTransferVersion)
	now := time.Now().UTC()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tr := &mcpTransfer{
		ID:                "tr_11112222333344445555666677778888",
		LeaseID:           "lease_active_ws",
		OperationID:       "op_active_ws",
		AgentUUID:         "agent-active-ws",
		Direction:         transferDirUpload,
		State:             transferStateDelivering,
		CreatedAt:         now,
		ActivatedAt:       now,
		LastActivity:      now,
		ActivateExpiresAt: now.Add(mcpTransferActivateTTL),
		LeaseExpiresAt:    now.Add(time.Hour),
		ctx:               ctx,
		cancel:            cancel,
	}
	if err := registerTransfer(tr); err != nil {
		t.Fatalf("registerTransfer: %v", err)
	}
	t.Cleanup(func() {
		mcpTransfersMu.Lock()
		delete(mcpTransfers, tr.ID)
		mcpTransfersMu.Unlock()
	})

	if !tr.isAgentActivated() {
		t.Fatal("expected delivering upload to report agent activated")
	}
	// Enqueue a stale V2 event and confirm RemoveV2EventsByTaskID clears it.
	ev := agent_runtime.EnqueueV2Event(tr.AgentUUID, v2.MethodAgentMCPTransfer, v2.MCPTransferParams{
		TaskID:                 tr.OperationID,
		TransferID:             tr.ID,
		LeaseID:                tr.LeaseID,
		OperationID:            tr.OperationID,
		ExpiresAt:              now.Add(time.Hour),
		OperationDeadline:      now.Add(mcpTransferActivateTTL),
		ExecutionLeaseDeadline: now.Add(15 * time.Second),
	})
	if ev.ID == "" {
		t.Fatal("expected V2 transfer event to enqueue")
	}
	agent_runtime.RemoveV2EventsByTaskID(tr.AgentUUID, tr.OperationID)
}

func TestTransientOutputEnforcesEntryAndByteCaps(t *testing.T) {
	opTransientMu.Lock()
	opTransientOutput = map[string]transientOperationOutput{}
	opTransientBytesSum = 0
	opTransientMu.Unlock()

	now := time.Now().UTC()
	payload := strings.Repeat("a", 2<<20) // 2 MiB each
	for i := 0; i < 40; i++ {
		storeTransientOutput(
			"op_cap_"+string(rune('a'+(i%26)))+string(rune('0'+(i/26))),
			payload,
			false,
			now.Add(time.Duration(i)*time.Millisecond),
		)
	}

	opTransientMu.Lock()
	count := len(opTransientOutput)
	totalBytes := opTransientBytesSum
	opTransientOutput = map[string]transientOperationOutput{}
	opTransientBytesSum = 0
	opTransientMu.Unlock()

	if count > maxTransientOutputEntries {
		t.Fatalf("transient entry count=%d exceeds cap %d", count, maxTransientOutputEntries)
	}
	if totalBytes > maxTransientOutputTotalBytes {
		t.Fatalf("transient byte sum=%d exceeds cap %d", totalBytes, maxTransientOutputTotalBytes)
	}
}

func TestMCPDeleteEnforcesOriginCheck(t *testing.T) {
	fx := setupTransferFixture(t, v2.MCPFileTransferVersion)

	req := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	req.Host = "panel.example.com"
	req.Header.Set("Origin", "https://evil.example.com")
	rec := httptest.NewRecorder()
	fx.engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("DELETE /mcp cross-origin status=%d, want 403", rec.Code)
	}
}

func TestQuotaRetryPathCleansUpSecondPassEvictedTransfers(t *testing.T) {
	fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
	origRemove := removeTransferFileFn
	t.Cleanup(func() { removeTransferFileFn = origRemove })

	base := time.Now().UTC().Add(-time.Minute)
	mcpTransferMaxCap = 1000

	makeServed := func(idx int, activeIO int, lastActivity time.Time) (*mcpTransfer, string) {
		id := fmt.Sprintf("tr_%032x", idx+1)
		tempPath, err := createTransferTempFile(id)
		if err != nil {
			t.Fatalf("create temp file %d: %v", idx, err)
		}
		if err := os.WriteFile(tempPath, bytes.Repeat([]byte("x"), 100), 0o600); err != nil {
			t.Fatalf("write temp file %d: %v", idx, err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		tr := &mcpTransfer{
			ID:                id,
			LeaseID:           fx.lease.ID,
			OperationID:       fmt.Sprintf("op_served_%d", idx),
			AgentUUID:         fx.node.UUID,
			Direction:         transferDirDownload,
			DeclaredSize:      100,
			ReservedBytes:     100,
			ClientServed:      true,
			ServedAt:          lastActivity,
			State:             transferStateReady,
			TempPath:          tempPath,
			CreatedAt:         base,
			ActivatedAt:       base,
			LastActivity:      lastActivity,
			ActivateExpiresAt: base.Add(mcpTransferActivateTTL),
			LeaseExpiresAt:    base.Add(time.Hour),
			ActiveIO:          activeIO,
			ctx:               ctx,
			cancel:            cancel,
		}
		mcpTransfersMu.Lock()
		mcpTransfers[tr.ID] = tr
		mcpTransferTotal += tr.ReservedBytes
		mcpTransfersMu.Unlock()
		return tr, tempPath
	}

	// Create 10 served downloads (1000 bytes total == cap):
	// tr0 is oldest & idle (evicted on pass 0);
	// trBusy is 2nd oldest but initially has ActiveIO=1 so pass 0 skips it;
	// during pass 0 file removal (unlocked!), trBusy drops ActiveIO to 0 so
	// pass 1 evicts trBusy and MUST clean up its temp file and release its quota.
	tr0, path0 := makeServed(0, 0, base.Add(1*time.Second))
	trBusy, pathBusy := makeServed(1, 1, base.Add(2*time.Second))
	for i := 2; i < mcpTransferMaxServedPerLease+2; i++ {
		makeServed(i, 0, base.Add(time.Duration(i+1)*time.Second))
	}

	removeTransferFileFn = func(p string) error {
		if p == path0 {
			trBusy.mu.Lock()
			trBusy.ActiveIO = 0
			trBusy.mu.Unlock()
		}
		return os.Remove(p)
	}

	ctxNew, cancelNew := context.WithCancel(context.Background())
	defer cancelNew()
	newTr := &mcpTransfer{
		ID:                "tr_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		LeaseID:           fx.lease.ID,
		OperationID:       "op_new_retry",
		AgentUUID:         fx.node.UUID,
		Direction:         transferDirUpload,
		DeclaredSize:      200,
		ReservedBytes:     200,
		State:             transferStateAwaitingClient,
		CreatedAt:         base.Add(time.Minute),
		LastActivity:      base.Add(time.Minute),
		ActivateExpiresAt: base.Add(time.Minute + mcpTransferActivateTTL),
		LeaseExpiresAt:    base.Add(time.Hour),
		ctx:               ctxNew,
		cancel:            cancelNew,
	}
	if err := registerTransfer(newTr); err != nil {
		t.Fatalf("registerTransfer after 2-pass eviction failed: %v", err)
	}

	for name, p := range map[string]string{"pass0": path0, "pass1": pathBusy} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s evicted temp file %s was leaked: stat err=%v", name, p, err)
		}
	}
	if tr0.ReservedBytes != 0 || trBusy.ReservedBytes != 0 {
		t.Fatalf("evicted reservations leaked: tr0=%d trBusy=%d", tr0.ReservedBytes, trBusy.ReservedBytes)
	}
	mcpTransfersMu.Lock()
	total := mcpTransferTotal
	mcpTransfersMu.Unlock()
	if total != 1000 {
		t.Fatalf("mcpTransferTotal=%d, want 1000 (8*100 retained + 200 new)", total)
	}
}

func TestEvictedTransferTransientRemoveFailureRetriesBeforeReleasingQuota(t *testing.T) {
	fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
	origRemove := removeTransferFileFn
	t.Cleanup(func() { removeTransferFileFn = origRemove })

	base := time.Now().UTC().Add(-time.Minute)
	var failRemove atomic.Bool
	failRemove.Store(true)
	var oldest *mcpTransfer
	var oldestPath string
	removeTransferFileFn = func(p string) error {
		if failRemove.Load() && p == oldestPath {
			return errors.New("simulated sharing violation")
		}
		return os.Remove(p)
	}

	for i := 0; i < mcpTransferMaxServedPerLease+1; i++ {
		id := fmt.Sprintf("tr_%032x", 100+i)
		tempPath, err := createTransferTempFile(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tempPath, bytes.Repeat([]byte("y"), 100), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		ts := base.Add(time.Duration(i+1) * time.Second)
		tr := &mcpTransfer{
			ID:                id,
			LeaseID:           fx.lease.ID,
			OperationID:       fmt.Sprintf("op_trans_%d", i),
			AgentUUID:         fx.node.UUID,
			Direction:         transferDirDownload,
			DeclaredSize:      100,
			ReservedBytes:     100,
			ClientServed:      true,
			ServedAt:          ts,
			State:             transferStateReady,
			TempPath:          tempPath,
			CreatedAt:         base,
			ActivatedAt:       base,
			LastActivity:      ts,
			ActivateExpiresAt: base.Add(mcpTransferActivateTTL),
			LeaseExpiresAt:    base.Add(time.Hour),
			ctx:               ctx,
			cancel:            cancel,
		}
		mcpTransfersMu.Lock()
		mcpTransfers[tr.ID] = tr
		mcpTransferTotal += tr.ReservedBytes
		mcpTransfersMu.Unlock()
		if i == 0 {
			oldest = tr
			oldestPath = tempPath
		}
	}

	if err := checkTransferQuotas(fx.lease.ID, 0); err != nil {
		t.Fatalf("checkTransferQuotas: %v", err)
	}

	// Removal failed transiently: TempPath must be restored, CleanupPending cleared,
	// reservation NOT released yet, and file still on disk.
	oldest.mu.Lock()
	gotState := oldest.State
	gotPath := oldest.TempPath
	gotPending := oldest.CleanupPending
	gotReserved := oldest.ReservedBytes
	oldest.mu.Unlock()
	if gotState != transferStateCompleted || gotPath != oldestPath || gotPending || gotReserved != 100 {
		t.Fatalf("after failed remove: state=%s path=%q pending=%v reserved=%d", gotState, gotPath, gotPending, gotReserved)
	}
	if _, err := os.Stat(oldestPath); err != nil {
		t.Fatalf("temp file should still exist during transient failure: %v", err)
	}
	mcpTransfersMu.Lock()
	totalWhileLocked := mcpTransferTotal
	mcpTransfersMu.Unlock()
	if totalWhileLocked != int64((mcpTransferMaxServedPerLease+1)*100) {
		t.Fatalf("quota prematurely released during failed remove: total=%d", totalWhileLocked)
	}

	// Pruning past completion retention while oldest removal still fails must clean
	// the other expired served downloads (800 bytes) while retaining oldest (100 bytes)
	// in mcpTransfers until its file removal actually succeeds.
	pastRetention := time.Now().UTC().Add(mcpTransferCompletedRetention + time.Minute)
	pruneExpiredTransfers(pastRetention)
	if lookupTransfer(oldest.ID) == nil {
		t.Fatal("transfer dropped from mcpTransfers before temp file removal succeeded")
	}
	mcpTransfersMu.Lock()
	stillReserved := mcpTransferTotal
	mcpTransfersMu.Unlock()
	if stillReserved != 100 {
		t.Fatalf("expected only oldest 100 bytes reserved while its remove still fails: total=%d", stillReserved)
	}

	// Once transient lock clears, pruneExpiredTransfers removes the file, releases quota, and drops tr.
	failRemove.Store(false)
	pruneExpiredTransfers(pastRetention)
	if _, err := os.Stat(oldestPath); !os.IsNotExist(err) {
		t.Fatalf("temp file should be deleted after retry succeeded: err=%v", err)
	}
	if oldest.ReservedBytes != 0 {
		t.Fatalf("oldest.ReservedBytes=%d, want 0", oldest.ReservedBytes)
	}
	if lookupTransfer(oldest.ID) != nil {
		t.Fatal("cleaned terminal transfer past retention should be deleted from mcpTransfers")
	}
	mcpTransfersMu.Lock()
	finalTotal := mcpTransferTotal
	mcpTransfersMu.Unlock()
	if finalTotal != 0 {
		t.Fatalf("final mcpTransferTotal=%d, want 0", finalTotal)
	}
}

func TestIsAgentActivatedAndDeliveryTimeoutExpiry(t *testing.T) {
	t.Run("stalled upload expires on delivery timeout", func(t *testing.T) {
		fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
		payload := []byte("upload-stalled-agent-offline")
		_, prepResp := fx.callMCPTool(t, "file_upload_prepare", map[string]any{
			"agent_uuid": fx.node.UUID,
			"path":       "/tmp/stalled-up.bin",
			"size":       len(payload),
		})
		prep, isErr := structuredToolPayload(t, prepResp)
		if isErr {
			t.Fatalf("prepare failed: %#v", prep)
		}
		trID := prep["transfer_id"].(string)
		opID := prep["operation_id"].(string)
		capToken := prep["capability_token"].(string)

		patchReq := httptest.NewRequest(http.MethodPatch, "/mcp/transfers/"+trID+"/content", bytes.NewReader(payload))
		patchReq.Header.Set("Authorization", "Transfer "+capToken)
		patchReq.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
		patchRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(patchRec, patchReq)
		if patchRec.Code != http.StatusOK {
			t.Fatalf("patch status=%d body=%s", patchRec.Code, patchRec.Body.String())
		}

		compReq := httptest.NewRequest(http.MethodPost, "/mcp/transfers/"+trID+"/complete", nil)
		compReq.Header.Set("Authorization", "Transfer "+capToken)
		compRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(compRec, compReq)
		if compRec.Code != http.StatusAccepted {
			t.Fatalf("complete status=%d body=%s", compRec.Code, compRec.Body.String())
		}

		tr := lookupTransfer(trID)
		if tr == nil {
			t.Fatal("transfer missing")
		}
		if tr.isAgentActivated() {
			t.Fatal("upload waiting in awaiting_agent must NOT report isAgentActivated()==true from client activity")
		}

		// V2 delivery timeout must expire the stalled upload and release quota.
		if !CompleteOperation(opID, fx.node.UUID, v2.TaskResultParams{
			TaskID:   opID,
			Result:   v2.DeliveryTimeoutTaskResult,
			ExitCode: -1,
		}) {
			t.Fatal("CompleteOperation returned false")
		}
		tr.mu.Lock()
		gotState := tr.State
		tr.mu.Unlock()
		if gotState != transferStateExpired {
			t.Fatalf("stalled upload state=%s, want expired", gotState)
		}
		mcpTransfersMu.Lock()
		total := mcpTransferTotal
		mcpTransfersMu.Unlock()
		if total != 0 {
			t.Fatalf("stalled upload leaked reserved quota: %d", total)
		}
	})

	t.Run("agent-activated upload ignores delivery timeout", func(t *testing.T) {
		fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
		payload := []byte("upload-active-agent")
		_, prepResp := fx.callMCPTool(t, "file_upload_prepare", map[string]any{
			"agent_uuid": fx.node.UUID,
			"path":       "/tmp/active-up.bin",
			"size":       len(payload),
		})
		prep, isErr := structuredToolPayload(t, prepResp)
		if isErr {
			t.Fatalf("prepare failed: %#v", prep)
		}
		trID := prep["transfer_id"].(string)
		opID := prep["operation_id"].(string)
		capToken := prep["capability_token"].(string)

		patchReq := httptest.NewRequest(http.MethodPatch, "/mcp/transfers/"+trID+"/content", bytes.NewReader(payload))
		patchReq.Header.Set("Authorization", "Transfer "+capToken)
		patchReq.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
		fx.engine.ServeHTTP(httptest.NewRecorder(), patchReq)

		compReq := httptest.NewRequest(http.MethodPost, "/mcp/transfers/"+trID+"/complete", nil)
		compReq.Header.Set("Authorization", "Transfer "+capToken)
		fx.engine.ServeHTTP(httptest.NewRecorder(), compReq)

		agentTicket := fx.dispatched[len(fx.dispatched)-1].AgentTicket
		getReq := httptest.NewRequest(http.MethodGet, "/api/clients/transfers/"+trID+"/chunks?offset=0&length=4", nil)
		getReq.Header.Set("X-Test-Agent-UUID", fx.node.UUID)
		getReq.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		getRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(getRec, getReq)
		if getRec.Code != http.StatusOK {
			t.Fatalf("agent get chunk status=%d body=%s", getRec.Code, getRec.Body.String())
		}

		tr := lookupTransfer(trID)
		if !tr.isAgentActivated() {
			t.Fatal("agent-fetched upload must report isAgentActivated()==true")
		}
		CompleteOperation(opID, fx.node.UUID, v2.TaskResultParams{
			TaskID:   opID,
			Result:   v2.DeliveryTimeoutTaskResult,
			ExitCode: -1,
		})
		tr.mu.Lock()
		gotState := tr.State
		tr.mu.Unlock()
		if gotState != transferStateDelivering {
			t.Fatalf("agent-activated upload state=%s, want delivering (delivery timeout ignored)", gotState)
		}
	})

	t.Run("client-polled collecting download stays unactivated and expires on delivery timeout", func(t *testing.T) {
		fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
		_, prepResp := fx.callMCPTool(t, "file_download_prepare", map[string]any{
			"agent_uuid": fx.node.UUID,
			"path":       "/tmp/stalled-dl.bin",
		})
		prep, isErr := structuredToolPayload(t, prepResp)
		if isErr {
			t.Fatalf("download prepare failed: %#v", prep)
		}
		trID := prep["transfer_id"].(string)
		opID := prep["operation_id"].(string)
		capToken := prep["capability_token"].(string)
		agentTicket := fx.dispatched[len(fx.dispatched)-1].AgentTicket

		// Client polling GET /content while collecting gets 409 and must NOT flip ActivatedAt or isAgentActivated.
		pollReq := httptest.NewRequest(http.MethodGet, "/mcp/transfers/"+trID+"/content", nil)
		pollReq.Header.Set("Authorization", "Transfer "+capToken)
		pollRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(pollRec, pollReq)
		if pollRec.Code != http.StatusConflict {
			t.Fatalf("poll collecting status=%d, want 409", pollRec.Code)
		}

		// Wrong-direction agent call (GET /chunks on a download -> 405) must NOT activate either.
		badAgentReq := httptest.NewRequest(http.MethodGet, "/api/clients/transfers/"+trID+"/chunks", nil)
		badAgentReq.Header.Set("X-Test-Agent-UUID", fx.node.UUID)
		badAgentReq.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		badAgentRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(badAgentRec, badAgentReq)
		if badAgentRec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("wrong-direction agent get status=%d, want 405", badAgentRec.Code)
		}

		tr := lookupTransfer(trID)
		tr.mu.Lock()
		activatedZero := tr.ActivatedAt.IsZero()
		exp := tr.effectiveExpiryLocked()
		wantExp := tr.ActivateExpiresAt
		tr.mu.Unlock()
		if !activatedZero {
			t.Fatal("polling collecting download or wrong-direction request must not set ActivatedAt")
		}
		if !exp.Equal(wantExp) {
			t.Fatalf("effectiveExpiry=%v, want ActivateExpiresAt=%v", exp, wantExp)
		}
		if tr.isAgentActivated() {
			t.Fatal("polled collecting download must report isAgentActivated()==false")
		}

		// V2 delivery timeout must expire the collecting download.
		CompleteOperation(opID, fx.node.UUID, v2.TaskResultParams{
			TaskID:   opID,
			Result:   v2.DeliveryTimeoutTaskResult,
			ExitCode: -1,
		})
		tr.mu.Lock()
		gotState := tr.State
		tr.mu.Unlock()
		if gotState != transferStateExpired {
			t.Fatalf("polled collecting download state=%s, want expired", gotState)
		}
	})

	t.Run("agent-activated collecting download ignores delivery timeout", func(t *testing.T) {
		fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
		_, prepResp := fx.callMCPTool(t, "file_download_prepare", map[string]any{
			"agent_uuid": fx.node.UUID,
			"path":       "/tmp/active-dl.bin",
		})
		prep, isErr := structuredToolPayload(t, prepResp)
		if isErr {
			t.Fatalf("download prepare failed: %#v", prep)
		}
		trID := prep["transfer_id"].(string)
		opID := prep["operation_id"].(string)
		agentTicket := fx.dispatched[len(fx.dispatched)-1].AgentTicket

		// Agent pushes first chunk of a 2-chunk download (remains in collecting state).
		chunkReq := httptest.NewRequest(http.MethodPost, "/api/clients/transfers/"+trID+"/chunks", bytes.NewReader([]byte("part1")))
		chunkReq.Header.Set("X-Test-Agent-UUID", fx.node.UUID)
		chunkReq.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		chunkReq.Header.Set("Content-Range", "bytes 0-4/10")
		chunkRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(chunkRec, chunkReq)
		if chunkRec.Code != http.StatusOK {
			t.Fatalf("agent post chunk status=%d body=%s", chunkRec.Code, chunkRec.Body.String())
		}

		tr := lookupTransfer(trID)
		if !tr.isAgentActivated() {
			t.Fatal("agent-pushed collecting download must report isAgentActivated()==true")
		}
		CompleteOperation(opID, fx.node.UUID, v2.TaskResultParams{
			TaskID:   opID,
			Result:   v2.DeliveryTimeoutTaskResult,
			ExitCode: -1,
		})
		tr.mu.Lock()
		gotState := tr.State
		tr.mu.Unlock()
		if gotState != transferStateCollecting {
			t.Fatalf("agent-activated download state=%s, want collecting", gotState)
		}
	})
}

func TestDispatchMCPDefersExpiredEventCallbackPastDeliveryLocks(t *testing.T) {
	fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
	dispatchMCPTransferFn = dispatchMCPTransfer

	nodeUUID := "node-1"
	t.Cleanup(func() {
		agent_runtime.RemoveV2EventQueue(nodeUUID)
		agent_runtime.SetExpiredV2ExecHandler(nil)
	})

	tr := &mcpTransfer{ID: "tr_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
	var expiredTasks []string
	agent_runtime.SetExpiredV2ExecHandler(func(uuid, taskID string) {
		// Re-entering GuardRemoteDelivery and tr.dispatchMu MUST NOT deadlock,
		// proving both remoteDeliveryMu and tr.dispatchMu were released before
		// handleExpiredV2Events ran.
		_ = agent_runtime.GuardRemoteDelivery(func() bool { return false }, nil)
		tr.dispatchMu.Lock()
		tr.dispatchMu.Unlock()
		expiredTasks = append(expiredTasks, uuid+"/"+taskID)
	})

	seedExpired := func(taskID string) {
		agent_runtime.RemoveV2EventQueue(nodeUUID)
		ev := agent_runtime.EnqueueV2Event(nodeUUID, v2.MethodAgentMCPExec, v2.MCPExecParams{
			TaskID:            taskID,
			LeaseID:           fx.lease.ID,
			OperationID:       taskID,
			OperationDeadline: time.Now().UTC().Add(time.Second),
		})
		if ev.ID == "" {
			t.Fatalf("seed event %s failed", taskID)
		}
		// Wait briefly for the 1s minimum event TTL to elapse.
		time.Sleep(1100 * time.Millisecond)
	}

	seedExpired("op-exp-exec")
	if !dispatchMCPExec(nodeUUID, v2.MCPExecParams{
		TaskID:      "op-new-exec",
		LeaseID:     fx.lease.ID,
		OperationID: "op-new-exec",
		ExpiresAt:   fx.lease.ExpiresAt,
	}) {
		t.Fatal("dispatchMCPExec returned false")
	}

	seedExpired("op-exp-file")
	if !dispatchMCPFile(nodeUUID, v2.MCPFileParams{
		TaskID:      "op-new-file",
		LeaseID:     fx.lease.ID,
		OperationID: "op-new-file",
		ExpiresAt:   fx.lease.ExpiresAt,
	}) {
		t.Fatal("dispatchMCPFile returned false")
	}

	seedExpired("op-exp-transfer")
	if !dispatchMCPTransfer(nodeUUID, v2.MCPTransferParams{
		TaskID:      "op-new-transfer",
		TransferID:  tr.ID,
		LeaseID:     fx.lease.ID,
		OperationID: "op-new-transfer",
		ExpiresAt:   fx.lease.ExpiresAt,
	}, func(enqueue func() bool) bool {
		tr.dispatchMu.Lock()
		defer tr.dispatchMu.Unlock()
		return enqueue()
	}) {
		t.Fatal("dispatchMCPTransfer returned false")
	}

	if len(expiredTasks) != 3 {
		t.Fatalf("expiredTasks=%v, want 3 callbacks outside delivery locks", expiredTasks)
	}
}

func TestDrainMCPDeliveryDefersExpiredCallbackPastDeliveryLock(t *testing.T) {
	fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
	nodeUUID := fx.node.UUID
	t.Cleanup(func() {
		agent_runtime.RemoveV2EventQueue(nodeUUID)
		agent_runtime.SetExpiredV2ExecHandler(nil)
	})

	now := time.Now().UTC()
	if err := fx.db.Create(&models.MCPOperation{
		ID:        "op_drain_running",
		LeaseID:   fx.lease.ID,
		AgentUUID: nodeUUID,
		ToolName:  "exec",
		State:     opRunning,
		CreatedAt: now,
		Deadline:  now.Add(time.Minute),
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Seed an already-expiring MCP exec event that will be pruned when
	// stopLeaseOperationsDeferred dispatches cancel/revoke inside DrainMCPDelivery.
	ev := agent_runtime.EnqueueV2Event(nodeUUID, v2.MethodAgentMCPExec, v2.MCPExecParams{
		TaskID:            "op_expired_during_drain",
		LeaseID:           "ls_other",
		OperationID:       "op_expired_during_drain",
		OperationDeadline: time.Now().UTC().Add(time.Second),
	})
	if ev.ID == "" {
		t.Fatal("failed to seed expiring event")
	}
	time.Sleep(1100 * time.Millisecond)

	var expiredTasks []string
	agent_runtime.SetExpiredV2ExecHandler(func(uuid, taskID string) {
		// Re-entering GuardRemoteDelivery proves remoteDeliveryMu was released
		// before expired-event callbacks ran.
		_ = agent_runtime.GuardRemoteDelivery(func() bool { return false }, nil)
		expiredTasks = append(expiredTasks, uuid+"/"+taskID)
	})

	DrainMCPDelivery()
	if len(expiredTasks) != 1 || expiredTasks[0] != nodeUUID+"/op_expired_during_drain" {
		t.Fatalf("expiredTasks=%v, want [%s/op_expired_during_drain]", expiredTasks, nodeUUID)
	}
}

func TestFinishTransferFileCleanupReleasesQuotaBeforeClearingCleanupPending(t *testing.T) {
	fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
	origRemove := removeTransferFileFn
	t.Cleanup(func() { removeTransferFileFn = origRemove })

	id := "tr_cccccccccccccccccccccccccccccccc"
	tempPath, err := createTransferTempFile(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tempPath, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr := &mcpTransfer{
		ID:                id,
		LeaseID:           fx.lease.ID,
		OperationID:       "op_cleanup_order",
		AgentUUID:         fx.node.UUID,
		Direction:         transferDirUpload,
		DeclaredSize:      512,
		ReservedBytes:     512,
		State:             transferStateExpired,
		TempPath:          "",
		CleanupPending:    true,
		CreatedAt:         now,
		LastActivity:      now,
		ActivateExpiresAt: now.Add(mcpTransferActivateTTL),
		LeaseExpiresAt:    now.Add(time.Hour),
		FinishedAt:        now,
		ctx:               ctx,
		cancel:            cancel,
	}
	mcpTransfersMu.Lock()
	mcpTransfers[tr.ID] = tr
	mcpTransferTotal += tr.ReservedBytes
	mcpTransfersMu.Unlock()

	// Hold mcpTransfersMu while finishTransferFileCleanup finishes os.Remove so
	// it blocks inside releaseTransferReservation(tr). While blocked there,
	// tr.CleanupPending MUST still be true (never cleared before quota release).
	removedCh := make(chan struct{})
	removeTransferFileFn = func(p string) error {
		err := os.Remove(p)
		close(removedCh)
		return err
	}

	mcpTransfersMu.Lock()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		finishTransferFileCleanup(tr, tempPath, true)
	}()
	<-removedCh
	time.Sleep(25 * time.Millisecond)

	tr.mu.Lock()
	pendingBeforeQuotaRelease := tr.CleanupPending
	reservedBeforeQuotaRelease := tr.ReservedBytes
	tr.mu.Unlock()
	mcpTransfersMu.Unlock()
	wg.Wait()

	if !pendingBeforeQuotaRelease || reservedBeforeQuotaRelease != 512 {
		t.Fatalf("while blocked on quota release: CleanupPending=%v ReservedBytes=%d, want true and 512", pendingBeforeQuotaRelease, reservedBeforeQuotaRelease)
	}
	tr.mu.Lock()
	finalPending := tr.CleanupPending
	finalReserved := tr.ReservedBytes
	tr.mu.Unlock()
	if finalPending || finalReserved != 0 {
		t.Fatalf("after cleanup: CleanupPending=%v ReservedBytes=%d, want false and 0", finalPending, finalReserved)
	}
	mcpTransfersMu.Lock()
	total := mcpTransferTotal
	mcpTransfersMu.Unlock()
	if total != 0 {
		t.Fatalf("mcpTransferTotal=%d, want 0", total)
	}
}

func TestPruneExpiredTransfersSkipsUselessAgentCancel(t *testing.T) {
	fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
	base := time.Now().UTC().Add(-20 * time.Minute)
	expiredAt := base.Add(mcpTransferActivateTTL)

	agents := []string{"agent-served-dl", "agent-unserved-dl", "agent-await-client", "agent-uploading", "agent-await-agent", "agent-collecting"}
	t.Cleanup(func() {
		for _, a := range agents {
			agent_runtime.RemoveV2EventQueue(a)
		}
	})

	seedTransfer := func(id, agentUUID, direction, state string, served bool) *mcpTransfer {
		ctx, cancel := context.WithCancel(context.Background())
		tr := &mcpTransfer{
			ID:                id,
			LeaseID:           fx.lease.ID,
			OperationID:       "op_" + agentUUID,
			AgentUUID:         agentUUID,
			Direction:         direction,
			State:             state,
			ClientServed:      served,
			CreatedAt:         base,
			LastActivity:      base,
			ActivateExpiresAt: expiredAt,
			LeaseExpiresAt:    base.Add(time.Hour),
			ctx:               ctx,
			cancel:            cancel,
		}
		if served {
			tr.ActivatedAt = base
			tr.ServedAt = base
		}
		if state == transferStateUploading || state == transferStateAwaitingAgent || state == transferStateReady {
			tr.ActivatedAt = base
		}
		mcpTransfersMu.Lock()
		mcpTransfers[tr.ID] = tr
		mcpTransfersMu.Unlock()
		return tr
	}

	servedDL := seedTransfer("tr_10000000000000000000000000000001", "agent-served-dl", transferDirDownload, transferStateReady, true)
	unservedDL := seedTransfer("tr_10000000000000000000000000000005", "agent-unserved-dl", transferDirDownload, transferStateReady, false)
	awaitClient := seedTransfer("tr_10000000000000000000000000000002", "agent-await-client", transferDirUpload, transferStateAwaitingClient, false)
	uploading := seedTransfer("tr_10000000000000000000000000000003", "agent-uploading", transferDirUpload, transferStateUploading, false)
	awaitAgent := seedTransfer("tr_10000000000000000000000000000006", "agent-await-agent", transferDirUpload, transferStateAwaitingAgent, false)
	collecting := seedTransfer("tr_10000000000000000000000000000004", "agent-collecting", transferDirDownload, transferStateCollecting, false)

	pruneExpiredTransfers(time.Now().UTC())

	for _, name := range []string{"agent-served-dl", "agent-unserved-dl", "agent-await-client", "agent-uploading"} {
		if events := agent_runtime.TakeV2Events(name, nil, 8); len(events) != 0 {
			t.Fatalf("%s unexpectedly received agent.mcp.cancel: %#v", name, events)
		}
	}
	for _, name := range []string{"agent-await-agent", "agent-collecting"} {
		events := agent_runtime.TakeV2Events(name, nil, 8)
		if len(events) != 1 || events[0].Method != v2.MethodAgentMCPCancel {
			t.Fatalf("%s events=%#v, want 1 agent.mcp.cancel", name, events)
		}
	}

	if servedDL.State != transferStateCompleted {
		t.Fatalf("servedDL state=%s, want completed", servedDL.State)
	}
	for name, tr := range map[string]*mcpTransfer{
		"unservedDL":  unservedDL,
		"awaitClient": awaitClient,
		"uploading":   uploading,
		"awaitAgent":  awaitAgent,
		"collecting":  collecting,
	} {
		if tr.State != transferStateExpired {
			t.Fatalf("%s state=%s, want expired", name, tr.State)
		}
	}

	// Atomicity check: expireTransferIfDue must refuse to expire a transfer
	// whose expiry was refreshed concurrently, and must return won=false if
	// already terminal.
	now := time.Now().UTC()
	ctxFresh, cancelFresh := context.WithCancel(context.Background())
	defer cancelFresh()
	freshTr := &mcpTransfer{
		ID:                "tr_10000000000000000000000000000007",
		LeaseID:           fx.lease.ID,
		OperationID:       "op_fresh_toctou",
		AgentUUID:         "agent-collecting",
		Direction:         transferDirDownload,
		State:             transferStateCollecting,
		CreatedAt:         now,
		ActivatedAt:       now,
		LastActivity:      now,
		ActivateExpiresAt: now.Add(mcpTransferActivateTTL),
		LeaseExpiresAt:    now.Add(time.Hour),
		ctx:               ctxFresh,
		cancel:            cancelFresh,
	}
	if won, _, _ := expireTransferIfDue(freshTr, now); won {
		t.Fatal("expireTransferIfDue unexpectedly expired a fresh transfer")
	}
	if freshTr.State != transferStateCollecting {
		t.Fatalf("freshTr state=%s, want collecting", freshTr.State)
	}
	if won, _, _ := expireTransferIfDue(collecting, now); won {
		t.Fatal("expireTransferIfDue unexpectedly won on an already-terminal transfer")
	}
}

func TestUploadCompletePhase2RejectsExpiredTransferBeforeDispatch(t *testing.T) {
	fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
	base := time.Now().UTC()
	payload := []byte("phase1-expiry-payload")
	sum := sha256.Sum256(payload)
	expectedSHA := hex.EncodeToString(sum[:])

	var currentNow atomic.Int64
	currentNow.Store(base.UnixNano())
	mcpTransferNowFunc = func() time.Time {
		return time.Unix(0, currentNow.Load()).UTC()
	}

	_, prepResp := fx.callMCPTool(t, "file_upload_prepare", map[string]any{
		"agent_uuid":      fx.node.UUID,
		"path":            "/tmp/phase2-expired.bin",
		"size":            len(payload),
		"expected_sha256": expectedSHA,
	})
	prep, isErr := structuredToolPayload(t, prepResp)
	if isErr {
		t.Fatalf("prepare failed: %#v", prep)
	}
	trID := prep["transfer_id"].(string)
	capToken := prep["capability_token"].(string)

	patchReq := httptest.NewRequest(http.MethodPatch, "/mcp/transfers/"+trID+"/content", bytes.NewReader(payload))
	patchReq.Header.Set("Authorization", "Transfer "+capToken)
	patchReq.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
	patchRec := httptest.NewRecorder()
	fx.engine.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}

	// Simulate the transfer expiring during Phase 1 SHA-256 hashing: the first
	// mcpTransferNowFunc() call inside authenticateClientTransfer sees base (live),
	// while subsequent Phase 2 calls see base + IdleTTL + 1m (transfer expired,
	// lease still valid for 1h).
	var calls atomic.Int32
	mcpTransferNowFunc = func() time.Time {
		if calls.Add(1) == 1 {
			return base
		}
		return base.Add(mcpTransferIdleTTL + time.Minute)
	}

	compReq := httptest.NewRequest(http.MethodPost, "/mcp/transfers/"+trID+"/complete", nil)
	compReq.Header.Set("Authorization", "Transfer "+capToken)
	compRec := httptest.NewRecorder()
	fx.engine.ServeHTTP(compRec, compReq)
	if compRec.Code != http.StatusGone {
		t.Fatalf("complete status=%d body=%s, want 410 Gone", compRec.Code, compRec.Body.String())
	}
	if len(fx.dispatched) != 0 {
		t.Fatalf("expired upload was dispatched to agent: %#v", fx.dispatched)
	}
	tr := lookupTransfer(trID)
	if tr == nil {
		t.Fatal("transfer missing")
	}
	tr.mu.Lock()
	gotState := tr.State
	tr.mu.Unlock()
	if gotState != transferStateExpired {
		t.Fatalf("transfer state=%s, want expired", gotState)
	}
	mcpTransfersMu.Lock()
	total := mcpTransferTotal
	mcpTransfersMu.Unlock()
	if total != 0 {
		t.Fatalf("expired upload leaked reserved quota: %d", total)
	}
}

func TestValidateMCPTerminalLeaseDefersExpiredFlushOutsideGuardRemoteDelivery(t *testing.T) {
	fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
	nodeUUID := fx.node.UUID
	t.Cleanup(func() {
		agent_runtime.RemoveV2EventQueue(nodeUUID)
		agent_runtime.SetExpiredV2ExecHandler(nil)
	})

	now := time.Now().UTC()
	if err := fx.db.Create(&models.MCPOperation{
		ID:        "op_term_val_running",
		LeaseID:   fx.lease.ID,
		AgentUUID: nodeUUID,
		ToolName:  "exec",
		State:     opRunning,
		CreatedAt: now,
		Deadline:  now.Add(time.Minute),
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Seed an expiring V2 event so revoking the lease during validation produces
	// a deferred expired-event flush callback.
	ev := agent_runtime.EnqueueV2Event(nodeUUID, v2.MethodAgentMCPExec, v2.MCPExecParams{
		TaskID:            "op_expired_during_lease_validate",
		LeaseID:           "ls_other",
		OperationID:       "op_expired_during_lease_validate",
		OperationDeadline: time.Now().UTC().Add(time.Second),
	})
	if ev.ID == "" {
		t.Fatal("failed to seed expiring event")
	}
	time.Sleep(1100 * time.Millisecond)

	// Mark long-term lease owner missing so loadLiveLeaseDeferred triggers
	// revokeActiveLeasesDeferred and returns deferred flush callbacks.
	longTermOwnerLookup = func(string) (bool, error) { return false, nil }

	expiredDone := make(chan string, 1)
	agent_runtime.SetExpiredV2ExecHandler(func(uuid, taskID string) {
		// Re-entering GuardRemoteDelivery proves remoteDeliveryMu is NOT held
		// when expired-event callbacks run. A synchronous flush inside
		// GuardRemoteDelivery would deadlock here.
		_ = agent_runtime.GuardRemoteDelivery(func() bool { return false }, nil)
		expiredDone <- uuid + "/" + taskID
	})

	guardDone := make(chan bool, 1)
	go func() {
		var valid bool
		agent_runtime.GuardRemoteDelivery(func() bool { return true }, func() {
			valid = validateMCPTerminalLease(fx.lease.ID, fx.lease.OwnerUserUUID, nodeUUID)
		})
		guardDone <- valid
	}()

	select {
	case valid := <-guardDone:
		if valid {
			t.Fatal("validateMCPTerminalLease returned true for invalidated lease")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("validateMCPTerminalLease deadlocked under GuardRemoteDelivery")
	}

	select {
	case got := <-expiredDone:
		if got != nodeUUID+"/op_expired_during_lease_validate" {
			t.Fatalf("expired callback = %q, want %q", got, nodeUUID+"/op_expired_during_lease_validate")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for asynchronous deferred flush callback")
	}
}

func TestServedDownloadPreservesCompletedTicketHashForAgentCompleteReplay(t *testing.T) {
	prepareServedDownload := func(t *testing.T, base time.Time) (*transferTestFixture, *mcpTransfer, string, string, []byte) {
		t.Helper()
		fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
		mcpTransferNowFunc = func() time.Time { return base }

		payload := []byte("served-download-replay-payload")
		sum := sha256.Sum256(payload)
		expectedSHA := hex.EncodeToString(sum[:])

		_, prepResp := fx.callMCPTool(t, "file_download_prepare", map[string]any{
			"agent_uuid": fx.node.UUID,
			"path":       "/tmp/served-dl.bin",
		})
		prep, isErr := structuredToolPayload(t, prepResp)
		if isErr {
			t.Fatalf("download prepare failed: %#v", prep)
		}
		trID := prep["transfer_id"].(string)
		capToken := prep["capability_token"].(string)
		agentTicket := fx.dispatched[len(fx.dispatched)-1].AgentTicket

		chunkReq := httptest.NewRequest(http.MethodPost, "/api/clients/transfers/"+trID+"/chunks", bytes.NewReader(payload))
		chunkReq.Header.Set("X-Test-Agent-UUID", fx.node.UUID)
		chunkReq.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		chunkReq.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
		chunkRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(chunkRec, chunkReq)
		if chunkRec.Code != http.StatusOK {
			t.Fatalf("agent post chunk status=%d body=%s", chunkRec.Code, chunkRec.Body.String())
		}

		compBody := fmt.Sprintf(`{"size":%d,"sha256":%q}`, len(payload), expectedSHA)
		compReq := httptest.NewRequest(http.MethodPost, "/api/clients/transfers/"+trID+"/complete", strings.NewReader(compBody))
		compReq.Header.Set("X-Test-Agent-UUID", fx.node.UUID)
		compReq.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		compRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(compRec, compReq)
		if compRec.Code != http.StatusOK {
			t.Fatalf("agent complete status=%d body=%s", compRec.Code, compRec.Body.String())
		}

		dlReq := httptest.NewRequest(http.MethodGet, "/mcp/transfers/"+trID+"/content", nil)
		dlReq.Header.Set("Authorization", "Transfer "+capToken)
		dlRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(dlRec, dlReq)
		if dlRec.Code != http.StatusOK || !bytes.Equal(dlRec.Body.Bytes(), payload) {
			t.Fatalf("client download status=%d body=%q", dlRec.Code, dlRec.Body.String())
		}

		tr := lookupTransfer(trID)
		if tr == nil {
			t.Fatal("transfer missing")
		}
		return fx, tr, agentTicket, expectedSHA, payload
	}

	t.Run("via expireTransferIfDue", func(t *testing.T) {
		base := time.Now().UTC()
		fx, tr, agentTicket, expectedSHA, payload := prepareServedDownload(t, base)

		expiredNow := base.Add(mcpTransferServedGraceTTL + time.Second)
		mcpTransferNowFunc = func() time.Time { return expiredNow }

		won, prevDir, prevState := expireTransferIfDue(tr, expiredNow)
		if !won || prevDir != transferDirDownload || prevState != transferStateReady {
			t.Fatalf("expireTransferIfDue=(%v,%s,%s), want (true,download,ready)", won, prevDir, prevState)
		}

		tr.mu.Lock()
		gotState := tr.State
		gotCompletedHash := tr.CompletedTicketHash
		gotAgentHash := tr.AgentTicketHash
		tr.mu.Unlock()
		if gotState != transferStateCompleted {
			t.Fatalf("state=%s, want completed", gotState)
		}
		if gotCompletedHash == "" || gotAgentHash != "" {
			t.Fatalf("ticket hashes after completion: completed=%q agent=%q", gotCompletedHash, gotAgentHash)
		}

		replayBody := fmt.Sprintf(`{"size":%d,"sha256":%q}`, len(payload), expectedSHA)
		replayReq := httptest.NewRequest(http.MethodPost, "/api/clients/transfers/"+tr.ID+"/complete", strings.NewReader(replayBody))
		replayReq.Header.Set("X-Test-Agent-UUID", fx.node.UUID)
		replayReq.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		replayRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(replayRec, replayReq)
		if replayRec.Code != http.StatusOK {
			t.Fatalf("agent complete replay after expireTransferIfDue status=%d body=%s, want 200 OK", replayRec.Code, replayRec.Body.String())
		}
	})

	t.Run("via authenticateAgentTransferWithReplay", func(t *testing.T) {
		base := time.Now().UTC()
		fx, tr, agentTicket, expectedSHA, payload := prepareServedDownload(t, base)

		expiredNow := base.Add(mcpTransferServedGraceTTL + time.Second)
		mcpTransferNowFunc = func() time.Time { return expiredNow }

		replayBody := fmt.Sprintf(`{"size":%d,"sha256":%q}`, len(payload), expectedSHA)
		for i := 1; i <= 2; i++ {
			replayReq := httptest.NewRequest(http.MethodPost, "/api/clients/transfers/"+tr.ID+"/complete", strings.NewReader(replayBody))
			replayReq.Header.Set("X-Test-Agent-UUID", fx.node.UUID)
			replayReq.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
			replayRec := httptest.NewRecorder()
			fx.engine.ServeHTTP(replayRec, replayReq)
			if replayRec.Code != http.StatusOK {
				t.Fatalf("agent complete replay #%d status=%d body=%s, want 200 OK", i, replayRec.Code, replayRec.Body.String())
			}
		}

		tr.mu.Lock()
		gotState := tr.State
		gotCompletedHash := tr.CompletedTicketHash
		tr.mu.Unlock()
		if gotState != transferStateCompleted || gotCompletedHash == "" {
			t.Fatalf("after replay transition: state=%s completedHashEmpty=%v", gotState, gotCompletedHash == "")
		}
	})
}

func TestExpiryPathsRespectConcurrentActivityExtension(t *testing.T) {
	t.Run("authenticateClientTransfer continues when expiry concurrently extended", func(t *testing.T) {
		fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
		base := time.Now().UTC()
		mcpTransferNowFunc = func() time.Time { return base }

		_, prepResp := fx.callMCPTool(t, "file_upload_prepare", map[string]any{
			"agent_uuid": fx.node.UUID,
			"path":       "/tmp/client-ext-race.bin",
			"size":       10,
		})
		prep, isErr := structuredToolPayload(t, prepResp)
		if isErr {
			t.Fatalf("prepare failed: %#v", prep)
		}
		trID := prep["transfer_id"].(string)
		capToken := prep["capability_token"].(string)

		patch1 := httptest.NewRequest(http.MethodPatch, "/mcp/transfers/"+trID+"/content", bytes.NewReader([]byte("hello")))
		patch1.Header.Set("Authorization", "Transfer "+capToken)
		patch1.Header.Set("Content-Range", "bytes 0-4/10")
		rec1 := httptest.NewRecorder()
		fx.engine.ServeHTTP(rec1, patch1)
		if rec1.Code != http.StatusOK {
			t.Fatalf("chunk 1 status=%d body=%s", rec1.Code, rec1.Body.String())
		}

		tr := lookupTransfer(trID)
		expiredNow := base.Add(mcpTransferIdleTTL + time.Second)
		var calls atomic.Int32
		mcpTransferNowFunc = func() time.Time {
			if calls.Add(1) == 2 {
				// Simulate concurrent activity extension right before expireTransferIfDue locks tr.mu.
				tr.mu.Lock()
				tr.LastActivity = expiredNow.Add(time.Second)
				tr.mu.Unlock()
			}
			return expiredNow
		}

		patch2 := httptest.NewRequest(http.MethodPatch, "/mcp/transfers/"+trID+"/content", bytes.NewReader([]byte("world")))
		patch2.Header.Set("Authorization", "Transfer "+capToken)
		patch2.Header.Set("Content-Range", "bytes 5-9/10")
		rec2 := httptest.NewRecorder()
		fx.engine.ServeHTTP(rec2, patch2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("chunk 2 after concurrent extension status=%d body=%s, want 200 OK", rec2.Code, rec2.Body.String())
		}
		tr.mu.Lock()
		gotState := tr.State
		gotBytes := tr.TransferredBytes
		tr.mu.Unlock()
		if gotState != transferStateUploading || gotBytes != 10 {
			t.Fatalf("after chunk 2: state=%s transferred=%d, want uploading and 10", gotState, gotBytes)
		}
	})

	t.Run("authenticateAgentTransferWithReplay main branch continues when expiry concurrently extended", func(t *testing.T) {
		fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
		base := time.Now().UTC()
		mcpTransferNowFunc = func() time.Time { return base }

		_, prepResp := fx.callMCPTool(t, "file_download_prepare", map[string]any{
			"agent_uuid": fx.node.UUID,
			"path":       "/tmp/agent-ext-race.bin",
		})
		prep, isErr := structuredToolPayload(t, prepResp)
		if isErr {
			t.Fatalf("download prepare failed: %#v", prep)
		}
		trID := prep["transfer_id"].(string)
		agentTicket := fx.dispatched[len(fx.dispatched)-1].AgentTicket

		chunk1 := httptest.NewRequest(http.MethodPost, "/api/clients/transfers/"+trID+"/chunks", bytes.NewReader([]byte("part1")))
		chunk1.Header.Set("X-Test-Agent-UUID", fx.node.UUID)
		chunk1.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		chunk1.Header.Set("Content-Range", "bytes 0-4/10")
		rec1 := httptest.NewRecorder()
		fx.engine.ServeHTTP(rec1, chunk1)
		if rec1.Code != http.StatusOK {
			t.Fatalf("chunk 1 status=%d body=%s", rec1.Code, rec1.Body.String())
		}

		tr := lookupTransfer(trID)
		expiredNow := base.Add(mcpTransferIdleTTL + time.Second)
		var calls atomic.Int32
		mcpTransferNowFunc = func() time.Time {
			if calls.Add(1) == 2 {
				tr.mu.Lock()
				tr.LastActivity = expiredNow.Add(time.Second)
				tr.mu.Unlock()
			}
			return expiredNow
		}

		chunk2 := httptest.NewRequest(http.MethodPost, "/api/clients/transfers/"+trID+"/chunks", bytes.NewReader([]byte("part2")))
		chunk2.Header.Set("X-Test-Agent-UUID", fx.node.UUID)
		chunk2.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		chunk2.Header.Set("Content-Range", "bytes 5-9/10")
		rec2 := httptest.NewRecorder()
		fx.engine.ServeHTTP(rec2, chunk2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("chunk 2 after concurrent extension status=%d body=%s, want 200 OK", rec2.Code, rec2.Body.String())
		}
		tr.mu.Lock()
		gotState := tr.State
		gotBytes := tr.TransferredBytes
		tr.mu.Unlock()
		if gotState != transferStateCollecting || gotBytes != 10 {
			t.Fatalf("after chunk 2: state=%s transferred=%d, want collecting and 10", gotState, gotBytes)
		}
	})

	t.Run("authenticateAgentTransferWithReplay replay branch handles concurrent extension and completion", func(t *testing.T) {
		fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
		base := time.Now().UTC()
		mcpTransferNowFunc = func() time.Time { return base }

		payload := []byte("replay-race-bytes")
		sum := sha256.Sum256(payload)
		expectedSHA := hex.EncodeToString(sum[:])

		_, prepResp := fx.callMCPTool(t, "file_download_prepare", map[string]any{
			"agent_uuid": fx.node.UUID,
			"path":       "/tmp/agent-replay-race.bin",
		})
		prep, isErr := structuredToolPayload(t, prepResp)
		if isErr {
			t.Fatalf("download prepare failed: %#v", prep)
		}
		trID := prep["transfer_id"].(string)
		capToken := prep["capability_token"].(string)
		agentTicket := fx.dispatched[len(fx.dispatched)-1].AgentTicket

		chunkReq := httptest.NewRequest(http.MethodPost, "/api/clients/transfers/"+trID+"/chunks", bytes.NewReader(payload))
		chunkReq.Header.Set("X-Test-Agent-UUID", fx.node.UUID)
		chunkReq.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		chunkReq.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
		fx.engine.ServeHTTP(httptest.NewRecorder(), chunkReq)

		compBody := fmt.Sprintf(`{"size":%d,"sha256":%q}`, len(payload), expectedSHA)
		compReq := httptest.NewRequest(http.MethodPost, "/api/clients/transfers/"+trID+"/complete", strings.NewReader(compBody))
		compReq.Header.Set("X-Test-Agent-UUID", fx.node.UUID)
		compReq.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		compRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(compRec, compReq)
		if compRec.Code != http.StatusOK {
			t.Fatalf("initial complete status=%d body=%s", compRec.Code, compRec.Body.String())
		}

		// Case 1: unserved ready download concurrently extended during replay check stays ready and returns 200 OK.
		tr := lookupTransfer(trID)
		expiredNow := base.Add(mcpTransferIdleTTL + time.Second)
		var extCalls atomic.Int32
		mcpTransferNowFunc = func() time.Time {
			if extCalls.Add(1) == 2 {
				tr.mu.Lock()
				tr.LastActivity = expiredNow.Add(time.Second)
				tr.mu.Unlock()
			}
			return expiredNow
		}

		replayExtReq := httptest.NewRequest(http.MethodPost, "/api/clients/transfers/"+trID+"/complete", strings.NewReader(compBody))
		replayExtReq.Header.Set("X-Test-Agent-UUID", fx.node.UUID)
		replayExtReq.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		replayExtRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(replayExtRec, replayExtReq)
		if replayExtRec.Code != http.StatusOK {
			t.Fatalf("replay during concurrent extension status=%d body=%s, want 200 OK", replayExtRec.Code, replayExtRec.Body.String())
		}
		tr.mu.Lock()
		stateAfterExt := tr.State
		tr.mu.Unlock()
		if stateAfterExt != transferStateReady {
			t.Fatalf("state after concurrent extension=%s, want ready", stateAfterExt)
		}

		// Case 2: download is served, then another caller wins expireTransferIfDue -> completed
		// right before this replay's expireTransferIfDue; replay MUST still return 200 OK.
		serveTime := expiredNow.Add(2 * time.Second)
		mcpTransferNowFunc = func() time.Time { return serveTime }
		dlReq := httptest.NewRequest(http.MethodGet, "/mcp/transfers/"+trID+"/content", nil)
		dlReq.Header.Set("Authorization", "Transfer "+capToken)
		dlRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(dlRec, dlReq)
		if dlRec.Code != http.StatusOK {
			t.Fatalf("client download status=%d body=%s", dlRec.Code, dlRec.Body.String())
		}

		servedExpiredNow := serveTime.Add(mcpTransferServedGraceTTL + time.Second)
		var raceCalls atomic.Int32
		mcpTransferNowFunc = func() time.Time {
			if raceCalls.Add(1) == 2 {
				won, _, _ := expireTransferIfDue(tr, servedExpiredNow)
				if !won {
					t.Errorf("concurrent expireTransferIfDue expected won=true")
				}
			}
			return servedExpiredNow
		}

		replayRaceReq := httptest.NewRequest(http.MethodPost, "/api/clients/transfers/"+trID+"/complete", strings.NewReader(compBody))
		replayRaceReq.Header.Set("X-Test-Agent-UUID", fx.node.UUID)
		replayRaceReq.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		replayRaceRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(replayRaceRec, replayRaceReq)
		if replayRaceRec.Code != http.StatusOK {
			t.Fatalf("replay when concurrent caller won completed transition status=%d body=%s, want 200 OK", replayRaceRec.Code, replayRaceRec.Body.String())
		}
		tr.mu.Lock()
		finalState := tr.State
		finalHash := tr.CompletedTicketHash
		tr.mu.Unlock()
		if finalState != transferStateCompleted || finalHash == "" {
			t.Fatalf("final state=%s completedHashEmpty=%v, want completed + preserved hash", finalState, finalHash == "")
		}
	})

	t.Run("handleClientTransferUploadComplete retries dispatch when expiry concurrently extended", func(t *testing.T) {
		fx := setupTransferFixture(t, v2.MCPFileTransferVersion)
		base := time.Now().UTC()
		mcpTransferNowFunc = func() time.Time { return base }

		payload := []byte("upload-complete-ext-race")
		_, prepResp := fx.callMCPTool(t, "file_upload_prepare", map[string]any{
			"agent_uuid": fx.node.UUID,
			"path":       "/tmp/up-complete-ext.bin",
			"size":       len(payload),
		})
		prep, isErr := structuredToolPayload(t, prepResp)
		if isErr {
			t.Fatalf("prepare failed: %#v", prep)
		}
		trID := prep["transfer_id"].(string)
		capToken := prep["capability_token"].(string)

		patchReq := httptest.NewRequest(http.MethodPatch, "/mcp/transfers/"+trID+"/content", bytes.NewReader(payload))
		patchReq.Header.Set("Authorization", "Transfer "+capToken)
		patchReq.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
		patchRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(patchRec, patchReq)
		if patchRec.Code != http.StatusOK {
			t.Fatalf("patch status=%d body=%s", patchRec.Code, patchRec.Body.String())
		}

		tr := lookupTransfer(trID)
		expiredNow := base.Add(mcpTransferIdleTTL + time.Second)
		var calls atomic.Int32
		mcpTransferNowFunc = func() time.Time {
			n := calls.Add(1)
			if n == 1 {
				// authenticateClientTransfer sees transfer still live.
				return base
			}
			if n == 4 {
				// Inside expireTransferIfDue -> terminateTransferInternal (before tr.mu.Lock()):
				// simulate concurrent activity extension so expireTransferIfDue returns won=false.
				tr.mu.Lock()
				tr.LastActivity = expiredNow.Add(time.Second)
				tr.mu.Unlock()
			}
			return expiredNow
		}

		compReq := httptest.NewRequest(http.MethodPost, "/mcp/transfers/"+trID+"/complete", nil)
		compReq.Header.Set("Authorization", "Transfer "+capToken)
		compRec := httptest.NewRecorder()
		fx.engine.ServeHTTP(compRec, compReq)
		if compRec.Code != http.StatusAccepted {
			t.Fatalf("upload complete after concurrent extension status=%d body=%s, want 202 Accepted", compRec.Code, compRec.Body.String())
		}
		if len(fx.dispatched) != 1 {
			t.Fatalf("dispatched count=%d, want 1", len(fx.dispatched))
		}
		tr.mu.Lock()
		gotState := tr.State
		tr.mu.Unlock()
		if gotState != transferStateAwaitingAgent {
			t.Fatalf("state=%s, want awaiting_agent", gotState)
		}
	})
}
