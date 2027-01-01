package mcp

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/models"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
	"github.com/nuomiiiii/lite/web/remotectl"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type transferTestFixture struct {
	db         *gorm.DB
	engine     *gin.Engine
	lease      models.MCPLease
	access     string
	node       models.Client
	tempDir    string
	dispatched []v2.MCPTransferParams
}

func setupTransferFixture(t *testing.T, nodeVersion int) *transferTestFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open("file:mcp-transfer-"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if sqlDB, sqlErr := db.DB(); sqlErr == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	if err := db.AutoMigrate(&models.MCPLease{}, &models.MCPOperation{}, &models.MCPToken{}, &models.MCPClient{}, &models.MCPAuthorizationRequest{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := db.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS ux_mcp_operations_lease_idem
		ON mcp_operations(lease_id, idempotency_key)
		WHERE idempotency_key IS NOT NULL AND idempotency_key != ''
	`).Error; err != nil {
		t.Fatalf("unique index: %v", err)
	}

	tempDir := t.TempDir()
	now := time.Now().UTC()
	lease := models.MCPLease{
		ID:             "ls_tr_" + strconv.FormatInt(now.UnixNano(), 16),
		OwnerUserUUID:  "owner",
		OAuthClientID:  "cli_test",
		TokenFamilyID:  "fam_tr",
		TargetUUIDs:    `["node-1"]`,
		Mode:           modeFull,
		MaxConcurrency: 4,
		Status:         statusActive,
		LongTerm:       true,
		PolicyVersion:  PolicyVersion,
		CreatedAt:      now,
		ExpiresAt:      now.Add(time.Hour),
	}
	if err := db.Create(&lease).Error; err != nil {
		t.Fatalf("create lease: %v", err)
	}
	accessPlain, accessHash, err := newOpaqueToken(tokenPrefixAccess)
	if err != nil {
		t.Fatal(err)
	}
	tokenRow := models.MCPToken{
		Hash:      accessHash,
		Kind:      kindAccess,
		FamilyID:  lease.TokenFamilyID,
		LeaseID:   lease.ID,
		ClientID:  lease.OAuthClientID,
		ExpiresAt: now.Add(time.Hour),
		CreatedAt: now,
	}
	if err := db.Create(&tokenRow).Error; err != nil {
		t.Fatalf("create access token: %v", err)
	}

	node := models.Client{
		UUID:                 "node-1",
		Name:                 "test-node",
		RemoteControlEnabled: true,
		MCPFull:              true,
		MCPFullVersion:       nodeVersion,
	}

	f := &transferTestFixture{
		db:      db,
		lease:   lease,
		access:  accessPlain,
		node:    node,
		tempDir: tempDir,
	}

	oldDB := database
	oldEnabled := isMCPEnabled
	oldRemote := isRemoteMgmtEnabled
	oldOwner := longTermOwnerLookup
	oldLookup := lookupAuthorizedNode
	oldDispatchTransfer := dispatchMCPTransferFn
	oldDispatchFile := dispatchMCPFileFn
	oldRoot := mcpTransferRootFunc
	oldNow := mcpTransferNowFunc
	oldCap := mcpTransferMaxCap
	oldBeforeReg := beforeUploadTransferRegisterFn
	oldBeforeReusedWait := beforeReusedFileWaitFn

	database = func() *gorm.DB { return db }
	isMCPEnabled = func() bool { return true }
	isRemoteMgmtEnabled = func() bool { return true }
	longTermOwnerLookup = func(uuid string) (bool, error) { return uuid == "owner", nil }
	lookupAuthorizedNode = func(l models.MCPLease, uuid string) (models.Client, error) {
		if strings.TrimSpace(uuid) != f.node.UUID {
			return models.Client{}, ErrNodeNotInLease
		}
		if !leaseContainsNode(l, uuid) {
			return models.Client{}, ErrNodeNotInLease
		}
		return f.node, nil
	}
	dispatchMCPTransferFn = func(uuid string, params v2.MCPTransferParams, guardedCommit func(enqueue func() bool) bool) bool {
		enqueue := func() bool {
			f.dispatched = append(f.dispatched, params)
			return true
		}
		if guardedCommit != nil {
			return guardedCommit(enqueue)
		}
		return enqueue()
	}
	mcpTransferRootFunc = func() string { return tempDir }
	mcpTransferNowFunc = func() time.Time { return time.Now().UTC() }
	mcpTransferMaxCap = mcpTransferMaxReservedBytes
	beforeUploadTransferRegisterFn = nil
	beforeReusedFileWaitFn = nil

	t.Cleanup(func() {
		cancelAllTransfers(transferStateCancelled, "test cleanup")
		mcpTransfersMu.Lock()
		mcpTransfers = map[string]*mcpTransfer{}
		mcpTransferTotal = 0
		mcpTransfersMu.Unlock()
		opTransferPubMu.Lock()
		opTransferPubs = map[string]*transferPublication{}
		opTransferPubMu.Unlock()
		mcpDLMu.Lock()
		mcpDLs = map[string]mcpDownloadRef{}
		mcpDLMu.Unlock()
		opTransientMu.Lock()
		opTransientOutput = map[string]transientOperationOutput{}
		opTransientMu.Unlock()

		database = oldDB
		isMCPEnabled = oldEnabled
		isRemoteMgmtEnabled = oldRemote
		longTermOwnerLookup = oldOwner
		lookupAuthorizedNode = oldLookup
		dispatchMCPTransferFn = oldDispatchTransfer
		dispatchMCPFileFn = oldDispatchFile
		mcpTransferRootFunc = oldRoot
		mcpTransferNowFunc = oldNow
		mcpTransferMaxCap = oldCap
		beforeUploadTransferRegisterFn = oldBeforeReg
		beforeReusedFileWaitFn = oldBeforeReusedWait
	})

	engine := gin.New()
	registerPublicRoutes(engine)
	agentGroup := engine.Group("/api/clients", func(c *gin.Context) {
		if uuid := strings.TrimSpace(c.GetHeader("X-Test-Agent-UUID")); uuid != "" {
			c.Set("client_uuid", uuid)
		}
		c.Next()
	})
	RegisterAgent(agentGroup)
	f.engine = engine
	return f
}

func (f *transferTestFixture) callMCPTool(t *testing.T, name string, args map[string]any) (int, map[string]any) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/mcp", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+f.access)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.engine.ServeHTTP(rec, req)
	var parsed map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
	return rec.Code, parsed
}

func structuredToolPayload(t *testing.T, rpcResp map[string]any) (map[string]any, bool) {
	t.Helper()
	res, ok := rpcResp["result"].(map[string]any)
	if !ok {
		t.Fatalf("missing rpc result: %#v", rpcResp)
	}
	if isErr, _ := res["isError"].(bool); isErr {
		return res, true
	}
	sc, ok := res["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("missing structuredContent: %#v", res)
	}
	return sc, false
}

func TestMCPOriginValidationRejectsCrossOriginAndNull(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)

	for _, badOrigin := range []string{"https://evil.invalid", "null"} {
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodPost, "/mcp"},
			{http.MethodGet, "/mcp"},
			{http.MethodOptions, "/mcp"},
			{http.MethodOptions, "/mcp/transfers/tr_0123456789abcdef/content"},
		} {
			req := httptest.NewRequest(tc.method, "http://127.0.0.1:27777"+tc.path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
			req.RemoteAddr = "198.51.100.10:12345"
			req.Header.Set("Origin", badOrigin)
			req.Header.Set("Authorization", "Bearer "+f.access)
			rec := httptest.NewRecorder()
			f.engine.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s %s origin=%q status=%d want 403 body=%s", tc.method, tc.path, badOrigin, rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Fatalf("%s %s origin=%q must not reflect ACAO, got %q", tc.method, tc.path, badOrigin, got)
			}
		}
	}

	// Same-origin preflight is allowed.
	req := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:27777/mcp", nil)
	req.RemoteAddr = "198.51.100.10:12345"
	req.Header.Set("Origin", "http://127.0.0.1:27777")
	rec := httptest.NewRecorder()
	f.engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "http://127.0.0.1:27777" {
		t.Fatalf("same-origin preflight: status=%d acao=%q", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	}
}

func TestMCPRequestBodyOver2MiBReturns413(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	oversized := bytes.Repeat([]byte("a"), (2<<20)+16)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/mcp", bytes.NewReader(oversized))
	req.Header.Set("Authorization", "Bearer "+f.access)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d want 413 body=%s", rec.Code, rec.Body.String())
	}
}

func TestDownloadReadTransientOutputAnd512KiBClamp(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFullVersion)

	var seenMaxBytes int64
	rawChunk := bytes.Repeat([]byte{0x5a}, 512<<10)
	b64Chunk := base64.StdEncoding.EncodeToString(rawChunk)

	dispatchMCPFileFn = func(uuid string, params v2.MCPFileParams) bool {
		var req map[string]any
		_ = json.Unmarshal(params.Request, &req)
		if mb, ok := req["max_bytes"].(float64); ok {
			seenMaxBytes = int64(mb)
		}
		respJSON, _ := json.Marshal(map[string]any{
			"type": "file.response",
			"ok":   true,
			"data": map[string]any{
				"download_id": req["download_id"],
				"path":        "/tmp/big.bin",
				"offset":      0,
				"bytes":       len(rawChunk),
				"size":        len(rawChunk),
				"next":        len(rawChunk),
				"eof":         true,
				"encoding":    "base64",
				"content":     b64Chunk,
			},
		})
		go CompleteOperation(params.TaskID, uuid, v2.TaskResultParams{
			TaskID:     params.TaskID,
			Result:     string(respJSON),
			ExitCode:   0,
			FinishedAt: time.Now().UTC(),
			Status:     v2.TaskResultStatusFinished,
		})
		return true
	}

	rememberDownload(f.lease.ID, f.node.UUID, "dl_test1", f.lease.ExpiresAt)
	status, resp := f.callMCPTool(t, "file_download_read", map[string]any{
		"download_id": "dl_test1",
		"max_bytes":   1 << 20, // should clamp to 512 KiB
	})
	if status != http.StatusOK {
		t.Fatalf("status=%d resp=%#v", status, resp)
	}
	if seenMaxBytes != 512<<10 {
		t.Fatalf("seenMaxBytes=%d want %d", seenMaxBytes, 512<<10)
	}
	payload, isErr := structuredToolPayload(t, resp)
	if isErr {
		t.Fatalf("unexpected tool error: %#v", payload)
	}
	inner, ok := payload["result"].(map[string]any)
	if !ok {
		t.Fatalf("expected parsed JSON result, got %T", payload["result"])
	}
	dataObj, _ := inner["data"].(map[string]any)
	if dataObj["content"] != b64Chunk {
		t.Fatalf("content mismatch: got len=%d want len=%d", len(fmt.Sprint(dataObj["content"])), len(b64Chunk))
	}

	// Verify DB did NOT persist base64 payload.
	opID, _ := payload["operation_id"].(string)
	var stored models.MCPOperation
	if err := f.db.Where("id = ?", opID).First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored.Output, b64Chunk[:32]) || len(stored.Output) > AdminOutputPreviewMax {
		t.Fatalf("DB output must omit base64 content, got len=%d output=%q", len(stored.Output), stored.Output)
	}
}

func TestDownloadReadTruncatedReturnsError(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFullVersion)

	oversized := strings.Repeat("A", maxTransientOutputBytes+128)
	dispatchMCPFileFn = func(uuid string, params v2.MCPFileParams) bool {
		go CompleteOperation(params.TaskID, uuid, v2.TaskResultParams{
			TaskID:     params.TaskID,
			Result:     oversized,
			ExitCode:   0,
			FinishedAt: time.Now().UTC(),
			Status:     v2.TaskResultStatusFinished,
		})
		return true
	}

	rememberDownload(f.lease.ID, f.node.UUID, "dl_trunc", f.lease.ExpiresAt)
	_, resp := f.callMCPTool(t, "file_download_read", map[string]any{
		"download_id": "dl_trunc",
	})
	errObj, isErr := structuredToolPayload(t, resp)
	if !isErr {
		t.Fatalf("expected truncation error, got %#v", errObj)
	}
}

func TestStrictInt64ArgValidationAndDownloadsCleanup(t *testing.T) {
	twoGiB := float64(int64(2) << 30)
	v, err := optionalInt64Arg(map[string]any{"size": twoGiB}, "size")
	if err != nil || v != int64(2)<<30 {
		t.Fatalf("twoGiB parse: v=%d err=%v", v, err)
	}
	for _, bad := range []any{-1, -1.0, 1.5, "123", true} {
		if _, err := optionalInt64Arg(map[string]any{"offset": bad}, "offset"); err == nil {
			t.Fatalf("expected error for invalid offset %#v", bad)
		}
	}

	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	rememberDownload(f.lease.ID, f.node.UUID, "dl_expired", time.Now().UTC().Add(-time.Minute))
	rememberDownload(f.lease.ID, f.node.UUID, "dl_live", time.Now().UTC().Add(time.Hour))
	if _, err := lookupDownload(f.lease.ID, "dl_expired"); err == nil {
		t.Fatal("expired download should fail lookup")
	}
	mcpDLMu.Lock()
	_, expiredStillPresent := mcpDLs[downloadKey(f.lease.ID, "dl_expired")]
	mcpDLMu.Unlock()
	if expiredStillPresent {
		t.Fatal("expired download should be deleted on lookup")
	}
	stopLeaseOperations(f.lease.ID, true)
	if _, err := lookupDownload(f.lease.ID, "dl_live"); err == nil {
		t.Fatal("live download must be removed on lease revoke")
	}
}

func TestLegacyInlineLimitAndAgentVersionGate(t *testing.T) {
	// v2 agent enforces 8 MiB limit on legacy file_upload_begin.
	f2 := setupTransferFixture(t, v2.MCPFileTransferVersion)
	_, resp := f2.callMCPTool(t, "file_upload_begin", map[string]any{
		"agent_uuid":      f2.node.UUID,
		"path":            "/tmp/big.bin",
		"size":            (8 << 20) + 1,
		"idempotency_key": "legacy-v2-big",
	})
	errObj, isErr := structuredToolPayload(t, resp)
	if !isErr || !strings.Contains(fmt.Sprint(errObj), "file_upload_prepare") {
		t.Fatalf("expected 8 MiB legacy limit pointing to file_upload_prepare, got %#v", errObj)
	}

	// v1 agent rejects file_upload_prepare cleanly without dispatching unknown event.
	f1 := setupTransferFixture(t, v2.MCPFullVersion)
	_, resp1 := f1.callMCPTool(t, "file_upload_prepare", map[string]any{
		"agent_uuid": f1.node.UUID,
		"path":       "/tmp/big.bin",
		"size":       1024,
	})
	errObj1, isErr1 := structuredToolPayload(t, resp1)
	if !isErr1 || !strings.Contains(fmt.Sprint(errObj1), "protocol version 2") {
		t.Fatalf("expected version 2 upgrade message for v1 agent, got %#v", errObj1)
	}
	if len(f1.dispatched) != 0 {
		t.Fatalf("v1 agent must not receive agent.mcp.transfer events")
	}
}

func TestHTTPFileTransferUploadEndToEnd(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)

	part1 := []byte("hello-world-chunk-one-")
	part2 := []byte("chunk-two-final-bytes!")
	full := append(append([]byte(nil), part1...), part2...)
	sum := sha256.Sum256(full)
	wantSHA := hex.EncodeToString(sum[:])

	_, prepResp := f.callMCPTool(t, "file_upload_prepare", map[string]any{
		"agent_uuid":      f.node.UUID,
		"path":            "/opt/app.bin",
		"size":            len(full),
		"overwrite":       true,
		"expected_sha256": wantSHA,
	})
	prep, isErr := structuredToolPayload(t, prepResp)
	if isErr {
		t.Fatalf("prepare failed: %#v", prep)
	}
	trID := prep["transfer_id"].(string)
	capToken := prep["capability_token"].(string)

	// Out-of-order chunk rejected with 409.
	reqBadOrder := httptest.NewRequest(http.MethodPatch, "http://127.0.0.1:27777/mcp/transfers/"+trID+"/content", bytes.NewReader(part2))
	reqBadOrder.Header.Set("Authorization", "Transfer "+capToken)
	reqBadOrder.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", len(part1), len(full)-1, len(full)))
	recBadOrder := httptest.NewRecorder()
	f.engine.ServeHTTP(recBadOrder, reqBadOrder)
	if recBadOrder.Code != http.StatusConflict {
		t.Fatalf("out-of-order status=%d want 409", recBadOrder.Code)
	}

	// Upload chunk 1.
	sendChunk := func(data []byte, start int) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPatch, "http://127.0.0.1:27777/mcp/transfers/"+trID+"/content", bytes.NewReader(data))
		req.Header.Set("Authorization", "Transfer "+capToken)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+len(data)-1, len(full)))
		rec := httptest.NewRecorder()
		f.engine.ServeHTTP(rec, req)
		return rec
	}

	rec1 := sendChunk(part1, 0)
	if rec1.Code != http.StatusOK || rec1.Header().Get("Upload-Offset") != strconv.Itoa(len(part1)) {
		t.Fatalf("chunk1: status=%d offset=%q body=%s", rec1.Code, rec1.Header().Get("Upload-Offset"), rec1.Body.String())
	}
	if rec1.Header().Get("Cache-Control") != "private, no-store" || rec1.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("missing security headers: %#v", rec1.Header())
	}

	// Idempotent retry of chunk 1 succeeds with identical bytes.
	rec1Retry := sendChunk(part1, 0)
	if rec1Retry.Code != http.StatusOK {
		t.Fatalf("chunk1 retry status=%d body=%s", rec1Retry.Code, rec1Retry.Body.String())
	}
	// Retry of chunk 1 with altered bytes is rejected.
	altered := append([]byte(nil), part1...)
	altered[0] ^= 0xff
	rec1Conflict := sendChunk(altered, 0)
	if rec1Conflict.Code != http.StatusConflict {
		t.Fatalf("chunk1 mismatch retry status=%d want 409", rec1Conflict.Code)
	}

	// Upload chunk 2.
	rec2 := sendChunk(part2, len(part1))
	if rec2.Code != http.StatusOK || rec2.Header().Get("Upload-Offset") != strconv.Itoa(len(full)) {
		t.Fatalf("chunk2: status=%d offset=%q body=%s", rec2.Code, rec2.Header().Get("Upload-Offset"), rec2.Body.String())
	}

	// Complete client upload -> dispatches agent.mcp.transfer.
	reqDone := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/mcp/transfers/"+trID+"/complete", nil)
	reqDone.Header.Set("Authorization", "Transfer "+capToken)
	recDone := httptest.NewRecorder()
	f.engine.ServeHTTP(recDone, reqDone)
	if recDone.Code != http.StatusAccepted {
		t.Fatalf("complete status=%d body=%s", recDone.Code, recDone.Body.String())
	}
	if len(f.dispatched) != 1 || f.dispatched[0].TransferID != trID || f.dispatched[0].AgentTicket == "" {
		t.Fatalf("dispatched=%#v", f.dispatched)
	}
	agentTicket := f.dispatched[0].AgentTicket

	// Wrong agent UUID rejected.
	reqWrongAgent := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:27777/api/clients/transfers/"+trID+"/chunks?offset=0&length=100", nil)
	reqWrongAgent.Header.Set("X-Test-Agent-UUID", "node-other")
	reqWrongAgent.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
	recWrongAgent := httptest.NewRecorder()
	f.engine.ServeHTTP(recWrongAgent, reqWrongAgent)
	if recWrongAgent.Code != http.StatusForbidden {
		t.Fatalf("wrong agent status=%d want 403", recWrongAgent.Code)
	}

	// Agent fetches in two chunks.
	var fetched []byte
	for offset := 0; offset < len(full); offset += 16 {
		reqGet := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:27777/api/clients/transfers/%s/chunks?offset=%d&length=16", trID, offset), nil)
		reqGet.Header.Set("X-Test-Agent-UUID", f.node.UUID)
		reqGet.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		recGet := httptest.NewRecorder()
		f.engine.ServeHTTP(recGet, reqGet)
		if recGet.Code != http.StatusOK {
			t.Fatalf("agent get offset=%d status=%d body=%s", offset, recGet.Code, recGet.Body.String())
		}
		fetched = append(fetched, recGet.Body.Bytes()...)
	}
	if !bytes.Equal(fetched, full) {
		t.Fatalf("agent fetched %q want %q", fetched, full)
	}

	// Agent marks upload complete.
	agentCompBody, _ := json.Marshal(map[string]any{"size": len(full), "sha256": wantSHA})
	reqAgentComp := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/api/clients/transfers/"+trID+"/complete", bytes.NewReader(agentCompBody))
	reqAgentComp.Header.Set("X-Test-Agent-UUID", f.node.UUID)
	reqAgentComp.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
	recAgentComp := httptest.NewRecorder()
	f.engine.ServeHTTP(recAgentComp, reqAgentComp)
	if recAgentComp.Code != http.StatusOK {
		t.Fatalf("agent complete status=%d body=%s", recAgentComp.Code, recAgentComp.Body.String())
	}

	// Verify status, temp file removed, quota released, audit sanitized.
	_, statusResp := f.callMCPTool(t, "file_transfer_status", map[string]any{"transfer_id": trID})
	st, isErr := structuredToolPayload(t, statusResp)
	if isErr || st["state"] != transferStateCompleted {
		t.Fatalf("status=%#v", st)
	}
	if _, err := os.Stat(filepath.Join(f.tempDir, trID+".part")); !os.IsNotExist(err) {
		t.Fatalf("temp file should be removed after completion, err=%v", err)
	}
	mcpTransfersMu.Lock()
	reserved := mcpTransferTotal
	mcpTransfersMu.Unlock()
	if reserved != 0 {
		t.Fatalf("reserved bytes=%d want 0", reserved)
	}

	var ops []models.MCPOperation
	if err := f.db.Where("lease_id = ?", f.lease.ID).Find(&ops).Error; err != nil {
		t.Fatal(err)
	}
	if len(ops) != 1 || ops[0].State != opSucceeded {
		t.Fatalf("expected 1 succeeded MCPOperation, got %#v", ops)
	}
	if strings.Contains(ops[0].Output, capToken) || strings.Contains(ops[0].Output, agentTicket) || strings.Contains(ops[0].Output, "hello-world") {
		t.Fatalf("operation audit output leaked secret or file bytes: %s", ops[0].Output)
	}
}

func TestHTTPFileTransferDownloadEndToEndWithRange(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	content := []byte("0123456789abcdef")

	_, prepResp := f.callMCPTool(t, "file_download_prepare", map[string]any{
		"agent_uuid": f.node.UUID,
		"path":       "/var/log/app.log",
		"url_token":  true,
	})
	prep, isErr := structuredToolPayload(t, prepResp)
	if isErr {
		t.Fatalf("download prepare failed: %#v", prep)
	}
	trID := prep["transfer_id"].(string)
	capToken := prep["capability_token"].(string)
	downloadURL := prep["download_url"].(string)
	if !strings.Contains(downloadURL, "?token=") {
		t.Fatalf("expected query token in download_url, got %q", downloadURL)
	}
	// Verify resource_link content block present.
	resObj := prepResp["result"].(map[string]any)
	contentBlocks := resObj["content"].([]any)
	if len(contentBlocks) < 2 {
		t.Fatalf("expected text + resource_link content blocks, got %#v", contentBlocks)
	}
	linkBlock := contentBlocks[1].(map[string]any)
	if linkBlock["type"] != "resource_link" || linkBlock["uri"] != downloadURL {
		t.Fatalf("unexpected resource_link: %#v", linkBlock)
	}

	if len(f.dispatched) != 1 {
		t.Fatalf("expected 1 agent.mcp.transfer dispatch, got %d", len(f.dispatched))
	}
	agentTicket := f.dispatched[0].AgentTicket

	// Client GET before agent finishes returns 409 Conflict + Retry-After.
	reqEarly := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:27777/mcp/transfers/"+trID+"/content", nil)
	reqEarly.Header.Set("Authorization", "Transfer "+capToken)
	recEarly := httptest.NewRecorder()
	f.engine.ServeHTTP(recEarly, reqEarly)
	if recEarly.Code != http.StatusConflict || recEarly.Header().Get("Retry-After") == "" {
		t.Fatalf("early GET status=%d retry-after=%q body=%s", recEarly.Code, recEarly.Header().Get("Retry-After"), recEarly.Body.String())
	}

	// Agent pushes 2 chunks + completes.
	pushChunk := func(chunk []byte, start int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/api/clients/transfers/"+trID+"/chunks", bytes.NewReader(chunk))
		req.Header.Set("X-Test-Agent-UUID", f.node.UUID)
		req.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+len(chunk)-1, len(content)))
		rec := httptest.NewRecorder()
		f.engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("agent push start=%d status=%d body=%s", start, rec.Code, rec.Body.String())
		}
	}
	pushChunk(content[:8], 0)
	pushChunk(content[:8], 0) // idempotent retry
	pushChunk(content[8:], 8)

	compBody, _ := json.Marshal(map[string]any{"size": len(content)})
	reqComp := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/api/clients/transfers/"+trID+"/complete", bytes.NewReader(compBody))
	reqComp.Header.Set("X-Test-Agent-UUID", f.node.UUID)
	reqComp.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
	recComp := httptest.NewRecorder()
	f.engine.ServeHTTP(recComp, reqComp)
	if recComp.Code != http.StatusOK {
		t.Fatalf("agent complete status=%d body=%s", recComp.Code, recComp.Body.String())
	}

	// Full GET via Header.
	reqFull := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:27777/mcp/transfers/"+trID+"/content", nil)
	reqFull.Header.Set("Authorization", "Transfer "+capToken)
	recFull := httptest.NewRecorder()
	f.engine.ServeHTTP(recFull, reqFull)
	if recFull.Code != http.StatusOK || !bytes.Equal(recFull.Body.Bytes(), content) {
		t.Fatalf("full GET status=%d body=%q", recFull.Code, recFull.Body.String())
	}
	if recFull.Header().Get("Accept-Ranges") != "bytes" || recFull.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("unexpected download headers: %#v", recFull.Header())
	}

	// Single Range GET via url_token query.
	reqRange := httptest.NewRequest(http.MethodGet, downloadURL, nil)
	reqRange.Header.Set("Range", "bytes=4-9")
	recRange := httptest.NewRecorder()
	f.engine.ServeHTTP(recRange, reqRange)
	if recRange.Code != http.StatusPartialContent || recRange.Body.String() != "456789" {
		t.Fatalf("range GET status=%d body=%q", recRange.Code, recRange.Body.String())
	}
	if recRange.Header().Get("Content-Range") != "bytes 4-9/16" {
		t.Fatalf("Content-Range=%q", recRange.Header().Get("Content-Range"))
	}

	// Suffix range.
	reqSuffix := httptest.NewRequest(http.MethodGet, downloadURL, nil)
	reqSuffix.Header.Set("Range", "bytes=-4")
	recSuffix := httptest.NewRecorder()
	f.engine.ServeHTTP(recSuffix, reqSuffix)
	if recSuffix.Code != http.StatusPartialContent || recSuffix.Body.String() != "cdef" {
		t.Fatalf("suffix GET status=%d body=%q", recSuffix.Code, recSuffix.Body.String())
	}

	// Multi-range rejected with 416.
	reqMulti := httptest.NewRequest(http.MethodGet, downloadURL, nil)
	reqMulti.Header.Set("Range", "bytes=0-1,4-5")
	recMulti := httptest.NewRecorder()
	f.engine.ServeHTTP(recMulti, reqMulti)
	if recMulti.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("multi-range status=%d want 416", recMulti.Code)
	}

	// After idle expiry of a served download, transfer transitions to completed/succeeded and cleans up temp file.
	pruneExpiredTransfers(time.Now().UTC().Add(mcpTransferIdleTTL + time.Minute))
	tr := lookupTransfer(trID)
	if tr == nil || tr.statusPayload()["state"] != transferStateCompleted {
		t.Fatalf("served download after idle expiry should be completed, got %#v", tr)
	}
	if _, err := os.Stat(filepath.Join(f.tempDir, trID+".part")); !os.IsNotExist(err) {
		t.Fatalf("temp file should be removed after download idle expiry")
	}
	var op models.MCPOperation
	if err := f.db.Where("id = ?", prep["operation_id"]).First(&op).Error; err != nil {
		t.Fatal(err)
	}
	if op.State != opSucceeded || op.ExitCode != 0 {
		t.Fatalf("served download operation state=%s exit=%d want succeeded/0", op.State, op.ExitCode)
	}
}

func TestHTTPFileTransferEmptyUploadAndSHA256MismatchAndRevoke(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)

	// 1. Empty upload (0 bytes) completes without PATCH.
	emptySum := sha256.Sum256(nil)
	_, prepEmpty := f.callMCPTool(t, "file_upload_prepare", map[string]any{
		"agent_uuid":      f.node.UUID,
		"path":            "/tmp/empty.txt",
		"size":            0,
		"expected_sha256": hex.EncodeToString(emptySum[:]),
	})
	pe, isErr := structuredToolPayload(t, prepEmpty)
	if isErr {
		t.Fatalf("empty prepare failed: %#v", pe)
	}
	emptyID := pe["transfer_id"].(string)
	emptyTok := pe["capability_token"].(string)
	reqComp := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/mcp/transfers/"+emptyID+"/complete", nil)
	reqComp.Header.Set("Authorization", "Transfer "+emptyTok)
	recComp := httptest.NewRecorder()
	f.engine.ServeHTTP(recComp, reqComp)
	if recComp.Code != http.StatusAccepted {
		t.Fatalf("empty complete status=%d body=%s", recComp.Code, recComp.Body.String())
	}

	// Cancel empty transfer so lease slot frees up.
	_, _ = f.callMCPTool(t, "file_transfer_cancel", map[string]any{"transfer_id": emptyID})

	// 2. SHA-256 mismatch cleans up immediately.
	_, prepBad := f.callMCPTool(t, "file_upload_prepare", map[string]any{
		"agent_uuid":      f.node.UUID,
		"path":            "/tmp/bad.bin",
		"size":            4,
		"expected_sha256": strings.Repeat("0", 64),
	})
	pb, isErr := structuredToolPayload(t, prepBad)
	if isErr {
		t.Fatalf("bad sha prepare failed: %#v", pb)
	}
	badID := pb["transfer_id"].(string)
	badTok := pb["capability_token"].(string)
	reqPatch := httptest.NewRequest(http.MethodPatch, "http://127.0.0.1:27777/mcp/transfers/"+badID+"/content", bytes.NewReader([]byte("test")))
	reqPatch.Header.Set("Authorization", "Transfer "+badTok)
	reqPatch.Header.Set("Content-Range", "bytes 0-3/4")
	recPatch := httptest.NewRecorder()
	f.engine.ServeHTTP(recPatch, reqPatch)
	if recPatch.Code != http.StatusOK {
		t.Fatalf("patch status=%d", recPatch.Code)
	}
	reqBadComp := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/mcp/transfers/"+badID+"/complete", nil)
	reqBadComp.Header.Set("Authorization", "Transfer "+badTok)
	recBadComp := httptest.NewRecorder()
	f.engine.ServeHTTP(recBadComp, reqBadComp)
	if recBadComp.Code != http.StatusUnprocessableEntity {
		t.Fatalf("sha mismatch status=%d want 422", recBadComp.Code)
	}
	if _, err := os.Stat(filepath.Join(f.tempDir, badID+".part")); !os.IsNotExist(err) {
		t.Fatalf("temp file must be deleted on sha mismatch")
	}

	// 3. Lease revoke cancels in-flight transfer and deletes temp file.
	_, prepRev := f.callMCPTool(t, "file_upload_prepare", map[string]any{
		"agent_uuid": f.node.UUID,
		"path":       "/tmp/revoked.bin",
		"size":       100,
	})
	pr, isErr := structuredToolPayload(t, prepRev)
	if isErr {
		t.Fatalf("revoke prepare failed: %#v", pr)
	}
	revID := pr["transfer_id"].(string)
	revTok := pr["capability_token"].(string)
	if _, err := os.Stat(filepath.Join(f.tempDir, revID+".part")); err != nil {
		t.Fatalf("expected temp file before revoke: %v", err)
	}
	stopLeaseOperations(f.lease.ID, true)
	if _, err := os.Stat(filepath.Join(f.tempDir, revID+".part")); !os.IsNotExist(err) {
		t.Fatalf("temp file must be deleted on lease revoke")
	}
	reqAfterRev := httptest.NewRequest(http.MethodPatch, "http://127.0.0.1:27777/mcp/transfers/"+revID+"/content", bytes.NewReader([]byte("abcd")))
	reqAfterRev.Header.Set("Authorization", "Transfer "+revTok)
	reqAfterRev.Header.Set("Content-Range", "bytes 0-3/100")
	recAfterRev := httptest.NewRecorder()
	f.engine.ServeHTTP(recAfterRev, reqAfterRev)
	if recAfterRev.Code != http.StatusGone {
		t.Fatalf("after revoke status=%d want 410", recAfterRev.Code)
	}
}

func TestHTTPFileTransferQuotasAndQueryTokenDisabledByDefault(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	mcpTransferMaxCap = 200

	// Prepare download without url_token -> query token must be rejected.
	_, prepDL := f.callMCPTool(t, "file_download_prepare", map[string]any{
		"agent_uuid": f.node.UUID,
		"path":       "/tmp/secret.bin",
	})
	dl, isErr := structuredToolPayload(t, prepDL)
	if isErr {
		t.Fatalf("dl prepare: %#v", dl)
	}
	dlID := dl["transfer_id"].(string)
	dlTok := dl["capability_token"].(string)
	reqQuery := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:27777/mcp/transfers/"+dlID+"/content?token="+dlTok, nil)
	recQuery := httptest.NewRecorder()
	f.engine.ServeHTTP(recQuery, reqQuery)
	if recQuery.Code != http.StatusUnauthorized {
		t.Fatalf("query token when url_token=false status=%d want 401", recQuery.Code)
	}

	// Second transfer hits storage quota if > 200 bytes.
	_, overQuota := f.callMCPTool(t, "file_upload_prepare", map[string]any{
		"agent_uuid": f.node.UUID,
		"path":       "/tmp/too-big.bin",
		"size":       201,
	})
	if _, isErr := structuredToolPayload(t, overQuota); !isErr {
		t.Fatalf("expected storage quota error")
	}

	// Second active transfer within quota succeeds; third hits per-lease limit (2).
	_, ok2 := f.callMCPTool(t, "file_upload_prepare", map[string]any{
		"agent_uuid": f.node.UUID,
		"path":       "/tmp/ok2.bin",
		"size":       100,
	})
	if _, isErr := structuredToolPayload(t, ok2); isErr {
		t.Fatalf("second transfer should succeed: %#v", ok2)
	}
	_, third := f.callMCPTool(t, "file_upload_prepare", map[string]any{
		"agent_uuid": f.node.UUID,
		"path":       "/tmp/third.bin",
		"size":       50,
	})
	err3, isErr3 := structuredToolPayload(t, third)
	if !isErr3 || !strings.Contains(fmt.Sprint(err3), "too many concurrent") {
		t.Fatalf("expected per-lease concurrency limit, got %#v", err3)
	}
}

func TestHTTPFileTransferUploadPrepareIdempotentRetryRotatesToken(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	payload := []byte("idempotent-upload-payload")

	_, firstResp := f.callMCPTool(t, "file_upload_prepare", map[string]any{
		"agent_uuid":      f.node.UUID,
		"path":            "/tmp/idem.bin",
		"size":            len(payload),
		"idempotency_key": "upload-prep-1",
	})
	first, isErr := structuredToolPayload(t, firstResp)
	if isErr {
		t.Fatalf("first prepare failed: %#v", first)
	}
	trID := first["transfer_id"].(string)
	oldToken := first["capability_token"].(string)

	// Simulate lost response and retry with the same idempotency_key.
	_, retryResp := f.callMCPTool(t, "file_upload_prepare", map[string]any{
		"agent_uuid":      f.node.UUID,
		"path":            "/tmp/idem.bin",
		"size":            len(payload),
		"idempotency_key": "upload-prep-1",
	})
	retry, isErr := structuredToolPayload(t, retryResp)
	if isErr {
		t.Fatalf("retry prepare failed: %#v", retry)
	}
	if retry["transfer_id"] != trID {
		t.Fatalf("retry transfer_id=%v want %s", retry["transfer_id"], trID)
	}
	newToken, _ := retry["capability_token"].(string)
	if newToken == "" || newToken == oldToken {
		t.Fatalf("expected rotated non-empty capability token, old=%q new=%q", oldToken, newToken)
	}
	if retry["transfer_url"] == "" || retry["complete_url"] == "" || retry["auth_header"] == "" {
		t.Fatalf("retry prepare missing URL/auth fields: %#v", retry)
	}

	// Old token must be rejected after rotation.
	reqOld := httptest.NewRequest(http.MethodPatch, "http://127.0.0.1:27777/mcp/transfers/"+trID+"/content", bytes.NewReader(payload))
	reqOld.Header.Set("Authorization", "Transfer "+oldToken)
	reqOld.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
	recOld := httptest.NewRecorder()
	f.engine.ServeHTTP(recOld, reqOld)
	if recOld.Code != http.StatusUnauthorized {
		t.Fatalf("old token status=%d want 401", recOld.Code)
	}

	// Rotated token can complete the upload.
	reqNew := httptest.NewRequest(http.MethodPatch, "http://127.0.0.1:27777/mcp/transfers/"+trID+"/content", bytes.NewReader(payload))
	reqNew.Header.Set("Authorization", "Transfer "+newToken)
	reqNew.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
	recNew := httptest.NewRecorder()
	f.engine.ServeHTTP(recNew, reqNew)
	if recNew.Code != http.StatusOK {
		t.Fatalf("new token patch status=%d body=%s", recNew.Code, recNew.Body.String())
	}
	reqComp := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/mcp/transfers/"+trID+"/complete", nil)
	reqComp.Header.Set("Authorization", "Transfer "+newToken)
	recComp := httptest.NewRecorder()
	f.engine.ServeHTTP(recComp, reqComp)
	if recComp.Code != http.StatusAccepted {
		t.Fatalf("new token complete status=%d body=%s", recComp.Code, recComp.Body.String())
	}
}

func (f *transferTestFixture) prepareReadyDownload(t *testing.T, content []byte) (string, string, string) {
	t.Helper()
	_, prepResp := f.callMCPTool(t, "file_download_prepare", map[string]any{
		"agent_uuid": f.node.UUID,
		"path":       "/var/log/tail.bin",
	})
	prep, isErr := structuredToolPayload(t, prepResp)
	if isErr {
		t.Fatalf("prepare failed: %#v", prep)
	}
	trID := prep["transfer_id"].(string)
	capTok := prep["capability_token"].(string)
	opID := prep["operation_id"].(string)
	agentTicket := f.dispatched[len(f.dispatched)-1].AgentTicket

	if len(content) > 0 {
		reqPush := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/api/clients/transfers/"+trID+"/chunks", bytes.NewReader(content))
		reqPush.Header.Set("X-Test-Agent-UUID", f.node.UUID)
		reqPush.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		reqPush.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(content)-1, len(content)))
		recPush := httptest.NewRecorder()
		f.engine.ServeHTTP(recPush, reqPush)
		if recPush.Code != http.StatusOK {
			t.Fatalf("push status=%d body=%s", recPush.Code, recPush.Body.String())
		}
	}
	compBody, _ := json.Marshal(map[string]any{"size": len(content)})
	reqComp := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/api/clients/transfers/"+trID+"/complete", bytes.NewReader(compBody))
	reqComp.Header.Set("X-Test-Agent-UUID", f.node.UUID)
	reqComp.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
	recComp := httptest.NewRecorder()
	f.engine.ServeHTTP(recComp, reqComp)
	if recComp.Code != http.StatusOK {
		t.Fatalf("complete status=%d body=%s", recComp.Code, recComp.Body.String())
	}
	return trID, capTok, opID
}

func TestHTTPFileTransferDownloadTailRangeDoesNotMarkCompleted(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	content := []byte("0123456789abcdef")

	// Case 1: Only tail range requested -> must expire, NOT mark completed/succeeded.
	trID1, tok1, opID1 := f.prepareReadyDownload(t, content)
	reqTail := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:27777/mcp/transfers/"+trID1+"/content", nil)
	reqTail.Header.Set("Authorization", "Transfer "+tok1)
	reqTail.Header.Set("Range", "bytes=-1")
	recTail := httptest.NewRecorder()
	f.engine.ServeHTTP(recTail, reqTail)
	if recTail.Code != http.StatusPartialContent || recTail.Body.String() != "f" {
		t.Fatalf("tail range status=%d body=%q", recTail.Code, recTail.Body.String())
	}
	pruneExpiredTransfers(time.Now().UTC().Add(mcpTransferIdleTTL + time.Minute))
	tr1 := lookupTransfer(trID1)
	if tr1 == nil || tr1.statusPayload()["state"] != transferStateExpired {
		t.Fatalf("tail-only download must expire, got %#v", tr1.statusPayload())
	}
	var op1 models.MCPOperation
	if err := f.db.Where("id = ?", opID1).First(&op1).Error; err != nil {
		t.Fatal(err)
	}
	if op1.State == opSucceeded {
		t.Fatalf("tail-only download operation must not be succeeded, got %s", op1.State)
	}

	// Case 2: Multiple contiguous ranges covering [0, size) -> marks completed/succeeded.
	trID2, tok2, opID2 := f.prepareReadyDownload(t, content)
	for _, r := range []string{"bytes=0-7", "bytes=8-15"} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:27777/mcp/transfers/"+trID2+"/content", nil)
		req.Header.Set("Authorization", "Transfer "+tok2)
		req.Header.Set("Range", r)
		rec := httptest.NewRecorder()
		f.engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusPartialContent {
			t.Fatalf("range %s status=%d", r, rec.Code)
		}
	}
	pruneExpiredTransfers(time.Now().UTC().Add(mcpTransferIdleTTL + time.Minute))
	tr2 := lookupTransfer(trID2)
	if tr2 == nil || tr2.statusPayload()["state"] != transferStateCompleted {
		t.Fatalf("fully covered ranged download must complete, got %#v", tr2.statusPayload())
	}
	var op2 models.MCPOperation
	if err := f.db.Where("id = ?", opID2).First(&op2).Error; err != nil {
		t.Fatal(err)
	}
	if op2.State != opSucceeded || op2.ExitCode != 0 {
		t.Fatalf("fully covered download operation state=%s exit=%d", op2.State, op2.ExitCode)
	}
}

type barrierReader struct {
	first   []byte
	second  []byte
	step    int
	entered chan struct{}
	release chan struct{}
}

func (b *barrierReader) Read(p []byte) (int, error) {
	switch b.step {
	case 0:
		b.step++
		n := copy(p, b.first)
		return n, nil
	case 1:
		b.step++
		close(b.entered)
		<-b.release
		n := copy(p, b.second)
		return n, nil
	default:
		return 0, io.EOF
	}
}

func TestHTTPFileTransferCancelDuringInFlightUploadDoesNotResurrect(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	partA := []byte("aaaa")
	partB := []byte("bbbb")
	totalLen := len(partA) + len(partB)

	_, prepResp := f.callMCPTool(t, "file_upload_prepare", map[string]any{
		"agent_uuid": f.node.UUID,
		"path":       "/tmp/race.bin",
		"size":       totalLen,
	})
	prep, isErr := structuredToolPayload(t, prepResp)
	if isErr {
		t.Fatalf("prepare failed: %#v", prep)
	}
	trID := prep["transfer_id"].(string)
	tok := prep["capability_token"].(string)

	br := &barrierReader{
		first:   partA,
		second:  partB,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}

	patchDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPatch, "http://127.0.0.1:27777/mcp/transfers/"+trID+"/content", br)
		req.Header.Set("Authorization", "Transfer "+tok)
		req.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", totalLen-1, totalLen))
		rec := httptest.NewRecorder()
		f.engine.ServeHTTP(rec, req)
		patchDone <- rec.Code
	}()

	<-br.entered

	// Cancel transfer concurrently while PATCH holds tr.ioMu and ActiveIO > 0.
	cancelDone := make(chan struct{})
	go func() {
		_, _ = f.callMCPTool(t, "file_transfer_cancel", map[string]any{"transfer_id": trID})
		close(cancelDone)
	}()

	// Wait until cancellation transitions the transfer state and cancels ctx.
	tr := lookupTransfer(trID)
	deadline := time.Now().Add(2 * time.Second)
	for !tr.isTerminal() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !tr.isTerminal() {
		t.Fatal("transfer did not transition to terminal on concurrent cancel")
	}

	// Reservation must still be held while ActiveIO > 0 and temp file still exists.
	mcpTransfersMu.Lock()
	reservedDuringIO := mcpTransferTotal
	mcpTransfersMu.Unlock()
	if reservedDuringIO != int64(totalLen) {
		t.Fatalf("reserved bytes during active I/O = %d want %d", reservedDuringIO, totalLen)
	}

	// Release blocked reader so PATCH finishes and tries to commit.
	close(br.release)
	code := <-patchDone
	<-cancelDone

	if code != http.StatusGone {
		t.Fatalf("in-flight PATCH after cancel status=%d want 410", code)
	}
	if st := tr.statusPayload()["state"]; st != transferStateCancelled {
		t.Fatalf("transfer resurrected! state=%v want cancelled", st)
	}
	if _, err := os.Stat(filepath.Join(f.tempDir, trID+".part")); !os.IsNotExist(err) {
		t.Fatalf("temp file must be deleted after in-flight I/O exits, err=%v", err)
	}
	mcpTransfersMu.Lock()
	reservedAfter := mcpTransferTotal
	mcpTransfersMu.Unlock()
	if reservedAfter != 0 {
		t.Fatalf("reserved bytes after I/O exit = %d want 0", reservedAfter)
	}
}

func TestHTTPFileTransferOfflineAgentQueueCleanup(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	// Use real V2 event queue dispatch (without connected WS -> stays queued as offline agent).
	dispatchMCPTransferFn = dispatchMCPTransfer
	t.Cleanup(func() {
		_ = agent_runtime.RemoveAllV2EventsByMethods(v2.MethodAgentMCPTransfer, v2.MethodAgentMCPCancel, v2.MethodAgentMCPRevoke)
	})

	assertNoQueuedTransfer := func(label string) {
		t.Helper()
		events := agent_runtime.TakeV2Events(f.node.UUID, nil, 32)
		for _, ev := range events {
			if ev.Method == v2.MethodAgentMCPTransfer {
				t.Fatalf("%s: unexpected queued agent.mcp.transfer remained: %#v", label, ev)
			}
		}
	}

	// 1. Cancel drops queued transfer event.
	_, prep1 := f.callMCPTool(t, "file_download_prepare", map[string]any{"agent_uuid": f.node.UUID, "path": "/tmp/a"})
	p1, isErr := structuredToolPayload(t, prep1)
	if isErr {
		t.Fatalf("prep1 failed: %#v", p1)
	}
	_, _ = f.callMCPTool(t, "file_transfer_cancel", map[string]any{"transfer_id": p1["transfer_id"]})
	assertNoQueuedTransfer("cancel")

	// 2. Lease update interrupt drops queued transfer event.
	_, prep2 := f.callMCPTool(t, "file_download_prepare", map[string]any{"agent_uuid": f.node.UUID, "path": "/tmp/b"})
	if p2, isErr := structuredToolPayload(t, prep2); isErr {
		t.Fatalf("prep2 failed: %#v", p2)
	}
	_ = interruptLeaseWork(f.lease.ID)
	assertNoQueuedTransfer("lease update")

	// 3. TTL expiry drops queued transfer event.
	_, prep3 := f.callMCPTool(t, "file_download_prepare", map[string]any{"agent_uuid": f.node.UUID, "path": "/tmp/c"})
	if p3, isErr := structuredToolPayload(t, prep3); isErr {
		t.Fatalf("prep3 failed: %#v", p3)
	}
	pruneExpiredTransfers(time.Now().UTC().Add(mcpTransferActivateTTL + time.Minute))
	assertNoQueuedTransfer("ttl expiry")

	// 4. Lease revoke drops queued transfer event.
	_, prep4 := f.callMCPTool(t, "file_download_prepare", map[string]any{"agent_uuid": f.node.UUID, "path": "/tmp/d"})
	if p4, isErr := structuredToolPayload(t, prep4); isErr {
		t.Fatalf("prep4 failed: %#v", p4)
	}
	stopLeaseOperations(f.lease.ID, true)
	assertNoQueuedTransfer("lease revoke")
}

func TestHTTPFileTransferDispatchConcurrentWithRemoteRevokeAllNoDeadlock(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	t.Cleanup(func() {
		_ = agent_runtime.RemoveAllV2EventsByMethods(v2.MethodAgentMCPTransfer, v2.MethodAgentMCPCancel, v2.MethodAgentMCPRevoke)
	})

	// Case A: DrainRemoteDelivery + remotectl.RevokeAll concurrent with file_download_prepare dispatch.
	var remoteOn atomic.Bool
	remoteOn.Store(true)
	isRemoteMgmtEnabled = remoteOn.Load

	drainEntered := make(chan struct{})
	releaseDrain := make(chan struct{})
	dispatchEntered := make(chan struct{})

	dispatchMCPTransferFn = func(uuid string, params v2.MCPTransferParams, guardedCommit func(enqueue func() bool) bool) bool {
		close(dispatchEntered)
		return dispatchMCPTransfer(uuid, params, guardedCommit)
	}

	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		agent_runtime.DrainRemoteDelivery(func() []agent_runtime.RemovedV2Event {
			close(drainEntered)
			<-releaseDrain
			remoteOn.Store(false)
			remotectl.RevokeAll()
			return agent_runtime.RemoveAllV2EventsByMethods(
				v2.MethodAgentRemote,
				v2.MethodAgentExec,
				v2.MethodAgentMCPExec,
				v2.MethodAgentMCPFile,
				v2.MethodAgentMCPTransfer,
				v2.MethodAgentMCPCancel,
				v2.MethodAgentMCPRenew,
				v2.MethodAgentMCPRevoke,
			)
		})
	}()

	<-drainEntered
	prepDone := make(chan struct{})
	go func() {
		defer close(prepDone)
		_, _ = f.callMCPTool(t, "file_download_prepare", map[string]any{
			"agent_uuid": f.node.UUID,
			"path":       "/tmp/concurrent-revoke.bin",
		})
	}()

	select {
	case <-dispatchEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for prepare to reach dispatch")
	}
	close(releaseDrain)

	select {
	case <-drainDone:
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock: DrainRemoteDelivery + remotectl.RevokeAll did not exit")
	}
	select {
	case <-prepDone:
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock: file_download_prepare did not exit")
	}
	if events := agent_runtime.TakeV2Events(f.node.UUID, nil, 16); len(events) != 0 {
		for _, ev := range events {
			if ev.Method == v2.MethodAgentMCPTransfer {
				t.Fatalf("unexpected agent.mcp.transfer queued after remote off: %#v", ev)
			}
		}
	}
}

func TestHTTPFileTransferUploadCompleteSessionExpiryNoSelfDeadlock(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	dispatchMCPTransferFn = dispatchMCPTransfer
	t.Cleanup(func() {
		_ = agent_runtime.RemoveAllV2EventsByMethods(v2.MethodAgentMCPTransfer, v2.MethodAgentMCPCancel, v2.MethodAgentMCPRevoke)
	})

	payload := []byte("session-expiry-test")
	_, prepResp := f.callMCPTool(t, "file_upload_prepare", map[string]any{
		"agent_uuid": f.node.UUID,
		"path":       "/tmp/self-lock.bin",
		"size":       len(payload),
	})
	prep, isErr := structuredToolPayload(t, prepResp)
	if isErr {
		t.Fatalf("prepare failed: %#v", prep)
	}
	trID := prep["transfer_id"].(string)
	tok := prep["capability_token"].(string)

	reqPatch := httptest.NewRequest(http.MethodPatch, "http://127.0.0.1:27777/mcp/transfers/"+trID+"/content", bytes.NewReader(payload))
	reqPatch.Header.Set("Authorization", "Transfer "+tok)
	reqPatch.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
	recPatch := httptest.NewRecorder()
	f.engine.ServeHTTP(recPatch, reqPatch)
	if recPatch.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", recPatch.Code, recPatch.Body.String())
	}

	// Allow authenticateClientTransfer's loadLiveLease to succeed, then fail
	// the owner lookup inside Phase 2 loadLiveLease so revokeActiveLeases runs
	// synchronously during handleClientTransferUploadComplete.
	lookupCalls := 0
	longTermOwnerLookup = func(uuid string) (bool, error) {
		lookupCalls++
		return lookupCalls == 1, nil
	}

	done := make(chan int, 1)
	go func() {
		reqComp := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/mcp/transfers/"+trID+"/complete", nil)
		reqComp.Header.Set("Authorization", "Transfer "+tok)
		recComp := httptest.NewRecorder()
		f.engine.ServeHTTP(recComp, reqComp)
		done <- recComp.Code
	}()

	select {
	case code := <-done:
		if code != http.StatusForbidden {
			t.Fatalf("complete after synchronous lease revoke status=%d want 403", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("self-deadlock in handleClientTransferUploadComplete on synchronous lease revocation")
	}

	if _, err := os.Stat(filepath.Join(f.tempDir, trID+".part")); !os.IsNotExist(err) {
		t.Fatalf("temp file must be removed after revoke, err=%v", err)
	}
	mcpTransfersMu.Lock()
	reserved := mcpTransferTotal
	mcpTransfersMu.Unlock()
	if reserved != 0 {
		t.Fatalf("reserved bytes=%d want 0", reserved)
	}
}

func TestHTTPFileTransferUploadPrepareConcurrentIdempotentWaiter(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	payload := []byte("concurrent-idempotent-payload")

	entered := make(chan struct{})
	release := make(chan struct{})
	beforeUploadTransferRegisterFn = func(opID string) {
		close(entered)
		<-release
	}

	type callOut struct {
		status int
		resp   map[string]any
	}
	outA := make(chan callOut, 1)
	outB := make(chan callOut, 1)

	args := map[string]any{
		"agent_uuid":      f.node.UUID,
		"path":            "/tmp/concurrent-idem.bin",
		"size":            len(payload),
		"idempotency_key": "concurrent-prep-key",
	}

	go func() {
		st, resp := f.callMCPTool(t, "file_upload_prepare", args)
		outA <- callOut{status: st, resp: resp}
	}()

	<-entered

	go func() {
		st, resp := f.callMCPTool(t, "file_upload_prepare", args)
		outB <- callOut{status: st, resp: resp}
	}()

	// Give goroutine B time to observe reused=true and block on waitTransferPublication.
	time.Sleep(40 * time.Millisecond)
	close(release)

	var resA, resB callOut
	select {
	case resA = <-outA:
	case <-time.After(3 * time.Second):
		t.Fatal("request A timed out")
	}
	select {
	case resB = <-outB:
	case <-time.After(3 * time.Second):
		t.Fatal("request B timed out waiting for transfer publication")
	}

	pA, isErrA := structuredToolPayload(t, resA.resp)
	pB, isErrB := structuredToolPayload(t, resB.resp)
	if isErrA || isErrB {
		t.Fatalf("unexpected error: A=%#v B=%#v", pA, pB)
	}
	if pA["transfer_id"] != pB["transfer_id"] {
		t.Fatalf("transfer_id mismatch: A=%v B=%v", pA["transfer_id"], pB["transfer_id"])
	}
	tokA, _ := pA["capability_token"].(string)
	tokB, _ := pB["capability_token"].(string)
	if tokB == "" || tokB == tokA || pB["transfer_url"] == "" || pB["complete_url"] == "" {
		t.Fatalf("B must receive complete prepare payload with rotated token: A=%#v B=%#v", pA, pB)
	}

	// B's rotated token must be usable to upload and complete.
	trID := pB["transfer_id"].(string)
	reqPatch := httptest.NewRequest(http.MethodPatch, "http://127.0.0.1:27777/mcp/transfers/"+trID+"/content", bytes.NewReader(payload))
	reqPatch.Header.Set("Authorization", "Transfer "+tokB)
	reqPatch.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
	recPatch := httptest.NewRecorder()
	f.engine.ServeHTTP(recPatch, reqPatch)
	if recPatch.Code != http.StatusOK {
		t.Fatalf("B token patch status=%d body=%s", recPatch.Code, recPatch.Body.String())
	}
	reqComp := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/mcp/transfers/"+trID+"/complete", nil)
	reqComp.Header.Set("Authorization", "Transfer "+tokB)
	recComp := httptest.NewRecorder()
	f.engine.ServeHTTP(recComp, reqComp)
	if recComp.Code != http.StatusAccepted {
		t.Fatalf("B token complete status=%d body=%s", recComp.Code, recComp.Body.String())
	}
}

func TestFileToolReusedOperationCompletedBeforeWaitDoesNotHangOrLeak(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFullVersion)

	args := map[string]any{
		"agent_uuid":      f.node.UUID,
		"path":            "/tmp/reused-dir",
		"recursive":       true,
		"idempotency_key": "mkdir-reused-race",
	}

	// Pre-create an in-flight operation matching the exact request digest of fileTool.
	firstDispatched := make(chan string, 1)
	dispatchMCPFileFn = func(uuid string, params v2.MCPFileParams) bool {
		firstDispatched <- params.TaskID
		return true
	}

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		_, _ = f.callMCPTool(t, "file_mkdir", args)
	}()

	var opID string
	select {
	case opID = <-firstDispatched:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first file_mkdir dispatch")
	}

	// On the reused retry, complete the operation AFTER createOperation returns
	// op.FinishedAt == nil and BEFORE waitOperation is called.
	beforeReusedFileWaitFn = func(id string) {
		if id == opID {
			CompleteOperation(opID, f.node.UUID, v2.TaskResultParams{
				TaskID:     opID,
				Result:     `{"ok":true}`,
				ExitCode:   0,
				FinishedAt: time.Now().UTC(),
				Status:     v2.TaskResultStatusFinished,
			})
		}
	}

	retryDone := make(chan map[string]any, 1)
	go func() {
		_, resp := f.callMCPTool(t, "file_mkdir", args)
		retryDone <- resp
	}()

	select {
	case resp := <-retryDone:
		payload, isErr := structuredToolPayload(t, resp)
		if isErr || payload["status"] != opSucceeded {
			t.Fatalf("reused call result=%#v isErr=%v", payload, isErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("wakeup loss: reused fileTool hung waiting on completed operation")
	}

	select {
	case <-firstDone:
	case <-time.After(3 * time.Second):
		t.Fatal("first call did not finish")
	}

	opWaitMu.Lock()
	_, leaked := opWait[opID]
	opWaitMu.Unlock()
	if leaked {
		t.Fatalf("opWait leaked waiter for completed operation %s", opID)
	}
}

func TestFileToolReusedFinishedOperationDoesNotLeakWaiter(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFullVersion)

	dispatchMCPFileFn = func(uuid string, params v2.MCPFileParams) bool {
		go CompleteOperation(params.TaskID, uuid, v2.TaskResultParams{
			TaskID:     params.TaskID,
			Result:     `{"ok":true}`,
			ExitCode:   0,
			FinishedAt: time.Now().UTC(),
			Status:     v2.TaskResultStatusFinished,
		})
		return true
	}

	args := map[string]any{
		"agent_uuid":      f.node.UUID,
		"path":            "/tmp/reused-done",
		"recursive":       false,
		"idempotency_key": "mkdir-done-replay",
	}

	_, firstResp := f.callMCPTool(t, "file_mkdir", args)
	first, isErr := structuredToolPayload(t, firstResp)
	if isErr || first["status"] != opSucceeded {
		t.Fatalf("first mkdir failed: %#v", first)
	}
	opID := first["operation_id"].(string)

	// Replay the already-finished idempotent operation.
	_, replayResp := f.callMCPTool(t, "file_mkdir", args)
	replay, isErr := structuredToolPayload(t, replayResp)
	if isErr || replay["operation_id"] != opID || replay["status"] != opSucceeded {
		t.Fatalf("replay mkdir failed: %#v", replay)
	}

	opWaitMu.Lock()
	_, leaked := opWait[opID]
	opWaitMu.Unlock()
	if leaked {
		t.Fatalf("replaying finished operation %s leaked permanent waiter in opWait", opID)
	}
}

func TestFileToolReusedWaiterClearWakesPeerBeforeSignal(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFullVersion)

	args := map[string]any{
		"agent_uuid":      f.node.UUID,
		"path":            "/tmp/reused-peer-wake",
		"recursive":       true,
		"idempotency_key": "mkdir-peer-wake",
	}

	firstDispatched := make(chan string, 1)
	dispatchMCPFileFn = func(uuid string, params v2.MCPFileParams) bool {
		firstDispatched <- params.TaskID
		return true
	}

	firstDone := make(chan map[string]any, 1)
	go func() {
		_, resp := f.callMCPTool(t, "file_mkdir", args)
		firstDone <- resp
	}()

	var opID string
	select {
	case opID = <-firstDispatched:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first dispatch")
	}

	// Simulate the window where CompleteOperation has persisted finished_at to
	// the DB, but has NOT called signalOperation yet. Reused call B observes
	// the finished row and clears the shared waiter; clearing must close the
	// channel so peer A wakes up immediately instead of hanging 25s.
	beforeReusedFileWaitFn = func(id string) {
		if id == opID {
			now := time.Now().UTC()
			if err := f.db.Model(&models.MCPOperation{}).Where("id = ?", opID).Updates(map[string]any{
				"state":       opSucceeded,
				"output":      `{"ok":true}`,
				"exit_code":   0,
				"finished_at": now,
			}).Error; err != nil {
				t.Errorf("persist finished_at: %v", err)
			}
		}
	}

	retryDone := make(chan map[string]any, 1)
	go func() {
		_, resp := f.callMCPTool(t, "file_mkdir", args)
		retryDone <- resp
	}()

	select {
	case resp := <-retryDone:
		p, isErr := structuredToolPayload(t, resp)
		if isErr || p["status"] != opSucceeded {
			t.Fatalf("reused call B result=%#v isErr=%v", p, isErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reused call B hung")
	}

	select {
	case resp := <-firstDone:
		p, isErr := structuredToolPayload(t, resp)
		if isErr || p["status"] != opSucceeded {
			t.Fatalf("peer call A result=%#v isErr=%v", p, isErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("peer call A lost wakeup after reused call B cleared waiter")
	}

	// Late signalOperation after waiter was already removed and closed must be a safe no-op.
	signalOperation(opID)

	opWaitMu.Lock()
	_, leaked := opWait[opID]
	opWaitMu.Unlock()
	if leaked {
		t.Fatalf("opWait leaked waiter for %s", opID)
	}
}

func TestAgentTransferCompleteIdempotentReplayAndCancelledState(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	payload := []byte("idempotent-complete-payload")
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])

	// 1. Upload complete idempotent replay returns 200 OK while other endpoints return 410 + state.
	_, prepResp := f.callMCPTool(t, "file_upload_prepare", map[string]any{
		"agent_uuid":      f.node.UUID,
		"path":            "/tmp/replay-up.bin",
		"size":            len(payload),
		"expected_sha256": shaHex,
	})
	prep, isErr := structuredToolPayload(t, prepResp)
	if isErr {
		t.Fatalf("upload prepare failed: %#v", prep)
	}
	transferID := prep["transfer_id"].(string)
	capToken := prep["capability_token"].(string)

	patchReq := httptest.NewRequest(http.MethodPatch, "/mcp/transfers/"+transferID+"/content", bytes.NewReader(payload))
	patchReq.Header.Set("Authorization", "Transfer "+capToken)
	patchReq.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
	patchRec := httptest.NewRecorder()
	f.engine.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}

	compClientReq := httptest.NewRequest(http.MethodPost, "/mcp/transfers/"+transferID+"/complete", nil)
	compClientReq.Header.Set("Authorization", "Transfer "+capToken)
	compClientRec := httptest.NewRecorder()
	f.engine.ServeHTTP(compClientRec, compClientReq)
	if compClientRec.Code != http.StatusAccepted {
		t.Fatalf("client complete status=%d body=%s", compClientRec.Code, compClientRec.Body.String())
	}
	if len(f.dispatched) != 1 {
		t.Fatalf("expected 1 dispatched transfer event, got %d", len(f.dispatched))
	}
	agentTicket := f.dispatched[0].AgentTicket

	completeBody := fmt.Sprintf(`{"size":%d,"sha256":%q}`, len(payload), shaHex)
	sendAgentComplete := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/clients/transfers/"+transferID+"/complete", strings.NewReader(body))
		req.Header.Set("X-Test-Agent-UUID", f.node.UUID)
		req.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		f.engine.ServeHTTP(rec, req)
		return rec
	}

	if rec := sendAgentComplete(completeBody); rec.Code != http.StatusOK {
		t.Fatalf("first agent complete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := sendAgentComplete(completeBody); rec.Code != http.StatusOK {
		t.Fatalf("replayed agent complete status=%d body=%s, want 200", rec.Code, rec.Body.String())
	}
	if rec := sendAgentComplete(fmt.Sprintf(`{"size":%d,"sha256":%q}`, len(payload), strings.Repeat("b", 64))); rec.Code != http.StatusConflict {
		t.Fatalf("mismatched replay status=%d, want 409", rec.Code)
	}
	failReq := httptest.NewRequest(http.MethodPost, "/api/clients/transfers/"+transferID+"/fail", strings.NewReader(`{"error":"late"}`))
	failReq.Header.Set("X-Test-Agent-UUID", f.node.UUID)
	failReq.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
	failRec := httptest.NewRecorder()
	f.engine.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusGone || !strings.Contains(failRec.Body.String(), `"state":"completed"`) {
		t.Fatalf("late /fail after complete status=%d body=%s", failRec.Code, failRec.Body.String())
	}

	// 2. Download complete replay returns 200 while ready, then 410 + state=cancelled after cancel.
	_, dlPrepResp := f.callMCPTool(t, "file_download_prepare", map[string]any{
		"agent_uuid": f.node.UUID,
		"path":       "/tmp/replay-dl.bin",
	})
	dlPrep, isErr := structuredToolPayload(t, dlPrepResp)
	if isErr {
		t.Fatalf("download prepare failed: %#v", dlPrep)
	}
	dlID := dlPrep["transfer_id"].(string)
	dlTicket := f.dispatched[len(f.dispatched)-1].AgentTicket

	dlChunkReq := httptest.NewRequest(http.MethodPost, "/api/clients/transfers/"+dlID+"/chunks", bytes.NewReader(payload))
	dlChunkReq.Header.Set("X-Test-Agent-UUID", f.node.UUID)
	dlChunkReq.Header.Set("X-Lite-Transfer-Ticket", dlTicket)
	dlChunkReq.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
	dlChunkRec := httptest.NewRecorder()
	f.engine.ServeHTTP(dlChunkRec, dlChunkReq)
	if dlChunkRec.Code != http.StatusOK {
		t.Fatalf("dl chunk status=%d body=%s", dlChunkRec.Code, dlChunkRec.Body.String())
	}

	sendDLComplete := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/clients/transfers/"+dlID+"/complete", strings.NewReader(completeBody))
		req.Header.Set("X-Test-Agent-UUID", f.node.UUID)
		req.Header.Set("X-Lite-Transfer-Ticket", dlTicket)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		f.engine.ServeHTTP(rec, req)
		return rec
	}
	if rec := sendDLComplete(); rec.Code != http.StatusOK {
		t.Fatalf("first dl complete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := sendDLComplete(); rec.Code != http.StatusOK {
		t.Fatalf("replayed dl complete while ready status=%d body=%s, want 200", rec.Code, rec.Body.String())
	}

	_, cancelResp := f.callMCPTool(t, "file_transfer_cancel", map[string]any{"transfer_id": dlID})
	if _, isErr := structuredToolPayload(t, cancelResp); isErr {
		t.Fatalf("cancel failed: %#v", cancelResp)
	}
	if rec := sendDLComplete(); rec.Code != http.StatusGone || !strings.Contains(rec.Body.String(), `"state":"cancelled"`) {
		t.Fatalf("complete after cancel status=%d body=%s, want 410 with state=cancelled", rec.Code, rec.Body.String())
	}
}

func TestAgentUploadCompleteVsCancelAtomicWinner(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	payload := []byte("atomic-winner-payload")
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])

	_, prepResp := f.callMCPTool(t, "file_upload_prepare", map[string]any{
		"agent_uuid":      f.node.UUID,
		"path":            "/tmp/atomic-win.bin",
		"size":            len(payload),
		"expected_sha256": shaHex,
	})
	prep, isErr := structuredToolPayload(t, prepResp)
	if isErr {
		t.Fatalf("upload prepare failed: %#v", prep)
	}
	transferID := prep["transfer_id"].(string)
	capToken := prep["capability_token"].(string)

	patchReq := httptest.NewRequest(http.MethodPatch, "/mcp/transfers/"+transferID+"/content", bytes.NewReader(payload))
	patchReq.Header.Set("Authorization", "Transfer "+capToken)
	patchReq.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
	patchRec := httptest.NewRecorder()
	f.engine.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch status=%d", patchRec.Code)
	}
	compClientReq := httptest.NewRequest(http.MethodPost, "/mcp/transfers/"+transferID+"/complete", nil)
	compClientReq.Header.Set("Authorization", "Transfer "+capToken)
	compClientRec := httptest.NewRecorder()
	f.engine.ServeHTTP(compClientRec, compClientReq)
	if compClientRec.Code != http.StatusAccepted {
		t.Fatalf("client complete status=%d", compClientRec.Code)
	}
	agentTicket := f.dispatched[0].AgentTicket

	// Interleave a concurrent cancel right before upload complete acquires tr.mu.
	// Note cancel runs in a goroutine because terminateTransfer acquires tr.ioMu
	// after updating tr.State under tr.mu, so tr.State transitions to cancelled
	// immediately while handleAgentTransferComplete still holds tr.ioMu.
	oldHook := beforeUploadCompleteCommitFn
	cancelDone := make(chan struct{})
	beforeUploadCompleteCommitFn = func(id string) {
		if id != transferID {
			return
		}
		tr := lookupTransfer(id)
		go func() {
			defer close(cancelDone)
			terminateTransfer(tr, transferStateCancelled, "cancelled during complete", opCancelled)
		}()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if tr.isTerminal() {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	t.Cleanup(func() { beforeUploadCompleteCommitFn = oldHook })

	req := httptest.NewRequest(
		http.MethodPost,
		"/api/clients/transfers/"+transferID+"/complete",
		strings.NewReader(fmt.Sprintf(`{"size":%d,"sha256":%q}`, len(payload), shaHex)),
	)
	req.Header.Set("X-Test-Agent-UUID", f.node.UUID)
	req.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.engine.ServeHTTP(rec, req)
	<-cancelDone

	if rec.Code != http.StatusGone {
		t.Fatalf("expected 410 Gone when cancel won tr.mu, got status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"state":"cancelled"`) {
		t.Fatalf("expected state=cancelled in 410 body, got %s", rec.Body.String())
	}

	// Subsequent replay must also return 410 cancelled, never 200 completed.
	replayReq := httptest.NewRequest(
		http.MethodPost,
		"/api/clients/transfers/"+transferID+"/complete",
		strings.NewReader(fmt.Sprintf(`{"size":%d,"sha256":%q}`, len(payload), shaHex)),
	)
	replayReq.Header.Set("X-Test-Agent-UUID", f.node.UUID)
	replayReq.Header.Set("X-Lite-Transfer-Ticket", agentTicket)
	replayReq.Header.Set("Content-Type", "application/json")
	replayRec := httptest.NewRecorder()
	f.engine.ServeHTTP(replayRec, replayReq)
	if replayRec.Code != http.StatusGone || !strings.Contains(replayRec.Body.String(), `"state":"cancelled"`) {
		t.Fatalf("replay after cancelled transfer status=%d body=%s", replayRec.Code, replayRec.Body.String())
	}
}

// Advance a simulated clock after each successful network write.
type slowDownloadWriter struct {
	*httptest.ResponseRecorder
	now time.Time
}

func (w *slowDownloadWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	w.now = w.now.Add(time.Minute)
	pruneExpiredTransfers(w.now)
	return n, err
}

func TestHTTPFileTransferContinuousDownloadOutlastsIdleTimeout(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	content := bytes.Repeat([]byte("a"), 10*mcpTransferCopyBufBytes)
	id, token, _ := f.prepareReadyDownload(t, content)
	w := &slowDownloadWriter{httptest.NewRecorder(), time.Now().UTC()}
	mcpTransferNowFunc = func() time.Time { return w.now }
	req := httptest.NewRequest(http.MethodGet, "/mcp/transfers/"+id+"/content", nil)
	req.Header.Set("Authorization", "Transfer "+token)
	f.engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), content) {
		t.Fatalf("status=%d received=%d want=%d", w.Code, w.Body.Len(), len(content))
	}
}

func TestHTTPFileTransferServedDownloadsReleaseSlotsAndRetainBytes(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	var retained int64
	for _, content := range [][]byte{[]byte("first"), nil, []byte("third")} {
		id, token, opID := f.prepareReadyDownload(t, content)
		req := httptest.NewRequest(http.MethodGet, "/mcp/transfers/"+id+"/content", nil)
		req.Header.Set("Authorization", "Transfer "+token)
		rec := httptest.NewRecorder()
		f.engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), content) {
			t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
		}
		op, err := loadOperation(f.lease.ID, opID)
		if err != nil || !operationSucceeded(op) || runningOperationCount(f.lease.ID) != 0 {
			t.Fatalf("state=%s err=%v", op.State, err)
		}
		retained += int64(len(content))
		if mcpTransferTotal != retained {
			t.Fatalf("reserved=%d want %d", mcpTransferTotal, retained)
		}
	}
	pruneExpiredTransfers(time.Now().UTC().Add(mcpTransferIdleTTL + time.Minute))
	if mcpTransferTotal != 0 {
		t.Fatalf("retained %d bytes after expiry", mcpTransferTotal)
	}
}

func TestHTTPFileTransferCancelByOperation(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	id, token, opID := f.prepareReadyDownload(t, []byte("file"))
	_, rpc := f.callMCPTool(t, "cancel_operation", map[string]any{"operation_id": opID})
	result, bad := structuredToolPayload(t, rpc)
	if bad || result["status"] != opCancelled {
		t.Fatalf("cancel result: %v", result)
	}
	req := httptest.NewRequest(http.MethodGet, "/mcp/transfers/"+id+"/content", nil)
	req.Header.Set("Authorization", "Transfer "+token)
	rec := httptest.NewRecorder()
	f.engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusGone || mcpTransferTotal != 0 || runningOperationCount(f.lease.ID) != 0 {
		t.Fatalf("status=%d reserved=%d", rec.Code, mcpTransferTotal)
	}
}

func TestHTTPFileTransferRestartReleasesInterruptedOperations(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	_, _, opID := f.prepareReadyDownload(t, []byte("waiting"))
	other, _, err := createOperation(f.lease, f.node.UUID, "exec", "", "", f.lease.ExpiresAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := InvalidateActiveLeases(); err != nil {
		t.Fatal(err)
	}
	op, err := loadOperation(f.lease.ID, opID)
	if err != nil || op.State != opUnknown || op.FinishedAt == nil {
		t.Fatalf("transfer state=%s finished=%v err=%v", op.State, op.FinishedAt, err)
	}
	untouched, err := loadOperation(f.lease.ID, other.ID)
	if err != nil || untouched.State != opAccepted || runningOperationCount(f.lease.ID) != 1 {
		t.Fatalf("unrelated operation state=%s err=%v", untouched.State, err)
	}
	signalOperation(other.ID)
}

func TestCleanupTransferTempDirKeepsUnrelatedEntries(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFileTransferVersion)
	id, err := newID("tr_")
	if err != nil {
		t.Fatal(err)
	}
	part, err := createTransferTempFile(id)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(f.tempDir, "other.part")
	dir := filepath.Join(f.tempDir, "tr_"+strings.Repeat("b", 32)+".part")
	if err := os.WriteFile(other, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := CleanupTransferTempDir(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Fatalf("orphan still present: %v", err)
	}
	for _, path := range []string{other, dir} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadOutputPaginatesLateDownloadUntilExpiry(t *testing.T) {
	f := setupTransferFixture(t, v2.MCPFullVersion)
	op, _, err := createOperation(f.lease, f.node.UUID, "file.download.read", "", "", f.lease.ExpiresAt)
	if err != nil {
		t.Fatal(err)
	}
	raw := `{"ok":true,"data":{"content":"YWJj","bytes":3}}`
	if !CompleteOperation(op.ID, f.node.UUID, v2.TaskResultParams{TaskID: op.ID, Result: raw, Status: v2.TaskResultStatusFinished}) {
		t.Fatal("completion rejected")
	}
	args := map[string]any{"operation_id": op.ID, "max_bytes": 16}
	var got string
	for len(got) < len(raw) {
		args["cursor"] = len(got)
		_, rpc := f.callMCPTool(t, "read_output", args)
		page, bad := structuredToolPayload(t, rpc)
		text, _ := page["stdout"].(string)
		if bad || text == "" {
			t.Fatalf("empty page: %v", page)
		}
		got += text
	}
	if got != raw {
		t.Fatalf("late output=%q", got)
	}
	pruneTransientOutputs(time.Now().UTC().Add(transientOutputTTL + time.Second))
	_, rpc := f.callMCPTool(t, "read_output", args)
	if _, bad := structuredToolPayload(t, rpc); !bad {
		t.Fatal("expired body should require a fresh read")
	}
}
