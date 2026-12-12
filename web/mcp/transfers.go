package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/models"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
)

const (
	mcpTransferChunkBytes         int64 = 5 << 20
	mcpTransferMaxFileBytes       int64 = 2 << 30
	mcpLegacyMaxFileBytes         int64 = 8 << 20
	mcpTransferMaxPerLease              = 2
	mcpTransferMaxReservedBytes   int64 = 8 << 30
	mcpTransferDiskFractionDenom  int64 = 5
	mcpTransferActivateTTL              = 3 * time.Minute
	mcpTransferIdleTTL                  = 5 * time.Minute
	mcpTransferCompletedRetention       = 5 * time.Minute
	mcpTransferCopyBufBytes             = 64 << 10
	mcpTransferMaxChunkOverhead   int64 = 1024
	mcpTransferMaxServedIntervals       = 64

	transferDirUpload   = "upload"
	transferDirDownload = "download"

	transferStateAwaitingClient = "awaiting_client"
	transferStateUploading      = "uploading"
	transferStateAwaitingAgent  = "awaiting_agent"
	transferStateDelivering     = "delivering"
	transferStateCollecting     = "collecting"
	transferStateReady          = "ready"
	transferStateCompleted      = "completed"
	transferStateFailed         = "failed"
	transferStateCancelled      = "cancelled"
	transferStateExpired        = "expired"
	transferStateRevoked        = "revoked"

	tokenPrefixTransfer      = "mct_"
	tokenPrefixAgentTransfer = "mca_"
)

type toolResultWithContent struct {
	Payload      any
	ExtraContent []gin.H
}

func unwrapToolResult(raw any) (any, []gin.H) {
	if wrapped, ok := raw.(toolResultWithContent); ok {
		return wrapped.Payload, wrapped.ExtraContent
	}
	return raw, nil
}

type byteInterval struct {
	Start int64
	End   int64 // exclusive
}

type mcpTransfer struct {
	// Lock ordering invariant across all code paths:
	//   remoteDeliveryMu -> tr.ioMu -> mcpTransfersMu -> tr.mu
	// Never call GuardRemoteDelivery, DrainRemoteDelivery, loadLiveLease, or
	// any function that may synchronously invoke revokeActiveLeases while
	// holding tr.ioMu, mcpTransfersMu, or tr.mu.
	mu   sync.Mutex
	ioMu sync.Mutex

	ID                  string
	LeaseID             string
	OperationID         string
	AgentUUID           string
	Direction           string
	Path                string
	DeclaredSize        int64
	ReservedBytes       int64
	TransferredBytes    int64
	LastChunkStart      int64
	HasLastChunk        bool
	Overwrite           bool
	ExpectedSHA256      string
	ActualSHA256        string
	AllowURLToken       bool
	ClientServed        bool
	ServedIntervals     []byteInterval
	ServedOverflow      bool
	CapabilityHash      string
	AgentTicketHash     string
	CompletedTicketHash string
	State               string
	Error               string
	TempPath            string
	CreatedAt           time.Time
	ActivatedAt         time.Time
	LastActivity        time.Time
	ActivateExpiresAt   time.Time
	LeaseExpiresAt      time.Time
	FinishedAt          time.Time
	ActiveIO            int
	CleanupPending      bool
	ctx                 context.Context
	cancel              context.CancelFunc
}

type transferPublication struct {
	done chan struct{}
	tr   *mcpTransfer
	err  error
}

var (
	mcpTransfersMu   sync.Mutex
	mcpTransfers     = map[string]*mcpTransfer{}
	mcpTransferTotal int64

	opTransferPubMu sync.Mutex
	opTransferPubs  = map[string]*transferPublication{}

	mcpTransferRootFunc            = defaultMCPTransferRoot
	mcpTransferNowFunc             = func() time.Time { return time.Now().UTC() }
	mcpTransferMaxCap              = mcpTransferMaxReservedBytes
	beforeUploadTransferRegisterFn func(opID string)
	beforeUploadCompleteCommitFn   func(transferID string)
)

func publishTransferResult(opID string, tr *mcpTransfer, err error) {
	if opID == "" {
		return
	}
	opTransferPubMu.Lock()
	pub := opTransferPubs[opID]
	delete(opTransferPubs, opID)
	if pub != nil {
		pub.tr = tr
		pub.err = err
		close(pub.done)
	}
	opTransferPubMu.Unlock()
}

func waitTransferPublication(leaseID, opID string) (*mcpTransfer, error, bool) {
	if opID == "" {
		return nil, nil, false
	}
	opTransferPubMu.Lock()
	if existing := findTransferByOperationID(leaseID, opID); existing != nil {
		opTransferPubMu.Unlock()
		return existing, nil, true
	}
	pub := opTransferPubs[opID]
	if pub == nil {
		pub = &transferPublication{done: make(chan struct{})}
		opTransferPubs[opID] = pub
	}
	opTransferPubMu.Unlock()

	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case <-pub.done:
		return pub.tr, pub.err, true
	case <-timer.C:
		opTransferPubMu.Lock()
		if opTransferPubs[opID] == pub {
			delete(opTransferPubs, opID)
		}
		opTransferPubMu.Unlock()
		if existing := findTransferByOperationID(leaseID, opID); existing != nil {
			return existing, nil, true
		}
		return nil, nil, false
	}
}

func defaultMCPTransferRoot() string {
	if env := strings.TrimSpace(os.Getenv("LITE_MCP_TRANSFER_DIR")); env != "" {
		return filepath.Clean(env)
	}
	return filepath.Join(".", "data", ".mcp_transfers")
}

// CleanupTransferTempDir removes orphaned temporary transfer files left behind
// by a previous process run.
func CleanupTransferTempDir() error {
	root := mcpTransferRootFunc()
	if strings.TrimSpace(root) == "" {
		return nil
	}
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var firstErr error
	for _, entry := range entries {
		id, part := strings.CutSuffix(entry.Name(), ".part")
		if !part || !entry.Type().IsRegular() || len(id) != len("tr_")+32 || !validTransferID(id) {
			continue
		}
		if err := os.Remove(filepath.Join(root, entry.Name())); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// RegisterAgent binds Agent-initiated binary HTTP chunk transfer routes under
// the authenticated /api/clients group.
func RegisterAgent(r gin.IRouter) {
	g := r.Group("/transfers")
	g.GET("/:transfer_id/chunks", handleAgentTransferGetChunk)
	g.POST("/:transfer_id/chunks", handleAgentTransferPostChunk)
	g.POST("/:transfer_id/complete", handleAgentTransferComplete)
	g.POST("/:transfer_id/fail", handleAgentTransferFail)
}

func dispatchMCPSubpath(c *gin.Context) {
	trimmed := strings.Trim(c.Param("path"), "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) != 3 || parts[0] != "transfers" {
		rejectPublicMCP(c)
		return
	}
	transferID := strings.TrimSpace(parts[1])
	action := parts[2]
	if !validTransferID(transferID) {
		rejectPublicMCP(c)
		return
	}
	switch action {
	case "content":
		switch c.Request.Method {
		case http.MethodGet:
			handleClientTransferDownload(c, transferID)
		case http.MethodPatch:
			handleClientTransferUploadChunk(c, transferID)
		case http.MethodOptions:
			handleTransferCORS(c)
		default:
			c.Header("Allow", "GET, PATCH, OPTIONS")
			c.AbortWithStatus(http.StatusMethodNotAllowed)
		}
	case "complete":
		switch c.Request.Method {
		case http.MethodPost:
			handleClientTransferUploadComplete(c, transferID)
		case http.MethodOptions:
			handleTransferCORS(c)
		default:
			c.Header("Allow", "POST, OPTIONS")
			c.AbortWithStatus(http.StatusMethodNotAllowed)
		}
	default:
		rejectPublicMCP(c)
	}
}

func validTransferID(id string) bool {
	if !strings.HasPrefix(id, "tr_") || len(id) < 12 || len(id) > 64 {
		return false
	}
	for _, r := range id[3:] {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

func setTransferSecurityHeaders(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	c.Header("Pragma", "no-cache")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Content-Type-Options", "nosniff")
}

func applyTransferCORS(c *gin.Context) {
	origin := strings.TrimSpace(c.GetHeader("Origin"))
	if origin == "" || !mcpOriginAllowed(c) {
		return
	}
	c.Header("Access-Control-Allow-Origin", origin)
	c.Header("Vary", "Origin")
	c.Header("Access-Control-Allow-Methods", "GET, PATCH, POST, OPTIONS")
	c.Header("Access-Control-Allow-Headers", "Authorization, Content-Type, Content-Range, Range")
	c.Header("Access-Control-Expose-Headers", "Upload-Offset, Accept-Ranges, Content-Range, Content-Length, Retry-After")
	c.Header("Access-Control-Max-Age", "600")
}

func handleTransferCORS(c *gin.Context) {
	if abortIfMCPDisabled(c) {
		return
	}
	setTransferSecurityHeaders(c)
	if !requireAllowedMCPOrigin(c) {
		return
	}
	applyTransferCORS(c)
	c.Status(http.StatusNoContent)
}

func buildUploadPreparePayload(base, transferID, operationID, state, remotePath string, size, uploadOffset int64, capabilityToken string, expiresAt time.Time) gin.H {
	transferURL := base + "/mcp/transfers/" + transferID + "/content"
	completeURL := base + "/mcp/transfers/" + transferID + "/complete"
	return gin.H{
		"transfer_id":      transferID,
		"operation_id":     operationID,
		"direction":        transferDirUpload,
		"state":            state,
		"path":             remotePath,
		"size":             size,
		"upload_offset":    uploadOffset,
		"transfer_url":     transferURL,
		"complete_url":     completeURL,
		"capability_token": capabilityToken,
		"auth_header":      "Authorization: Transfer " + capabilityToken,
		"expires_at":       expiresAt.UTC().Format(time.RFC3339),
		"max_chunk_bytes":  mcpTransferChunkBytes,
		"supports_range":   false,
	}
}

func fileUploadPrepareTool(c *gin.Context, lease models.MCPLease, args map[string]any, now time.Time) (any, error) {
	node, err := lookupAuthorizedNode(lease, stringArg(args, "agent_uuid"))
	if err != nil {
		return nil, err
	}
	if !agentSupportsMCPTransfer(node) {
		return nil, errTool("this agent requires MCP protocol version 2 for HTTP file transfer; upgrade Lite-agent or use legacy chunked upload for small files")
	}
	remotePath := stringArg(args, "path")
	if remotePath == "" {
		return nil, errTool("path is required")
	}
	if !hasArg(args, "size") {
		return nil, errTool("size is required")
	}
	size, err := optionalInt64Arg(args, "size")
	if err != nil {
		return nil, err
	}
	if size > mcpTransferMaxFileBytes {
		return nil, errTool("file exceeds the 2 GiB transfer limit")
	}
	expectedSHA := strings.ToLower(stringArg(args, "expected_sha256"))
	if expectedSHA != "" && !validSHA256Hex(expectedSHA) {
		return nil, errTool("expected_sha256 must be a 64-character hex string")
	}
	overwrite := boolArg(args)
	idem := stringArg(args, "idempotency_key")

	pruneExpiredTransfers(now)
	deadline := lease.ExpiresAt
	digest := requestDigest(map[string]any{
		"agent_uuid":      node.UUID,
		"direction":       transferDirUpload,
		"path":            remotePath,
		"size":            size,
		"overwrite":       overwrite,
		"expected_sha256": expectedSHA,
	})
	// Check quotas before allocating an operation unless an idempotent retry may
	// reuse an existing operation without consuming additional capacity.
	if idem == "" {
		if err := checkTransferQuotas(lease.ID, size); err != nil {
			return nil, err
		}
	}

	op, reused, err := createOperation(lease, node.UUID, "file.transfer.upload", idem, digest, deadline)
	if err != nil {
		return nil, err
	}
	if reused {
		if existing := findTransferByOperationID(lease.ID, op.ID); existing != nil {
			return replayUploadPrepare(c, existing, now)
		}
		if op.FinishedAt == nil {
			if existing, pubErr, ok := waitTransferPublication(lease.ID, op.ID); ok {
				if pubErr != nil {
					return nil, pubErr
				}
				if existing != nil {
					return replayUploadPrepare(c, existing, now)
				}
			}
			if updatedOp, loadErr := loadOperation(lease.ID, op.ID); loadErr == nil {
				op = updatedOp
			}
		}
		return gin.H{
			"operation_id": op.ID,
			"status":       op.State,
		}, nil
	}

	var publishedTr *mcpTransfer
	var publishErr error
	defer func() {
		publishTransferResult(op.ID, publishedTr, publishErr)
	}()

	if err := checkTransferQuotas(lease.ID, size); err != nil {
		publishErr = err
		failOperation(op.ID, err.Error())
		return nil, err
	}

	transferID, err := newID("tr_")
	if err != nil {
		publishErr = err
		failOperation(op.ID, err.Error())
		return nil, err
	}
	capabilityToken, capabilityHash, err := newOpaqueToken(tokenPrefixTransfer)
	if err != nil {
		publishErr = err
		failOperation(op.ID, err.Error())
		return nil, err
	}
	tempPath, err := createTransferTempFile(transferID)
	if err != nil {
		publishErr = errTool("failed to allocate temporary transfer storage")
		failOperation(op.ID, "failed to allocate temporary transfer storage")
		return nil, publishErr
	}

	if beforeUploadTransferRegisterFn != nil {
		beforeUploadTransferRegisterFn(op.ID)
	}

	ctx, cancel := context.WithCancel(context.Background())
	activateExp := minTime(lease.ExpiresAt, now.Add(mcpTransferActivateTTL))
	tr := &mcpTransfer{
		ID:                transferID,
		LeaseID:           lease.ID,
		OperationID:       op.ID,
		AgentUUID:         node.UUID,
		Direction:         transferDirUpload,
		Path:              remotePath,
		DeclaredSize:      size,
		ReservedBytes:     size,
		Overwrite:         overwrite,
		ExpectedSHA256:    expectedSHA,
		CapabilityHash:    capabilityHash,
		State:             transferStateAwaitingClient,
		TempPath:          tempPath,
		CreatedAt:         now,
		LastActivity:      now,
		ActivateExpiresAt: activateExp,
		LeaseExpiresAt:    lease.ExpiresAt,
		ctx:               ctx,
		cancel:            cancel,
	}
	if err := registerTransfer(tr); err != nil {
		cancel()
		_ = os.Remove(tempPath)
		publishErr = err
		failOperation(op.ID, err.Error())
		return nil, err
	}
	publishedTr = tr
	markOperationRunning(op.ID)

	return buildUploadPreparePayload(
		transferBaseURL(c),
		transferID,
		op.ID,
		transferStateAwaitingClient,
		remotePath,
		size,
		0,
		capabilityToken,
		activateExp,
	), nil
}

// replayUploadPrepare rotates the capability token for an idempotent retry of
// an in-progress upload so a client that lost the initial prepare response can
// resume safely while invalidating the previous token.
func replayUploadPrepare(c *gin.Context, tr *mcpTransfer, now time.Time) (any, error) {
	newToken, newHash, err := newOpaqueToken(tokenPrefixTransfer)
	if err != nil {
		return nil, err
	}
	tr.ioMu.Lock()
	tr.mu.Lock()
	canRotate := !tr.CleanupPending &&
		!transferStateIsTerminal(tr.State) &&
		(tr.State == transferStateAwaitingClient || tr.State == transferStateUploading) &&
		tr.effectiveExpiryLocked().After(now)
	if !canRotate {
		tr.mu.Unlock()
		tr.ioMu.Unlock()
		return tr.statusPayload(), nil
	}
	tr.CapabilityHash = newHash
	tr.LastActivity = now
	if tr.ActivatedAt.IsZero() {
		tr.ActivateExpiresAt = minTime(tr.LeaseExpiresAt, now.Add(mcpTransferActivateTTL))
	}
	transferID := tr.ID
	opID := tr.OperationID
	state := tr.State
	remotePath := tr.Path
	size := tr.DeclaredSize
	offset := tr.TransferredBytes
	expiresAt := tr.effectiveExpiryLocked()
	tr.mu.Unlock()
	tr.ioMu.Unlock()

	return buildUploadPreparePayload(
		transferBaseURL(c),
		transferID,
		opID,
		state,
		remotePath,
		size,
		offset,
		newToken,
		expiresAt,
	), nil
}

func fileDownloadPrepareTool(c *gin.Context, lease models.MCPLease, args map[string]any, now time.Time) (any, error) {
	node, err := lookupAuthorizedNode(lease, stringArg(args, "agent_uuid"))
	if err != nil {
		return nil, err
	}
	if !agentSupportsMCPTransfer(node) {
		return nil, errTool("this agent requires MCP protocol version 2 for HTTP file transfer; upgrade Lite-agent or use legacy chunked download for small files")
	}
	remotePath := stringArg(args, "path")
	if remotePath == "" {
		return nil, errTool("path is required")
	}
	allowURLToken := boolArgNamed(args, "url_token")

	pruneExpiredTransfers(now)
	if err := checkTransferQuotas(lease.ID, 0); err != nil {
		return nil, err
	}

	transferID, err := newID("tr_")
	if err != nil {
		return nil, err
	}
	capabilityToken, capabilityHash, err := newOpaqueToken(tokenPrefixTransfer)
	if err != nil {
		return nil, err
	}
	agentTicket, agentTicketHash, err := newOpaqueToken(tokenPrefixAgentTransfer)
	if err != nil {
		return nil, err
	}
	tempPath, err := createTransferTempFile(transferID)
	if err != nil {
		return nil, errTool("failed to allocate temporary transfer storage")
	}
	deadline := lease.ExpiresAt
	digest := requestDigest(map[string]any{
		"agent_uuid": node.UUID,
		"direction":  transferDirDownload,
		"path":       remotePath,
		"url_token":  allowURLToken,
	})
	op, _, err := createOperation(lease, node.UUID, "file.transfer.download", "", digest, deadline)
	if err != nil {
		_ = os.Remove(tempPath)
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	activateExp := minTime(lease.ExpiresAt, now.Add(mcpTransferActivateTTL))
	tr := &mcpTransfer{
		ID:                transferID,
		LeaseID:           lease.ID,
		OperationID:       op.ID,
		AgentUUID:         node.UUID,
		Direction:         transferDirDownload,
		Path:              remotePath,
		AllowURLToken:     allowURLToken,
		CapabilityHash:    capabilityHash,
		AgentTicketHash:   agentTicketHash,
		State:             transferStateCollecting,
		TempPath:          tempPath,
		CreatedAt:         now,
		LastActivity:      now,
		ActivateExpiresAt: activateExp,
		LeaseExpiresAt:    lease.ExpiresAt,
		ctx:               ctx,
		cancel:            cancel,
	}

	if err := registerTransfer(tr); err != nil {
		cancel()
		_ = os.Remove(tempPath)
		failOperation(op.ID, err.Error())
		return nil, err
	}
	params := v2.MCPTransferParams{
		TaskID:                 op.ID,
		TransferID:             transferID,
		LeaseID:                lease.ID,
		OperationID:            op.ID,
		Direction:              transferDirDownload,
		Path:                   remotePath,
		ChunkBytes:             mcpTransferChunkBytes,
		AgentTicket:            agentTicket,
		ExpiresAt:              lease.ExpiresAt,
		OperationDeadline:      activateExp,
		ExecutionLeaseDeadline: minTime(activateExp, lease.ExpiresAt, now.Add(executionLeaseWindow)),
	}
	// Acquire tr.ioMu only INSIDE GuardRemoteDelivery (remoteDeliveryMu -> tr.ioMu -> tr.mu)
	// so dispatch cannot deadlock with DrainRemoteDelivery / remotectl.RevokeAll.
	dispatched := dispatchMCPTransferFn(node.UUID, params, func(enqueue func() bool) bool {
		tr.ioMu.Lock()
		defer tr.ioMu.Unlock()
		tr.mu.Lock()
		ok := !tr.CleanupPending && !transferStateIsTerminal(tr.State) && tr.State == transferStateCollecting
		tr.mu.Unlock()
		if !ok {
			return false
		}
		return enqueue()
	})
	if !dispatched {
		if !tr.isTerminal() {
			terminateTransfer(tr, transferStateFailed, "the transfer request could not be delivered", opExpired)
		}
		return nil, errTool("the transfer request could not be delivered")
	}
	markOperationRunning(op.ID)

	base := transferBaseURL(c)
	transferURL := base + "/mcp/transfers/" + transferID + "/content"
	payload := gin.H{
		"transfer_id":      transferID,
		"operation_id":     op.ID,
		"direction":        transferDirDownload,
		"state":            transferStateCollecting,
		"path":             remotePath,
		"transfer_url":     transferURL,
		"capability_token": capabilityToken,
		"auth_header":      "Authorization: Transfer " + capabilityToken,
		"expires_at":       activateExp.UTC().Format(time.RFC3339),
		"max_chunk_bytes":  mcpTransferChunkBytes,
		"supports_range":   true,
	}
	if allowURLToken {
		downloadURL := transferURL + "?token=" + url.QueryEscape(capabilityToken)
		payload["download_url"] = downloadURL
		linkName := safeDownloadFilename(remotePath)
		return toolResultWithContent{
			Payload: payload,
			ExtraContent: []gin.H{
				{
					"type":     "resource_link",
					"uri":      downloadURL,
					"name":     linkName,
					"mimeType": "application/octet-stream",
				},
			},
		}, nil
	}
	return payload, nil
}

func fileTransferStatusTool(lease models.MCPLease, transferID string) (any, error) {
	transferID = strings.TrimSpace(transferID)
	if transferID == "" {
		return nil, errTool("transfer_id is required")
	}
	pruneExpiredTransfers(mcpTransferNowFunc())
	tr := lookupTransferForLease(lease.ID, transferID)
	if tr == nil {
		return nil, errTool("transfer not found")
	}
	return tr.statusPayload(), nil
}

func fileTransferCancelTool(lease models.MCPLease, transferID string) (any, error) {
	transferID = strings.TrimSpace(transferID)
	if transferID == "" {
		return nil, errTool("transfer_id is required")
	}
	tr := lookupTransferForLease(lease.ID, transferID)
	if tr == nil {
		return nil, errTool("transfer not found")
	}
	tr.cancelByClient()
	return tr.statusPayload(), nil
}

func (tr *mcpTransfer) cancelByClient() {
	if !tr.isTerminal() {
		agent_runtime.DispatchV2Event(tr.AgentUUID, v2.MethodAgentMCPCancel, v2.MCPCancelParams{
			OperationID: tr.OperationID,
			LeaseID:     tr.LeaseID,
		})
		terminateTransfer(tr, transferStateCancelled, "cancelled by client", opCancelled)
	}
}

func (tr *mcpTransfer) isTerminal() bool {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return transferStateIsTerminal(tr.State)
}

func transferStateIsTerminal(state string) bool {
	switch state {
	case transferStateCompleted, transferStateFailed, transferStateCancelled, transferStateExpired, transferStateRevoked:
		return true
	default:
		return false
	}
}

func (tr *mcpTransfer) statusPayload() gin.H {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	out := gin.H{
		"transfer_id":       tr.ID,
		"operation_id":      tr.OperationID,
		"agent_uuid":        tr.AgentUUID,
		"direction":         tr.Direction,
		"path":              tr.Path,
		"state":             tr.State,
		"declared_bytes":    tr.DeclaredSize,
		"transferred_bytes": tr.TransferredBytes,
		"max_chunk_bytes":   mcpTransferChunkBytes,
		"supports_range":    tr.Direction == transferDirDownload,
		"created_at":        tr.CreatedAt.UTC().Format(time.RFC3339),
		"expires_at":        tr.effectiveExpiryLocked().UTC().Format(time.RFC3339),
	}
	if tr.ActualSHA256 != "" {
		out["sha256"] = tr.ActualSHA256
	}
	if tr.Error != "" {
		out["error"] = tr.Error
	}
	if !tr.FinishedAt.IsZero() {
		out["finished_at"] = tr.FinishedAt.UTC().Format(time.RFC3339)
	}
	return out
}

func (tr *mcpTransfer) effectiveExpiryLocked() time.Time {
	if tr.ActivatedAt.IsZero() {
		return minTime(tr.LeaseExpiresAt, tr.ActivateExpiresAt)
	}
	return minTime(tr.LeaseExpiresAt, tr.LastActivity.Add(mcpTransferIdleTTL))
}

func (tr *mcpTransfer) recordServedRangeLocked(start, end, size int64) {
	if size == 0 || (start == 0 && end >= size) {
		tr.ClientServed = true
		return
	}
	if tr.ClientServed || tr.ServedOverflow || start < 0 || end <= start {
		return
	}
	if end > size {
		end = size
	}
	tr.ServedIntervals = append(tr.ServedIntervals, byteInterval{Start: start, End: end})
	sort.Slice(tr.ServedIntervals, func(i, j int) bool {
		if tr.ServedIntervals[i].Start == tr.ServedIntervals[j].Start {
			return tr.ServedIntervals[i].End < tr.ServedIntervals[j].End
		}
		return tr.ServedIntervals[i].Start < tr.ServedIntervals[j].Start
	})
	merged := tr.ServedIntervals[:0]
	for _, iv := range tr.ServedIntervals {
		if len(merged) == 0 || iv.Start > merged[len(merged)-1].End {
			merged = append(merged, iv)
			continue
		}
		if iv.End > merged[len(merged)-1].End {
			merged[len(merged)-1].End = iv.End
		}
	}
	tr.ServedIntervals = merged
	if len(tr.ServedIntervals) == 1 && tr.ServedIntervals[0].Start == 0 && tr.ServedIntervals[0].End >= size {
		tr.ClientServed = true
		tr.ServedIntervals = nil
		return
	}
	if len(tr.ServedIntervals) > mcpTransferMaxServedIntervals {
		tr.ServedOverflow = true
		tr.ServedIntervals = nil
	}
}

func (tr *mcpTransfer) auditSummaryLocked() string {
	durationMS := int64(0)
	if !tr.FinishedAt.IsZero() && !tr.CreatedAt.IsZero() {
		durationMS = tr.FinishedAt.Sub(tr.CreatedAt).Milliseconds()
	}
	summary := map[string]any{
		"transfer_id":       tr.ID,
		"lease_id":          tr.LeaseID,
		"agent_uuid":        tr.AgentUUID,
		"direction":         tr.Direction,
		"path":              tr.Path,
		"declared_bytes":    tr.DeclaredSize,
		"transferred_bytes": tr.TransferredBytes,
		"state":             tr.State,
		"duration_ms":       durationMS,
	}
	if tr.Error != "" {
		summary["error"] = tr.Error
	}
	if tr.ClientServed {
		summary["client_served"] = true
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		return `{"state":"` + tr.State + `"}`
	}
	return string(encoded)
}

func (tr *mcpTransfer) beginIO() bool {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.CleanupPending || transferStateIsTerminal(tr.State) {
		return false
	}
	tr.ActiveIO++
	return true
}

func (tr *mcpTransfer) endIO() {
	var removePath string
	var releaseQuota bool
	tr.mu.Lock()
	if tr.ActiveIO > 0 {
		tr.ActiveIO--
	}
	if tr.CleanupPending && tr.ActiveIO == 0 {
		if tr.TempPath != "" {
			removePath = tr.TempPath
			tr.TempPath = ""
		}
		releaseQuota = true
	}
	tr.mu.Unlock()
	if removePath != "" {
		_ = os.Remove(removePath)
	}
	if releaseQuota {
		releaseTransferReservation(tr)
	}
}

func effectiveTransferStorageCap(root string) int64 {
	capBytes := mcpTransferMaxCap
	if capBytes <= 0 {
		capBytes = mcpTransferMaxReservedBytes
	}
	if avail, ok := availableDiskBytes(root); ok {
		dynamicCap := avail / mcpTransferDiskFractionDenom
		if dynamicCap < capBytes {
			capBytes = dynamicCap
		}
	}
	if capBytes < 0 {
		return 0
	}
	return capBytes
}

// Completed downloads stay available for Range retries. Their files still
// count against the disk quota until cleanup.
func (tr *mcpTransfer) occupiesTransferSlot() bool {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return !transferStateIsTerminal(tr.State) && !tr.ClientServed
}

func checkTransferQuotas(leaseID string, reserveBytes int64) error {
	root := mcpTransferRootFunc()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return errTool("failed to initialize temporary transfer storage")
	}
	capBytes := effectiveTransferStorageCap(root)

	mcpTransfersMu.Lock()
	defer mcpTransfersMu.Unlock()

	leaseActive := 0
	for _, tr := range mcpTransfers {
		if tr.LeaseID != leaseID {
			continue
		}
		if tr.occupiesTransferSlot() {
			leaseActive++
		}
	}
	if leaseActive >= mcpTransferMaxPerLease {
		return errTool("too many concurrent file transfers for this authorization")
	}
	if reserveBytes > 0 && reserveBytes > capBytes-mcpTransferTotal {
		return errTool("temporary file transfer storage quota exceeded")
	}
	return nil
}

func registerTransfer(tr *mcpTransfer) error {
	root := mcpTransferRootFunc()
	capBytes := effectiveTransferStorageCap(root)

	mcpTransfersMu.Lock()
	defer mcpTransfersMu.Unlock()

	leaseActive := 0
	for _, existing := range mcpTransfers {
		if existing.LeaseID == tr.LeaseID && existing.occupiesTransferSlot() {
			leaseActive++
		}
	}
	if leaseActive >= mcpTransferMaxPerLease {
		return errTool("too many concurrent file transfers for this authorization")
	}
	if tr.ReservedBytes > 0 && tr.ReservedBytes > capBytes-mcpTransferTotal {
		return errTool("temporary file transfer storage quota exceeded")
	}
	mcpTransferTotal += tr.ReservedBytes
	mcpTransfers[tr.ID] = tr
	return nil
}

func reserveAdditionalTransferBytes(tr *mcpTransfer, totalSize int64) error {
	if totalSize < 0 || totalSize > mcpTransferMaxFileBytes {
		return errTool("file exceeds the 2 GiB transfer limit")
	}
	root := mcpTransferRootFunc()
	capBytes := effectiveTransferStorageCap(root)

	mcpTransfersMu.Lock()
	defer mcpTransfersMu.Unlock()

	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.CleanupPending || transferStateIsTerminal(tr.State) {
		return errTool("transfer is no longer active")
	}
	delta := totalSize - tr.ReservedBytes
	if delta > 0 {
		if delta > capBytes-mcpTransferTotal {
			return errTool("temporary file transfer storage quota exceeded")
		}
		mcpTransferTotal += delta
		tr.ReservedBytes = totalSize
	}
	tr.DeclaredSize = totalSize
	return nil
}

func releaseTransferReservation(tr *mcpTransfer) {
	mcpTransfersMu.Lock()
	tr.mu.Lock()
	if tr.ReservedBytes > 0 {
		mcpTransferTotal -= tr.ReservedBytes
		if mcpTransferTotal < 0 {
			mcpTransferTotal = 0
		}
		tr.ReservedBytes = 0
	}
	tr.mu.Unlock()
	mcpTransfersMu.Unlock()
}

func lookupTransfer(transferID string) *mcpTransfer {
	mcpTransfersMu.Lock()
	tr := mcpTransfers[transferID]
	mcpTransfersMu.Unlock()
	return tr
}

func lookupTransferForLease(leaseID, transferID string) *mcpTransfer {
	tr := lookupTransfer(transferID)
	if tr == nil || tr.LeaseID != leaseID {
		return nil
	}
	return tr
}

func findTransferByOperationID(leaseID, opID string) *mcpTransfer {
	mcpTransfersMu.Lock()
	defer mcpTransfersMu.Unlock()
	for _, tr := range mcpTransfers {
		if tr.LeaseID == leaseID && tr.OperationID == opID {
			return tr
		}
	}
	return nil
}

func terminateTransfer(tr *mcpTransfer, finalState, errMsg, opState string) {
	terminateTransferWithIO(tr, finalState, errMsg, opState, false, "")
}

func terminateTransferLockedIO(tr *mcpTransfer, finalState, errMsg, opState string) {
	terminateTransferWithIO(tr, finalState, errMsg, opState, true, "")
}

// terminateTransferWithIO atomically transitions tr to a terminal state,
// immediately cancels active I/O contexts, serializes V2 event queue removal
// with tr.ioMu (preventing dispatch-after-cancel races), and releases storage
// reservation only once the temporary file has actually been removed.
// It returns true iff this call won the terminal state transition.
func terminateTransferWithIO(tr *mcpTransfer, finalState, errMsg, opState string, ioLocked bool, completedSHA string) bool {
	if tr == nil {
		return false
	}
	now := mcpTransferNowFunc()
	var removePath string
	var releaseQuota bool
	var summary string
	var opID string
	var agentUUID string
	var exitCode int

	tr.mu.Lock()
	if tr.CleanupPending || transferStateIsTerminal(tr.State) {
		tr.mu.Unlock()
		return false
	}
	if finalState == transferStateCompleted {
		if completedSHA != "" {
			tr.ActualSHA256 = completedSHA
		}
		tr.CompletedTicketHash = tr.AgentTicketHash
	} else {
		tr.CompletedTicketHash = ""
	}
	tr.State = finalState
	tr.Error = strings.TrimSpace(errMsg)
	tr.FinishedAt = now
	tr.CapabilityHash = ""
	tr.AgentTicketHash = ""
	tr.CleanupPending = true
	if tr.ActiveIO == 0 {
		if tr.TempPath != "" {
			removePath = tr.TempPath
			tr.TempPath = ""
		}
		releaseQuota = true
	}
	cancel := tr.cancel
	opID = tr.OperationID
	agentUUID = tr.AgentUUID
	summary = tr.auditSummaryLocked()
	if finalState != transferStateCompleted {
		exitCode = -1
	}
	tr.mu.Unlock()

	// Cancel context first so any in-flight io.CopyBuffer inside ioMu unblocks immediately.
	if cancel != nil {
		cancel()
	}

	// Remove queued V2 transfer events serialized with ioMu so an in-flight
	// dispatch cannot re-enqueue after removal.
	if !ioLocked {
		tr.ioMu.Lock()
		agent_runtime.RemoveV2EventsByTaskID(agentUUID, opID)
		tr.ioMu.Unlock()
	} else {
		agent_runtime.RemoveV2EventsByTaskID(agentUUID, opID)
	}

	if removePath != "" {
		_ = os.Remove(removePath)
	}
	if releaseQuota {
		releaseTransferReservation(tr)
	}
	if opID != "" {
		updateTransferOperationTerminal(opID, opState, exitCode, summary, now)
	}
	return true
}

func updateTransferOperationTerminal(opID, state string, exitCode int, summary string, now time.Time) {
	if opID == "" {
		return
	}
	if state == "" {
		state = opFailed
	}
	_ = database().Model(&models.MCPOperation{}).
		Where("id = ? AND finished_at IS NULL", opID).
		Updates(map[string]any{
			"state":       state,
			"exit_code":   exitCode,
			"output":      summary,
			"finished_at": now,
		}).Error
	signalOperation(opID)
}

func cancelLeaseTransfers(leaseID string, revoke bool) {
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return
	}
	mcpTransfersMu.Lock()
	var targets []*mcpTransfer
	for _, tr := range mcpTransfers {
		if tr.LeaseID == leaseID {
			targets = append(targets, tr)
		}
	}
	mcpTransfersMu.Unlock()

	finalState := transferStateCancelled
	errMsg := "authorization updated"
	opState := opCancelled
	if revoke {
		finalState = transferStateRevoked
		errMsg = "authorization revoked"
	}
	for _, tr := range targets {
		if !tr.isTerminal() {
			terminateTransfer(tr, finalState, errMsg, opState)
		}
	}
}

func cancelAllTransfers(finalState, errMsg string) {
	mcpTransfersMu.Lock()
	targets := make([]*mcpTransfer, 0, len(mcpTransfers))
	for _, tr := range mcpTransfers {
		targets = append(targets, tr)
	}
	mcpTransfersMu.Unlock()

	for _, tr := range targets {
		if !tr.isTerminal() {
			terminateTransfer(tr, finalState, errMsg, opCancelled)
		}
	}
}

func pruneExpiredTransfers(now time.Time) {
	mcpTransfersMu.Lock()
	all := make([]*mcpTransfer, 0, len(mcpTransfers))
	for _, tr := range mcpTransfers {
		all = append(all, tr)
	}
	mcpTransfersMu.Unlock()

	var dropIDs []string
	for _, tr := range all {
		tr.mu.Lock()
		terminal := transferStateIsTerminal(tr.State)
		finishedAt := tr.FinishedAt
		expiry := tr.effectiveExpiryLocked()
		readyServedDownload := tr.Direction == transferDirDownload && tr.State == transferStateReady && tr.ClientServed
		tr.mu.Unlock()

		if terminal {
			if !finishedAt.IsZero() && now.Sub(finishedAt) > mcpTransferCompletedRetention {
				dropIDs = append(dropIDs, tr.ID)
			}
			continue
		}
		if !expiry.After(now) {
			agent_runtime.DispatchV2Event(tr.AgentUUID, v2.MethodAgentMCPCancel, v2.MCPCancelParams{
				OperationID: tr.OperationID,
				LeaseID:     tr.LeaseID,
			})
			if readyServedDownload {
				terminateTransfer(tr, transferStateCompleted, "", opSucceeded)
			} else {
				terminateTransfer(tr, transferStateExpired, "transfer expired", opExpired)
			}
		}
	}
	if len(dropIDs) > 0 {
		mcpTransfersMu.Lock()
		for _, id := range dropIDs {
			delete(mcpTransfers, id)
		}
		mcpTransfersMu.Unlock()
	}
}

// --- Client <-> Lite HTTP Data Plane ---

func extractClientTransferToken(c *gin.Context, allowQuery bool) string {
	auth := strings.TrimSpace(c.GetHeader("Authorization"))
	if len(auth) > len("Transfer ") && strings.EqualFold(auth[:len("Transfer ")], "Transfer ") {
		return strings.TrimSpace(auth[len("Transfer "):])
	}
	if allowQuery {
		return strings.TrimSpace(c.Query("token"))
	}
	return ""
}

func authenticateClientTransfer(c *gin.Context, transferID string, allowQuery bool) (*mcpTransfer, bool) {
	setTransferSecurityHeaders(c)
	if abortIfMCPDisabled(c) {
		return nil, false
	}
	if !requireAllowedMCPOrigin(c) {
		return nil, false
	}
	applyTransferCORS(c)
	if !isRemoteMgmtEnabled() {
		c.JSON(http.StatusForbidden, gin.H{"error": ErrRemoteDisabled.Error()})
		return nil, false
	}
	tr := lookupTransfer(transferID)
	if tr == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "transfer not found"})
		return nil, false
	}
	now := mcpTransferNowFunc()
	tr.mu.Lock()
	terminal := transferStateIsTerminal(tr.State) || tr.CleanupPending
	expiry := tr.effectiveExpiryLocked()
	expectedHash := tr.CapabilityHash
	canQuery := allowQuery && tr.AllowURLToken && tr.Direction == transferDirDownload
	leaseID := tr.LeaseID
	agentUUID := tr.AgentUUID
	tr.mu.Unlock()

	if terminal {
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
		return nil, false
	}
	if !expiry.After(now) {
		terminateTransfer(tr, transferStateExpired, "transfer expired", opExpired)
		c.JSON(http.StatusGone, gin.H{"error": "transfer expired"})
		return nil, false
	}
	token := extractClientTransferToken(c, canQuery)
	if token == "" || expectedHash == "" || subtle.ConstantTimeCompare([]byte(hashToken(token)), []byte(expectedHash)) != 1 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid transfer token"})
		return nil, false
	}
	lease, err := loadLiveLease(leaseID, now)
	if err != nil || !leaseContainsNode(lease, agentUUID) {
		terminateTransfer(tr, transferStateRevoked, "authorization is no longer active", opCancelled)
		c.JSON(http.StatusForbidden, gin.H{"error": ErrLeaseInactive.Error()})
		return nil, false
	}
	return tr, true
}

func handleClientTransferUploadChunk(c *gin.Context, transferID string) {
	tr, ok := authenticateClientTransfer(c, transferID, false)
	if !ok {
		return
	}
	if !tr.beginIO() {
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
		return
	}
	defer tr.endIO()

	tr.ioMu.Lock()
	defer tr.ioMu.Unlock()

	tr.mu.Lock()
	if tr.CleanupPending || transferStateIsTerminal(tr.State) {
		tr.mu.Unlock()
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
		return
	}
	direction := tr.Direction
	state := tr.State
	declaredSize := tr.DeclaredSize
	currentOffset := tr.TransferredBytes
	lastStart := tr.LastChunkStart
	hasLast := tr.HasLastChunk
	tempPath := tr.TempPath
	tr.mu.Unlock()

	if direction != transferDirUpload {
		c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "transfer is not an upload"})
		return
	}
	if state != transferStateAwaitingClient && state != transferStateUploading {
		c.JSON(http.StatusConflict, gin.H{"error": "upload is not accepting chunks", "state": state})
		return
	}
	start, end, total, err := parseContentRange(c.GetHeader("Content-Range"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if total != declaredSize {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Content-Range total does not match declared file size"})
		return
	}
	chunkLen := end - start + 1
	if chunkLen <= 0 || chunkLen > mcpTransferChunkBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "chunk exceeds 5 MiB limit"})
		return
	}
	if start != currentOffset {
		if hasLast && start == lastStart && end+1 == currentOffset {
			matched, cmpErr := compareChunkWithFile(c, tempPath, start, chunkLen, tr.ctx)
			if cmpErr != nil {
				if errors.Is(cmpErr, context.Canceled) {
					c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
					return
				}
				c.JSON(http.StatusBadRequest, gin.H{"error": cmpErr.Error()})
				return
			}
			if !matched {
				c.Header("Upload-Offset", strconv.FormatInt(currentOffset, 10))
				c.JSON(http.StatusConflict, gin.H{"error": "idempotent retry payload mismatch", "upload_offset": currentOffset})
				return
			}
			now := mcpTransferNowFunc()
			tr.mu.Lock()
			if tr.CleanupPending || transferStateIsTerminal(tr.State) {
				tr.mu.Unlock()
				c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
				return
			}
			tr.LastActivity = now
			curState := tr.State
			tr.mu.Unlock()
			c.Header("Upload-Offset", strconv.FormatInt(currentOffset, 10))
			c.JSON(http.StatusOK, gin.H{"transfer_id": tr.ID, "upload_offset": currentOffset, "state": curState})
			return
		}
		c.Header("Upload-Offset", strconv.FormatInt(currentOffset, 10))
		c.JSON(http.StatusConflict, gin.H{"error": "chunks must be uploaded sequentially", "upload_offset": currentOffset})
		return
	}

	written, statusCode, writeErr := writeChunkToTempFile(c, tempPath, start, chunkLen, tr.ctx)
	if writeErr != nil {
		c.JSON(statusCode, gin.H{"error": writeErr.Error()})
		return
	}
	nextOffset := start + written
	now := mcpTransferNowFunc()
	tr.mu.Lock()
	if tr.CleanupPending || transferStateIsTerminal(tr.State) ||
		(tr.State != transferStateAwaitingClient && tr.State != transferStateUploading) ||
		tr.TransferredBytes != start {
		tr.mu.Unlock()
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
		return
	}
	if tr.ActivatedAt.IsZero() {
		tr.ActivatedAt = now
	}
	tr.LastActivity = now
	tr.LastChunkStart = start
	tr.HasLastChunk = true
	tr.TransferredBytes = nextOffset
	tr.State = transferStateUploading
	tr.mu.Unlock()

	c.Header("Upload-Offset", strconv.FormatInt(nextOffset, 10))
	c.JSON(http.StatusOK, gin.H{
		"transfer_id":   tr.ID,
		"upload_offset": nextOffset,
		"state":         transferStateUploading,
	})
}

func handleClientTransferUploadComplete(c *gin.Context, transferID string) {
	tr, ok := authenticateClientTransfer(c, transferID, false)
	if !ok {
		return
	}
	if !tr.beginIO() {
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
		return
	}
	defer tr.endIO()

	// Phase 1 (under tr.ioMu): validate state, size, and optional SHA-256 digest.
	// Release tr.ioMu BEFORE calling loadLiveLease or GuardRemoteDelivery to obey
	// remoteDeliveryMu -> tr.ioMu -> tr.mu and prevent self-deadlock on synchronous revoke.
	tr.ioMu.Lock()
	tr.mu.Lock()
	if tr.CleanupPending || transferStateIsTerminal(tr.State) {
		tr.mu.Unlock()
		tr.ioMu.Unlock()
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
		return
	}
	direction := tr.Direction
	state := tr.State
	declaredSize := tr.DeclaredSize
	transferred := tr.TransferredBytes
	expectedSHA := tr.ExpectedSHA256
	tempPath := tr.TempPath
	leaseID := tr.LeaseID
	agentUUID := tr.AgentUUID
	opID := tr.OperationID
	remotePath := tr.Path
	overwrite := tr.Overwrite
	tr.mu.Unlock()

	if direction != transferDirUpload {
		tr.ioMu.Unlock()
		c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "transfer is not an upload"})
		return
	}
	if state == transferStateAwaitingAgent || state == transferStateDelivering {
		tr.ioMu.Unlock()
		c.JSON(http.StatusAccepted, tr.statusPayload())
		return
	}
	if state != transferStateAwaitingClient && state != transferStateUploading {
		tr.ioMu.Unlock()
		c.JSON(http.StatusConflict, gin.H{"error": "upload cannot be completed in current state", "state": state})
		return
	}
	if transferred != declaredSize {
		tr.ioMu.Unlock()
		c.Header("Upload-Offset", strconv.FormatInt(transferred, 10))
		c.JSON(http.StatusConflict, gin.H{
			"error":          "upload is incomplete",
			"upload_offset":  transferred,
			"declared_bytes": declaredSize,
		})
		return
	}
	var actualSHA string
	if expectedSHA != "" {
		sum, err := hashFileSHA256(tempPath)
		if err != nil {
			terminateTransferLockedIO(tr, transferStateFailed, "failed to verify upload digest", opFailed)
			tr.ioMu.Unlock()
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to verify upload digest"})
			return
		}
		if !strings.EqualFold(sum, expectedSHA) {
			terminateTransferLockedIO(tr, transferStateFailed, "sha256 mismatch", opFailed)
			tr.ioMu.Unlock()
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "uploaded file sha256 mismatch"})
			return
		}
		actualSHA = sum
	}
	tr.ioMu.Unlock()

	// Phase 2 (no tr.ioMu held): re-validate live lease and dispatch inside
	// GuardRemoteDelivery (remoteDeliveryMu -> tr.ioMu -> tr.mu).
	now := mcpTransferNowFunc()
	lease, err := loadLiveLease(leaseID, now)
	if err != nil || !leaseContainsNode(lease, agentUUID) {
		if !tr.isTerminal() {
			terminateTransfer(tr, transferStateRevoked, "authorization is no longer active", opCancelled)
		}
		c.JSON(http.StatusForbidden, gin.H{"error": ErrLeaseInactive.Error()})
		return
	}
	agentTicket, agentTicketHash, err := newOpaqueToken(tokenPrefixAgentTransfer)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to issue agent transfer ticket"})
		return
	}

	agentDeadline := minTime(lease.ExpiresAt, now.Add(mcpTransferActivateTTL))
	params := v2.MCPTransferParams{
		TaskID:                 opID,
		TransferID:             tr.ID,
		LeaseID:                lease.ID,
		OperationID:            opID,
		Direction:              transferDirUpload,
		Path:                   remotePath,
		Size:                   declaredSize,
		Overwrite:              overwrite,
		ExpectedSHA256:         expectedSHA,
		ChunkBytes:             mcpTransferChunkBytes,
		AgentTicket:            agentTicket,
		ExpiresAt:              lease.ExpiresAt,
		OperationDeadline:      agentDeadline,
		ExecutionLeaseDeadline: minTime(agentDeadline, lease.ExpiresAt, now.Add(executionLeaseWindow)),
	}

	var alreadySubmitted bool
	dispatched := dispatchMCPTransferFn(agentUUID, params, func(enqueue func() bool) bool {
		tr.ioMu.Lock()
		defer tr.ioMu.Unlock()
		tr.mu.Lock()
		if tr.CleanupPending || transferStateIsTerminal(tr.State) {
			tr.mu.Unlock()
			return false
		}
		if tr.State == transferStateAwaitingAgent || tr.State == transferStateDelivering {
			alreadySubmitted = true
			tr.mu.Unlock()
			return false
		}
		if (tr.State != transferStateAwaitingClient && tr.State != transferStateUploading) ||
			tr.TransferredBytes != tr.DeclaredSize {
			tr.mu.Unlock()
			return false
		}
		if tr.ActivatedAt.IsZero() {
			tr.ActivatedAt = now
		}
		tr.LastActivity = now
		tr.ActualSHA256 = actualSHA
		tr.AgentTicketHash = agentTicketHash
		tr.State = transferStateAwaitingAgent
		tr.mu.Unlock()

		if !enqueue() {
			terminateTransferLockedIO(tr, transferStateFailed, "the transfer request could not be delivered", opExpired)
			return false
		}
		return true
	})
	if alreadySubmitted {
		c.JSON(http.StatusAccepted, tr.statusPayload())
		return
	}
	if !dispatched {
		tr.mu.Lock()
		curState := tr.State
		tr.mu.Unlock()
		switch curState {
		case transferStateRevoked:
			c.JSON(http.StatusForbidden, gin.H{"error": ErrLeaseInactive.Error()})
			return
		case transferStateCancelled, transferStateExpired, transferStateCompleted:
			c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active", "state": curState})
			return
		case transferStateFailed:
			c.JSON(http.StatusBadGateway, gin.H{"error": "the transfer request could not be delivered"})
			return
		default:
			terminateTransfer(tr, transferStateFailed, "the transfer request could not be delivered", opExpired)
			c.JSON(http.StatusBadGateway, gin.H{"error": "the transfer request could not be delivered"})
			return
		}
	}
	c.JSON(http.StatusAccepted, tr.statusPayload())
}

func handleClientTransferDownload(c *gin.Context, transferID string) {
	tr, ok := authenticateClientTransfer(c, transferID, true)
	if !ok {
		return
	}
	if !tr.beginIO() {
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
		return
	}
	defer tr.endIO()

	tr.mu.Lock()
	if tr.CleanupPending || transferStateIsTerminal(tr.State) {
		tr.mu.Unlock()
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
		return
	}
	direction := tr.Direction
	state := tr.State
	size := tr.DeclaredSize
	tempPath := tr.TempPath
	remotePath := tr.Path
	tr.mu.Unlock()

	if direction != transferDirDownload {
		c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "transfer is not a download"})
		return
	}
	if state == transferStateCollecting {
		c.Header("Retry-After", "1")
		c.JSON(http.StatusConflict, gin.H{"error": "download is still being collected from agent", "state": state})
		return
	}
	if state != transferStateReady {
		c.JSON(http.StatusGone, gin.H{"error": "download is not available", "state": state})
		return
	}
	file, err := os.Open(tempPath)
	if err != nil {
		c.JSON(http.StatusGone, gin.H{"error": "temporary download file is unavailable"})
		return
	}
	defer file.Close()

	now := mcpTransferNowFunc()
	tr.mu.Lock()
	if tr.CleanupPending || transferStateIsTerminal(tr.State) || tr.State != transferStateReady {
		tr.mu.Unlock()
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
		return
	}
	if tr.ActivatedAt.IsZero() {
		tr.ActivatedAt = now
	}
	tr.LastActivity = now
	tr.mu.Unlock()

	c.Header("Accept-Ranges", "bytes")
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Disposition", `attachment; filename="`+safeDownloadFilename(remotePath)+`"`)

	rangeHeader := strings.TrimSpace(c.GetHeader("Range"))
	var start, length int64
	statusCode := http.StatusOK
	if rangeHeader == "" {
		start = 0
		length = size
	} else {
		var end int64
		var rangeErr error
		start, end, rangeErr = parseSingleHTTPRange(rangeHeader, size)
		if rangeErr != nil {
			c.Header("Content-Range", fmt.Sprintf("bytes */%d", size))
			c.AbortWithStatus(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		length = end - start + 1
		statusCode = http.StatusPartialContent
		c.Header("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	}
	c.Header("Content-Length", strconv.FormatInt(length, 10))
	c.Status(statusCode)
	if length == 0 {
		tr.finishDownloadRange(0, 0, size)
		return
	}

	reader := &contextReader{ctx: tr.ctx, req: c.Request.Context(), r: io.NewSectionReader(file, start, length)}
	dst := &downloadProgressWriter{Writer: c.Writer, transfer: tr, lastUpdate: now}
	written, copyErr := io.CopyBuffer(dst, reader, make([]byte, mcpTransferCopyBufBytes))
	if copyErr == nil && written == length {
		tr.finishDownloadRange(start, start+written, size)
	}
}

// A single GET can outlast the idle timeout. Only successful writes extend it.
type downloadProgressWriter struct {
	io.Writer
	transfer   *mcpTransfer
	lastUpdate time.Time
}

func (w *downloadProgressWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if n > 0 {
		now := mcpTransferNowFunc()
		if now.Sub(w.lastUpdate) >= 5*time.Second {
			w.lastUpdate = now
			tr := w.transfer
			tr.mu.Lock()
			if tr.State == transferStateReady && now.After(tr.LastActivity) {
				tr.LastActivity = now
			}
			tr.mu.Unlock()
		}
	}
	return n, err
}

func (tr *mcpTransfer) finishDownloadRange(start, end, size int64) {
	tr.mu.Lock()
	if tr.State != transferStateReady {
		tr.mu.Unlock()
		return
	}
	now := mcpTransferNowFunc()
	tr.LastActivity = now
	wasServed := tr.ClientServed
	tr.recordServedRangeLocked(start, end, size)
	if wasServed || !tr.ClientServed {
		tr.mu.Unlock()
		return
	}
	summary := tr.auditSummaryLocked()
	tr.mu.Unlock()
	updateTransferOperationTerminal(tr.OperationID, opSucceeded, 0, summary, now)
}

// --- Agent <-> Lite HTTP Data Plane ---

func authenticateAgentTransfer(c *gin.Context) (*mcpTransfer, bool) {
	tr, _, ok := authenticateAgentTransferWithReplay(c, false)
	return tr, ok
}

func isAgentCompleteReplayState(direction, state string) bool {
	if direction == transferDirUpload {
		return state == transferStateCompleted
	}
	if direction == transferDirDownload {
		return state == transferStateReady || state == transferStateCompleted
	}
	return false
}

func authenticateAgentTransferWithReplay(c *gin.Context, allowCompleteReplay bool) (*mcpTransfer, bool, bool) {
	setTransferSecurityHeaders(c)
	if !isMCPEnabled() || !isRemoteMgmtEnabled() {
		c.JSON(http.StatusForbidden, gin.H{"error": ErrMCPDisabled.Error()})
		return nil, false, false
	}
	transferID := strings.TrimSpace(c.Param("transfer_id"))
	if !validTransferID(transferID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "transfer not found"})
		return nil, false, false
	}
	clientUUID := strings.TrimSpace(c.GetString("client_uuid"))
	if clientUUID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "agent authentication required"})
		return nil, false, false
	}
	tr := lookupTransfer(transferID)
	if tr == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "transfer not found"})
		return nil, false, false
	}
	now := mcpTransferNowFunc()
	tr.mu.Lock()
	curState := tr.State
	direction := tr.Direction
	terminal := transferStateIsTerminal(curState) || tr.CleanupPending
	expiry := tr.effectiveExpiryLocked()
	expectedTicketHash := tr.AgentTicketHash
	completedTicketHash := tr.CompletedTicketHash
	expectedAgentUUID := tr.AgentUUID
	leaseID := tr.LeaseID
	tr.mu.Unlock()

	ticket := strings.TrimSpace(c.GetHeader("X-Lite-Transfer-Ticket"))
	if allowCompleteReplay && isAgentCompleteReplayState(direction, curState) && completedTicketHash != "" {
		if expectedAgentUUID != clientUUID {
			c.JSON(http.StatusForbidden, gin.H{"error": "transfer does not belong to this agent"})
			return nil, false, false
		}
		if ticket == "" || subtle.ConstantTimeCompare([]byte(hashToken(ticket)), []byte(completedTicketHash)) != 1 {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid agent transfer ticket"})
			return nil, false, false
		}
		if curState == transferStateReady {
			if !expiry.After(now) {
				terminateTransfer(tr, transferStateExpired, "transfer expired", opExpired)
				c.JSON(http.StatusGone, gin.H{"error": "transfer expired", "state": transferStateExpired})
				return nil, false, false
			}
			lease, err := loadLiveLease(leaseID, now)
			if err != nil || !leaseContainsNode(lease, clientUUID) {
				terminateTransfer(tr, transferStateRevoked, "authorization is no longer active", opCancelled)
				c.JSON(http.StatusForbidden, gin.H{"error": ErrLeaseInactive.Error()})
				return nil, false, false
			}
		}
		return tr, true, true
	}

	if terminal {
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active", "state": curState})
		return nil, false, false
	}
	if !expiry.After(now) {
		terminateTransfer(tr, transferStateExpired, "transfer expired", opExpired)
		c.JSON(http.StatusGone, gin.H{"error": "transfer expired", "state": transferStateExpired})
		return nil, false, false
	}
	if expectedAgentUUID != clientUUID {
		c.JSON(http.StatusForbidden, gin.H{"error": "transfer does not belong to this agent"})
		return nil, false, false
	}
	if ticket == "" || expectedTicketHash == "" || subtle.ConstantTimeCompare([]byte(hashToken(ticket)), []byte(expectedTicketHash)) != 1 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid agent transfer ticket"})
		return nil, false, false
	}
	lease, err := loadLiveLease(leaseID, now)
	if err != nil || !leaseContainsNode(lease, clientUUID) {
		terminateTransfer(tr, transferStateRevoked, "authorization is no longer active", opCancelled)
		c.JSON(http.StatusForbidden, gin.H{"error": ErrLeaseInactive.Error()})
		return nil, false, false
	}
	return tr, false, true
}

func handleAgentTransferGetChunk(c *gin.Context) {
	tr, ok := authenticateAgentTransfer(c)
	if !ok {
		return
	}
	if !tr.beginIO() {
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
		return
	}
	defer tr.endIO()

	tr.mu.Lock()
	if tr.CleanupPending || transferStateIsTerminal(tr.State) {
		tr.mu.Unlock()
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
		return
	}
	direction := tr.Direction
	state := tr.State
	size := tr.DeclaredSize
	tempPath := tr.TempPath
	tr.mu.Unlock()

	if direction != transferDirUpload {
		c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "transfer is not an upload"})
		return
	}
	if state != transferStateAwaitingAgent && state != transferStateDelivering {
		c.JSON(http.StatusConflict, gin.H{"error": "upload is not ready for agent fetch", "state": state})
		return
	}
	offset, err := parseNonNegativeQueryInt64(c.Query("offset"), 0)
	if err != nil || offset > size {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid offset"})
		return
	}
	length, err := parseNonNegativeQueryInt64(c.Query("length"), mcpTransferChunkBytes)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid length"})
		return
	}
	if length <= 0 || length > mcpTransferChunkBytes {
		length = mcpTransferChunkBytes
	}
	remaining := size - offset
	if length > remaining {
		length = remaining
	}

	file, err := os.Open(tempPath)
	if err != nil {
		c.JSON(http.StatusGone, gin.H{"error": "temporary upload file is unavailable"})
		return
	}
	defer file.Close()

	now := mcpTransferNowFunc()
	tr.mu.Lock()
	if tr.CleanupPending || transferStateIsTerminal(tr.State) ||
		(tr.State != transferStateAwaitingAgent && tr.State != transferStateDelivering) {
		tr.mu.Unlock()
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
		return
	}
	if tr.ActivatedAt.IsZero() {
		tr.ActivatedAt = now
	}
	tr.LastActivity = now
	tr.State = transferStateDelivering
	tr.mu.Unlock()

	eof := offset+length >= size
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Length", strconv.FormatInt(length, 10))
	c.Header("X-Lite-Transfer-Size", strconv.FormatInt(size, 10))
	c.Header("X-Lite-Transfer-Offset", strconv.FormatInt(offset, 10))
	c.Header("X-Lite-Transfer-EOF", strconv.FormatBool(eof))
	c.Status(http.StatusOK)
	if length == 0 {
		return
	}

	section := io.NewSectionReader(file, offset, length)
	reader := &contextReader{
		ctx: tr.ctx,
		req: c.Request.Context(),
		r:   section,
	}
	buf := make([]byte, mcpTransferCopyBufBytes)
	_, _ = io.CopyBuffer(c.Writer, reader, buf)
	tr.mu.Lock()
	if !tr.CleanupPending && !transferStateIsTerminal(tr.State) {
		tr.LastActivity = mcpTransferNowFunc()
	}
	tr.mu.Unlock()
}

func handleAgentTransferPostChunk(c *gin.Context) {
	tr, ok := authenticateAgentTransfer(c)
	if !ok {
		return
	}
	if !tr.beginIO() {
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
		return
	}
	defer tr.endIO()

	tr.ioMu.Lock()
	defer tr.ioMu.Unlock()

	tr.mu.Lock()
	if tr.CleanupPending || transferStateIsTerminal(tr.State) {
		tr.mu.Unlock()
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
		return
	}
	direction := tr.Direction
	state := tr.State
	declaredSize := tr.DeclaredSize
	currentOffset := tr.TransferredBytes
	lastStart := tr.LastChunkStart
	hasLast := tr.HasLastChunk
	tempPath := tr.TempPath
	tr.mu.Unlock()

	if direction != transferDirDownload {
		c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "transfer is not a download"})
		return
	}
	if state != transferStateCollecting {
		c.JSON(http.StatusConflict, gin.H{"error": "download is not collecting chunks", "state": state})
		return
	}
	start, end, total, err := parseContentRange(c.GetHeader("Content-Range"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	chunkLen := end - start + 1
	if chunkLen <= 0 || chunkLen > mcpTransferChunkBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "chunk exceeds 5 MiB limit"})
		return
	}
	if declaredSize == 0 && !hasLast && currentOffset == 0 {
		if err := reserveAdditionalTransferBytes(tr, total); err != nil {
			status := http.StatusInsufficientStorage
			if strings.Contains(err.Error(), "2 GiB") {
				status = http.StatusRequestEntityTooLarge
			} else if strings.Contains(err.Error(), "no longer active") {
				status = http.StatusGone
			}
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}
		declaredSize = total
	} else if total != declaredSize {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Content-Range total mismatch"})
		return
	}
	if start != currentOffset {
		if hasLast && start == lastStart && end+1 == currentOffset {
			matched, cmpErr := compareChunkWithFile(c, tempPath, start, chunkLen, tr.ctx)
			if cmpErr != nil {
				if errors.Is(cmpErr, context.Canceled) {
					c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
					return
				}
				c.JSON(http.StatusBadRequest, gin.H{"error": cmpErr.Error()})
				return
			}
			if !matched {
				c.Header("Upload-Offset", strconv.FormatInt(currentOffset, 10))
				c.JSON(http.StatusConflict, gin.H{"error": "idempotent retry payload mismatch", "upload_offset": currentOffset})
				return
			}
			tr.mu.Lock()
			if tr.CleanupPending || transferStateIsTerminal(tr.State) {
				tr.mu.Unlock()
				c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
				return
			}
			tr.LastActivity = mcpTransferNowFunc()
			curState := tr.State
			tr.mu.Unlock()
			c.Header("Upload-Offset", strconv.FormatInt(currentOffset, 10))
			c.JSON(http.StatusOK, gin.H{"transfer_id": tr.ID, "upload_offset": currentOffset, "state": curState})
			return
		}
		c.Header("Upload-Offset", strconv.FormatInt(currentOffset, 10))
		c.JSON(http.StatusConflict, gin.H{"error": "chunks must be pushed sequentially", "upload_offset": currentOffset})
		return
	}

	written, statusCode, writeErr := writeChunkToTempFile(c, tempPath, start, chunkLen, tr.ctx)
	if writeErr != nil {
		c.JSON(statusCode, gin.H{"error": writeErr.Error()})
		return
	}
	nextOffset := start + written
	now := mcpTransferNowFunc()
	tr.mu.Lock()
	if tr.CleanupPending || transferStateIsTerminal(tr.State) ||
		tr.State != transferStateCollecting || tr.TransferredBytes != start {
		tr.mu.Unlock()
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active"})
		return
	}
	if tr.ActivatedAt.IsZero() {
		tr.ActivatedAt = now
	}
	tr.LastActivity = now
	tr.LastChunkStart = start
	tr.HasLastChunk = true
	tr.TransferredBytes = nextOffset
	tr.mu.Unlock()

	c.Header("Upload-Offset", strconv.FormatInt(nextOffset, 10))
	c.JSON(http.StatusOK, gin.H{
		"transfer_id":   tr.ID,
		"upload_offset": nextOffset,
		"state":         transferStateCollecting,
	})
}

func handleAgentTransferComplete(c *gin.Context) {
	tr, replay, ok := authenticateAgentTransferWithReplay(c, true)
	if !ok {
		return
	}

	var body struct {
		Size   *int64 `json:"size,omitempty"`
		SHA256 string `json:"sha256,omitempty"`
	}
	if c.Request.Body != nil {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<10)
		raw, err := io.ReadAll(c.Request.Body)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid completion body"})
			return
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid completion JSON"})
				return
			}
		}
	}
	sha := strings.ToLower(strings.TrimSpace(body.SHA256))
	if sha != "" && !validSHA256Hex(sha) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sha256"})
		return
	}

	replyCompletedReplay := func() bool {
		ticket := strings.TrimSpace(c.GetHeader("X-Lite-Transfer-Ticket"))
		tr.mu.Lock()
		canReplay := isAgentCompleteReplayState(tr.Direction, tr.State) &&
			tr.CompletedTicketHash != "" &&
			ticket != "" &&
			subtle.ConstantTimeCompare([]byte(hashToken(ticket)), []byte(tr.CompletedTicketHash)) == 1
		declaredSize := tr.DeclaredSize
		actualSHA := tr.ActualSHA256
		tr.mu.Unlock()
		if !canReplay {
			return false
		}
		if body.Size != nil && *body.Size != declaredSize {
			c.JSON(http.StatusConflict, gin.H{"error": "agent reported size mismatch"})
			return true
		}
		if sha != "" && actualSHA != "" && !strings.EqualFold(sha, actualSHA) {
			c.JSON(http.StatusConflict, gin.H{"error": "agent reported sha256 mismatch"})
			return true
		}
		c.JSON(http.StatusOK, tr.statusPayload())
		return true
	}

	if replay {
		if replyCompletedReplay() {
			return
		}
		tr.mu.Lock()
		curState := tr.State
		tr.mu.Unlock()
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active", "state": curState})
		return
	}
	if !tr.beginIO() {
		if replyCompletedReplay() {
			return
		}
		tr.mu.Lock()
		curState := tr.State
		tr.mu.Unlock()
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active", "state": curState})
		return
	}
	defer tr.endIO()

	tr.ioMu.Lock()
	defer tr.ioMu.Unlock()

	tr.mu.Lock()
	if tr.CleanupPending || transferStateIsTerminal(tr.State) {
		curState := tr.State
		tr.mu.Unlock()
		if replyCompletedReplay() {
			return
		}
		c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active", "state": curState})
		return
	}
	direction := tr.Direction
	state := tr.State
	declaredSize := tr.DeclaredSize
	transferred := tr.TransferredBytes
	expectedSHA := tr.ExpectedSHA256
	tr.mu.Unlock()

	if direction == transferDirUpload {
		if state != transferStateAwaitingAgent && state != transferStateDelivering {
			c.JSON(http.StatusConflict, gin.H{"error": "upload cannot be finalized in current state", "state": state})
			return
		}
		if body.Size != nil && *body.Size != declaredSize {
			terminateTransferLockedIO(tr, transferStateFailed, "agent reported size mismatch", opFailed)
			c.JSON(http.StatusConflict, gin.H{"error": "agent reported size mismatch"})
			return
		}
		if expectedSHA != "" && sha != "" && !strings.EqualFold(sha, expectedSHA) {
			terminateTransferLockedIO(tr, transferStateFailed, "agent reported sha256 mismatch", opFailed)
			c.JSON(http.StatusConflict, gin.H{"error": "agent reported sha256 mismatch"})
			return
		}
		if beforeUploadCompleteCommitFn != nil {
			beforeUploadCompleteCommitFn(tr.ID)
		}
		if !terminateTransferWithIO(tr, transferStateCompleted, "", opSucceeded, true, sha) {
			if replyCompletedReplay() {
				return
			}
			tr.mu.Lock()
			curState := tr.State
			tr.mu.Unlock()
			c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active", "state": curState})
			return
		}
		c.JSON(http.StatusOK, tr.statusPayload())
		return
	}

	if direction == transferDirDownload {
		if state == transferStateReady {
			if replyCompletedReplay() {
				return
			}
			c.JSON(http.StatusConflict, gin.H{"error": "download is not collecting", "state": state})
			return
		}
		if state != transferStateCollecting {
			c.JSON(http.StatusConflict, gin.H{"error": "download is not collecting", "state": state})
			return
		}
		if body.Size != nil {
			if *body.Size < 0 || *body.Size > mcpTransferMaxFileBytes {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid file size"})
				return
			}
			if *body.Size != transferred {
				c.JSON(http.StatusConflict, gin.H{"error": "collected byte count does not match declared size", "collected": transferred, "size": *body.Size})
				return
			}
			declaredSize = *body.Size
		} else if declaredSize != transferred {
			c.JSON(http.StatusConflict, gin.H{"error": "download is incomplete", "collected": transferred, "declared_bytes": declaredSize})
			return
		}
		now := mcpTransferNowFunc()
		tr.mu.Lock()
		if tr.CleanupPending || transferStateIsTerminal(tr.State) || tr.State != transferStateCollecting {
			curState := tr.State
			tr.mu.Unlock()
			c.JSON(http.StatusGone, gin.H{"error": "transfer is no longer active", "state": curState})
			return
		}
		tr.DeclaredSize = declaredSize
		tr.ActualSHA256 = sha
		tr.State = transferStateReady
		tr.CompletedTicketHash = tr.AgentTicketHash
		tr.AgentTicketHash = ""
		if tr.ActivatedAt.IsZero() {
			tr.ActivatedAt = now
		}
		tr.LastActivity = now
		summary := tr.auditSummaryLocked()
		opID := tr.OperationID
		agentUUID := tr.AgentUUID
		tr.mu.Unlock()

		agent_runtime.RemoveV2EventsByTaskID(agentUUID, opID)
		_ = database().Model(&models.MCPOperation{}).
			Where("id = ? AND finished_at IS NULL", opID).
			Updates(map[string]any{"output": summary}).Error

		c.JSON(http.StatusOK, tr.statusPayload())
		return
	}
	c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported transfer direction"})
}

func handleAgentTransferFail(c *gin.Context) {
	tr, ok := authenticateAgentTransfer(c)
	if !ok {
		return
	}
	var body struct {
		Error string `json:"error"`
	}
	if c.Request.Body != nil {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<10)
		if raw, err := io.ReadAll(c.Request.Body); err == nil && len(bytes.TrimSpace(raw)) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
	}
	reason := strings.TrimSpace(body.Error)
	if reason == "" {
		reason = "agent reported transfer failure"
	}
	if len(reason) > 512 {
		reason = reason[:512]
	}
	terminateTransfer(tr, transferStateFailed, reason, opFailed)
	c.JSON(http.StatusOK, tr.statusPayload())
}

// --- Helpers ---

func transferBaseURL(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	return instanceBase(c)
}

func createTransferTempFile(transferID string) (string, error) {
	root := mcpTransferRootFunc()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	filePath := filepath.Join(root, transferID+".part")
	file, err := os.OpenFile(filePath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(filePath)
		return "", err
	}
	return filePath, nil
}

func writeChunkToTempFile(c *gin.Context, tempPath string, offset, expectedLen int64, transferCtx context.Context) (int64, int, error) {
	file, err := os.OpenFile(tempPath, os.O_RDWR, 0o600)
	if err != nil {
		return 0, http.StatusGone, errors.New("temporary transfer file is unavailable")
	}
	defer file.Close()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return 0, http.StatusInternalServerError, errors.New("failed to seek temporary transfer file")
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, expectedLen+mcpTransferMaxChunkOverhead)
	reader := &contextReader{
		ctx: transferCtx,
		req: c.Request.Context(),
		r:   io.LimitReader(c.Request.Body, expectedLen+1),
	}
	buf := make([]byte, mcpTransferCopyBufBytes)
	written, err := io.CopyBuffer(file, reader, buf)
	if err != nil {
		_ = file.Truncate(offset)
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return 0, http.StatusRequestEntityTooLarge, errors.New("chunk body exceeds expected size")
		}
		if errors.Is(err, context.Canceled) {
			return 0, http.StatusGone, errors.New("transfer cancelled")
		}
		return 0, http.StatusBadRequest, errors.New("failed to read chunk body")
	}
	if written != expectedLen {
		_ = file.Truncate(offset)
		if written > expectedLen {
			return 0, http.StatusRequestEntityTooLarge, errors.New("chunk body exceeds Content-Range length")
		}
		return 0, http.StatusBadRequest, errors.New("chunk body shorter than Content-Range length")
	}
	return written, http.StatusOK, nil
}

func compareChunkWithFile(c *gin.Context, tempPath string, offset, expectedLen int64, transferCtx context.Context) (bool, error) {
	file, err := os.Open(tempPath)
	if err != nil {
		return false, errors.New("temporary transfer file is unavailable")
	}
	defer file.Close()
	existing := io.NewSectionReader(file, offset, expectedLen)
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, expectedLen+mcpTransferMaxChunkOverhead)
	incoming := &contextReader{
		ctx: transferCtx,
		req: c.Request.Context(),
		r:   io.LimitReader(c.Request.Body, expectedLen+1),
	}
	bufA := make([]byte, mcpTransferCopyBufBytes)
	bufB := make([]byte, mcpTransferCopyBufBytes)
	var compared int64
	for compared < expectedLen {
		want := int64(len(bufA))
		if remain := expectedLen - compared; remain < want {
			want = remain
		}
		nIn, errIn := io.ReadFull(incoming, bufA[:want])
		if errIn != nil && !errors.Is(errIn, io.EOF) && !errors.Is(errIn, io.ErrUnexpectedEOF) {
			if errors.Is(errIn, context.Canceled) {
				return false, context.Canceled
			}
			return false, errors.New("failed to read retry chunk body")
		}
		if int64(nIn) != want {
			return false, errors.New("retry chunk body shorter than Content-Range length")
		}
		if _, errEx := io.ReadFull(existing, bufB[:want]); errEx != nil {
			return false, errors.New("failed to verify existing chunk")
		}
		if !bytes.Equal(bufA[:want], bufB[:want]) {
			return false, nil
		}
		compared += want
	}
	var extra [1]byte
	if n, _ := incoming.Read(extra[:]); n > 0 {
		return false, errors.New("retry chunk body exceeds Content-Range length")
	}
	return true, nil
}

func hashFileSHA256(filePath string) (string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hasher := sha256.New()
	buf := make([]byte, mcpTransferCopyBufBytes)
	if _, err := io.CopyBuffer(hasher, file, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func parseContentRange(raw string) (start, end, total int64, err error) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "bytes ") {
		return 0, 0, 0, errors.New("Content-Range must use bytes unit")
	}
	rest := strings.TrimSpace(strings.TrimPrefix(raw, "bytes "))
	rangePart, totalPart, ok := strings.Cut(rest, "/")
	if !ok {
		return 0, 0, 0, errors.New("invalid Content-Range header")
	}
	startPart, endPart, ok := strings.Cut(strings.TrimSpace(rangePart), "-")
	if !ok {
		return 0, 0, 0, errors.New("invalid Content-Range byte range")
	}
	start, err = strconv.ParseInt(strings.TrimSpace(startPart), 10, 64)
	if err != nil || start < 0 {
		return 0, 0, 0, errors.New("invalid Content-Range start")
	}
	end, err = strconv.ParseInt(strings.TrimSpace(endPart), 10, 64)
	if err != nil || end < start {
		return 0, 0, 0, errors.New("invalid Content-Range end")
	}
	total, err = strconv.ParseInt(strings.TrimSpace(totalPart), 10, 64)
	if err != nil || total <= 0 || end >= total {
		return 0, 0, 0, errors.New("invalid Content-Range total")
	}
	return start, end, total, nil
}

func parseSingleHTTPRange(raw string, size int64) (int64, int64, error) {
	if size <= 0 {
		return 0, 0, errors.New("empty resource cannot satisfy range")
	}
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "bytes=") {
		return 0, 0, errors.New("unsupported range unit")
	}
	spec := strings.TrimSpace(strings.TrimPrefix(raw, "bytes="))
	if spec == "" || strings.Contains(spec, ",") {
		return 0, 0, errors.New("only a single byte range is supported")
	}
	startStr, endStr, ok := strings.Cut(spec, "-")
	if !ok {
		return 0, 0, errors.New("invalid range syntax")
	}
	startStr = strings.TrimSpace(startStr)
	endStr = strings.TrimSpace(endStr)
	if startStr == "" {
		suffix, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, errors.New("invalid suffix range")
		}
		if suffix >= size {
			return 0, size - 1, nil
		}
		return size - suffix, size - 1, nil
	}
	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, errors.New("range start out of bounds")
	}
	if endStr == "" {
		return start, size - 1, nil
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || end < start {
		return 0, 0, errors.New("invalid range end")
	}
	if end >= size {
		end = size - 1
	}
	return start, end, nil
}

func parseNonNegativeQueryInt64(raw string, fallback int64) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, errors.New("invalid integer query parameter")
	}
	return v, nil
}

func validSHA256Hex(raw string) bool {
	if len(raw) != 64 {
		return false
	}
	for _, r := range raw {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

func safeDownloadFilename(remotePath string) string {
	normalized := strings.ReplaceAll(strings.TrimSpace(remotePath), "\\", "/")
	base := path.Base(normalized)
	if base == "" || base == "." || base == "/" {
		return "download.bin"
	}
	var b strings.Builder
	for _, r := range base {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\\' || r == '/' || r == ';' {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	name := strings.TrimSpace(b.String())
	if name == "" || name == "." || name == ".." {
		return "download.bin"
	}
	return name
}

type contextReader struct {
	ctx context.Context
	req context.Context
	r   io.Reader
}

func (cr *contextReader) Read(p []byte) (int, error) {
	if cr.ctx != nil {
		select {
		case <-cr.ctx.Done():
			return 0, cr.ctx.Err()
		default:
		}
	}
	if cr.req != nil {
		select {
		case <-cr.req.Done():
			return 0, cr.req.Err()
		default:
		}
	}
	return cr.r.Read(p)
}
