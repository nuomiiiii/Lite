package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/clients"
	"github.com/nuomiiiii/lite/database/models"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
	"github.com/nuomiiiii/lite/web/api/remote"
)

type toolError struct {
	message string
}

func (err toolError) Error() string { return err.message }

func errTool(message string) error { return toolError{message: message} }

var (
	lookupAuthorizedNode   = requireAuthorizedNode
	mcpStartTerminal       = remote.StartMCPTerminal
	mcpTerminalAgentUUID   = remote.MCPTerminalAgentUUID
	mcpWriteTerminal       = remote.WriteMCPTerminal
	beforeReusedFileWaitFn func(opID string)
)

func toolDescriptors() []gin.H {
	agentUUID := schema("agent_uuid", "string", true)
	path := schema("path", "string", true)
	idem := schema("idempotency_key", "string", true)
	return []gin.H{
		tool("get_authorization", "Current MCP lease without secrets", gin.H{"type": "object", "additionalProperties": false, "properties": gin.H{}}),
		tool("list_agents", "Authorized nodes with their IPv4 and IPv6 addresses", objectSchema(gin.H{"q": schema("q", "string", false)}, nil)),
		tool("get_agent", "Authorized node details with its IPv4 and IPv6 addresses", objectSchema(gin.H{"agent_uuid": agentUUID}, []string{"agent_uuid"})),
		tool("get_node_metrics", "Latest real-time CPU, RAM, disk, load, network, and uptime snapshot for an authorized node", objectSchema(gin.H{"agent_uuid": agentUUID}, []string{"agent_uuid"})),
		tool("get_node_traffic", "Current billing-cycle traffic usage, limit, and reset schedule for an authorized node", objectSchema(gin.H{"agent_uuid": agentUUID}, []string{"agent_uuid"})),
		tool("get_ping_stats", "Recent probe latency and packet-loss statistics for an authorized node", objectSchema(gin.H{
			"agent_uuid": agentUUID,
			"hours":      schema("hours (1-168, default 1)", "integer", false),
		}, []string{"agent_uuid"})),
		tool("exec", "Run a shell command on an authorized node", objectSchema(gin.H{
			"agent_uuid":      agentUUID,
			"command":         schema("command", "string", true),
			"cwd":             schema("cwd", "string", false),
			"timeout_seconds": schema("timeout_seconds", "integer", false),
			"idempotency_key": idem,
		}, []string{"agent_uuid", "command", "idempotency_key"})),
		tool("get_operation", "Read an operation owned by this lease", objectSchema(gin.H{"operation_id": schema("operation_id", "string", true)}, []string{"operation_id"})),
		tool("read_output", "Read operation output", objectSchema(gin.H{
			"operation_id": schema("operation_id", "string", true),
			"cursor":       schema("cursor", "integer", false),
			"max_bytes":    schema("max_bytes", "integer", false),
		}, []string{"operation_id"})),
		tool("cancel_operation", "Cancel a running operation", objectSchema(gin.H{"operation_id": schema("operation_id", "string", true)}, []string{"operation_id"})),
		tool("terminal_open", "Open an interactive terminal on an authorized node", objectSchema(gin.H{
			"agent_uuid":      agentUUID,
			"cols":            schema("cols", "integer", false),
			"rows":            schema("rows", "integer", false),
			"idempotency_key": idem,
		}, []string{"agent_uuid", "idempotency_key"})),
		tool("terminal_write", "Write to an open terminal", objectSchema(gin.H{
			"terminal_id":     schema("terminal_id", "string", true),
			"data":            schema("data", "string", true),
			"encoding":        schema("encoding", "string", false),
			"sequence":        schema("sequence", "integer", false),
			"idempotency_key": idem,
		}, []string{"terminal_id", "data", "idempotency_key"})),
		tool("terminal_read", "Read terminal output", objectSchema(gin.H{
			"terminal_id": schema("terminal_id", "string", true),
			"cursor":      schema("cursor", "integer", false),
			"max_bytes":   schema("max_bytes", "integer", false),
			"wait_ms":     schema("wait_ms", "integer", false),
		}, []string{"terminal_id"})),
		tool("terminal_resize", "Resize an open terminal", objectSchema(gin.H{
			"terminal_id": schema("terminal_id", "string", true),
			"cols":        schema("cols", "integer", true),
			"rows":        schema("rows", "integer", true),
		}, []string{"terminal_id", "cols", "rows"})),
		tool("terminal_close", "Close an open terminal", objectSchema(gin.H{"terminal_id": schema("terminal_id", "string", true)}, []string{"terminal_id"})),
		tool("file_roots", "Home directory and filesystem roots", objectSchema(gin.H{"agent_uuid": agentUUID}, []string{"agent_uuid"})),
		tool("file_list", "List a directory", objectSchema(gin.H{"agent_uuid": agentUUID, "path": path, "cursor": schema("cursor", "integer", false), "limit": schema("limit", "integer", false)}, []string{"agent_uuid", "path"})),
		tool("file_stat", "Stat a path", objectSchema(gin.H{"agent_uuid": agentUUID, "path": path}, []string{"agent_uuid", "path"})),
		tool("file_read", "Read a small file", objectSchema(gin.H{"agent_uuid": agentUUID, "path": path, "offset": schema("offset", "integer", false), "max_bytes": schema("max_bytes", "integer", false), "encoding": schema("encoding", "string", false)}, []string{"agent_uuid", "path"})),
		tool("file_write", "Write a small file", objectSchema(gin.H{"agent_uuid": agentUUID, "path": path, "content": schema("content", "string", true), "encoding": schema("encoding", "string", false), "overwrite": schema("overwrite", "boolean", false), "idempotency_key": idem}, []string{"agent_uuid", "path", "content", "idempotency_key"})),
		tool("file_mkdir", "Create a directory", objectSchema(gin.H{"agent_uuid": agentUUID, "path": path, "recursive": schema("recursive", "boolean", false), "idempotency_key": idem}, []string{"agent_uuid", "path", "idempotency_key"})),
		tool("file_move", "Move or rename a path", objectSchema(gin.H{"agent_uuid": agentUUID, "source": schema("source", "string", true), "destination": schema("destination", "string", true), "overwrite": schema("overwrite", "boolean", false), "idempotency_key": idem}, []string{"agent_uuid", "source", "destination", "idempotency_key"})),
		tool("file_copy", "Copy a path", objectSchema(gin.H{"agent_uuid": agentUUID, "source": schema("source", "string", true), "destination": schema("destination", "string", true), "overwrite": schema("overwrite", "boolean", false), "idempotency_key": idem}, []string{"agent_uuid", "source", "destination", "idempotency_key"})),
		tool("file_delete", "Delete a path", objectSchema(gin.H{"agent_uuid": agentUUID, "path": path, "recursive": schema("recursive", "boolean", true), "idempotency_key": idem}, []string{"agent_uuid", "path", "recursive", "idempotency_key"})),
		tool("file_upload_begin", "Begin a chunked upload (legacy inline mode; files over 8 MiB should use file_upload_prepare on v2+ agents)", objectSchema(gin.H{"agent_uuid": agentUUID, "path": path, "size": schema("size", "integer", true), "overwrite": schema("overwrite", "boolean", false), "idempotency_key": idem}, []string{"agent_uuid", "path", "size", "idempotency_key"})),
		tool("file_upload_chunk", "Upload one base64 chunk, at most 1 MiB decoded. Later offsets may be sent before earlier ones.", objectSchema(gin.H{"agent_uuid": agentUUID, "upload_id": schema("upload_id", "string", true), "data": schema("data", "string", true), "offset": schema("offset", "integer", true), "chunk_index": schema("chunk_index", "integer", false), "sha256": schema("sha256", "string", false)}, []string{"agent_uuid", "upload_id", "data", "offset"})),
		tool("file_upload_finish", "Finish a chunked upload", objectSchema(gin.H{"agent_uuid": agentUUID, "upload_id": schema("upload_id", "string", true)}, []string{"agent_uuid", "upload_id"})),
		tool("file_upload_cancel", "Cancel a chunked upload", objectSchema(gin.H{"agent_uuid": agentUUID, "upload_id": schema("upload_id", "string", true)}, []string{"agent_uuid", "upload_id"})),
		tool("file_download_begin", "Begin a chunked download (legacy inline mode; use file_download_prepare on v2+ agents for larger files)", objectSchema(gin.H{"agent_uuid": agentUUID, "path": path}, []string{"agent_uuid", "path"})),
		tool("file_download_read", "Read a download chunk of at most 512 KiB", objectSchema(gin.H{"download_id": schema("download_id", "string", true), "offset": schema("offset", "integer", false), "max_bytes": schema("max_bytes", "integer", false)}, []string{"download_id"})),
		tool("file_download_close", "Close a download", objectSchema(gin.H{"download_id": schema("download_id", "string", true)}, []string{"download_id"})),
		tool("file_upload_prepare", "Prepare a binary HTTP chunked upload transfer (5 MiB chunks, up to 2 GiB)", objectSchema(gin.H{
			"agent_uuid":      agentUUID,
			"path":            path,
			"size":            schema("size", "integer", true),
			"overwrite":       schema("overwrite", "boolean", false),
			"expected_sha256": schema("expected_sha256", "string", false),
			"idempotency_key": schema("idempotency_key", "string", false),
		}, []string{"agent_uuid", "path", "size"})),
		tool("file_download_prepare", "Prepare a binary HTTP download transfer with Range support (up to 2 GiB)", objectSchema(gin.H{
			"agent_uuid": agentUUID,
			"path":       path,
			"url_token":  schema("url_token", "boolean", false),
		}, []string{"agent_uuid", "path"})),
		tool("file_transfer_status", "Inspect an active or finished HTTP file transfer", objectSchema(gin.H{
			"transfer_id": schema("transfer_id", "string", true),
		}, []string{"transfer_id"})),
		tool("file_transfer_cancel", "Cancel an active HTTP file transfer and remove temporary data", objectSchema(gin.H{
			"transfer_id": schema("transfer_id", "string", true),
		}, []string{"transfer_id"})),
	}
}

func tool(name, description string, schema gin.H) gin.H {
	return gin.H{"name": name, "description": description, "inputSchema": schema}
}

func objectSchema(properties gin.H, required []string) gin.H {
	schema := gin.H{"type": "object", "additionalProperties": false, "properties": properties}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func schema(description, kind string, _ bool) gin.H {
	return gin.H{"type": kind, "description": description}
}

func callTool(c *gin.Context, lease models.MCPLease, name string, args map[string]any) (any, error) {
	if args == nil {
		args = map[string]any{}
	}
	now := time.Now().UTC()
	live, err := loadLiveLease(lease.ID, now)
	if err != nil {
		return nil, err
	}
	lease = live
	switch name {
	case "get_authorization":
		return authorizationPayload(lease, now), nil
	case "list_agents":
		return listAuthorizedAgents(lease, stringArg(args, "q"))
	case "get_agent":
		return getAuthorizedAgent(lease, stringArg(args, "agent_uuid"))
	case "get_node_metrics":
		return getNodeMetricsTool(lease, stringArg(args, "agent_uuid"))
	case "get_node_traffic":
		reqCtx := context.Background()
		if c != nil && c.Request != nil {
			reqCtx = c.Request.Context()
		}
		return getNodeTrafficTool(reqCtx, lease, stringArg(args, "agent_uuid"), now)
	case "get_ping_stats":
		reqCtx := context.Background()
		if c != nil && c.Request != nil {
			reqCtx = c.Request.Context()
		}
		return getPingStatsTool(reqCtx, lease, args, now)
	case "exec":
		return execTool(lease, args, now)
	case "get_operation":
		return getOperationTool(lease, stringArg(args, "operation_id"))
	case "read_output":
		return readOutputTool(lease, args)
	case "cancel_operation":
		return cancelOperationTool(lease, stringArg(args, "operation_id"))
	case "terminal_open":
		return terminalOpenTool(lease, args, now)
	case "terminal_write":
		return terminalWriteTool(lease, args)
	case "terminal_read":
		return terminalReadTool(lease, args)
	case "terminal_resize":
		return terminalResizeTool(lease, args)
	case "terminal_close":
		return terminalCloseTool(lease, stringArg(args, "terminal_id"))
	case "file_roots":
		return fileTool(lease, "file.roots", args, now, false)
	case "file_list":
		return fileTool(lease, "file.list", args, now, false)
	case "file_stat":
		return fileTool(lease, "file.stat", args, now, false)
	case "file_read":
		return fileTool(lease, "file.read", args, now, false)
	case "file_write":
		return fileTool(lease, "file.write", args, now, true)
	case "file_mkdir":
		return fileTool(lease, "file.mkdir", args, now, true)
	case "file_move":
		return fileTool(lease, "file.rename", args, now, true)
	case "file_copy":
		return fileTool(lease, "file.copy", args, now, true)
	case "file_delete":
		return fileTool(lease, "file.delete", args, now, true)
	case "file_upload_begin":
		return fileTool(lease, "file.upload.start", args, now, true)
	case "file_upload_chunk":
		return fileTool(lease, "file.upload.chunk", args, now, true)
	case "file_upload_finish":
		return fileTool(lease, "file.upload.finish", args, now, true)
	case "file_upload_cancel":
		return fileTool(lease, "file.upload.cancel", args, now, true)
	case "file_download_begin":
		return fileDownloadBeginTool(lease, args, now)
	case "file_download_read":
		return fileDownloadFollowTool(lease, "file.download.read", args, now, false)
	case "file_download_close":
		return fileDownloadFollowTool(lease, "file.download.close", args, now, true)
	case "file_upload_prepare":
		return fileUploadPrepareTool(c, lease, args, now)
	case "file_download_prepare":
		return fileDownloadPrepareTool(c, lease, args, now)
	case "file_transfer_status":
		return fileTransferStatusTool(lease, stringArg(args, "transfer_id"))
	case "file_transfer_cancel":
		return fileTransferCancelTool(lease, stringArg(args, "transfer_id"))
	default:
		_ = c
		return nil, errTool("unknown tool")
	}
}

func authorizationPayload(lease models.MCPLease, now time.Time) gin.H {
	remaining := int64(lease.ExpiresAt.Sub(now) / time.Second)
	if remaining < 0 {
		remaining = 0
	}
	return gin.H{
		"lease_id":          lease.ID,
		"mode":              lease.Mode,
		"long_term":         lease.LongTerm,
		"expires_at":        lease.ExpiresAt.UTC().Format(time.RFC3339),
		"remaining_seconds": remaining,
		"target_uuids":      parseTargetUUIDs(lease.TargetUUIDs),
		"all_nodes":         lease.AllNodes,
		"max_concurrency":   lease.MaxConcurrency,
		"note":              lease.Note,
		"client_id":         lease.OAuthClientID,
	}
}

func listAuthorizedAgents(lease models.MCPLease, query string) (any, error) {
	var nodes []models.Client
	var err error
	if lease.AllNodes {
		nodes, err = clients.GetAllClientBasicInfo()
	} else {
		nodes, err = clients.GetClientBasicInfoByUUIDs(parseTargetUUIDs(lease.TargetUUIDs))
	}
	if err != nil {
		return nil, err
	}
	out := make([]gin.H, 0, len(nodes))
	for _, node := range nodes {
		if lease.AllNodes && (remote.AgentRemoteAllowed(node) != nil || !agentSupportsMCP(node)) {
			continue
		}
		if !agentMatchesQuery(node, query) {
			continue
		}
		out = append(out, agentSummary(node))
	}
	return gin.H{"agents": out}, nil
}

func getAuthorizedAgent(lease models.MCPLease, uuid string) (any, error) {
	node, err := requireAuthorizedNode(lease, uuid)
	if err != nil {
		return nil, err
	}
	return agentSummary(node), nil
}

// agentMatchesQuery reports whether a node satisfies the list_agents filter.
// The filter covers the identity fields an operator reads in the admin server
// list, plus both address families, so a node can also be found by its IPv4 or
// IPv6 address. Matching is case-insensitive and an empty query matches every
// node, which keeps filtering state inside this helper.
func agentMatchesQuery(node models.Client, query string) bool {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return true
	}
	searchable := node.Name + " " + node.UUID + " " + node.OS + " " + node.IPv4 + " " + node.IPv6
	return strings.Contains(strings.ToLower(searchable), query)
}

// agentSummary is the node payload shared by list_agents and get_agent.
// ipv4/ipv6 always carry the stored address strings; an empty string means no
// address is recorded for that family. Keeping both keys present lets a client
// tell "no recorded IPv6" apart from "field missing", so it does not have to
// read the node's network interfaces over exec just to learn the addresses.
func agentSummary(node models.Client) gin.H {
	return gin.H{
		"uuid":             node.UUID,
		"name":             node.Name,
		"os":               node.OS,
		"arch":             node.Arch,
		"ipv4":             node.IPv4,
		"ipv6":             node.IPv6,
		"online":           agent_runtime.IsAgentOnline(node.UUID),
		"mcp_full":         node.MCPFull,
		"mcp_full_version": node.MCPFullVersion,
		"remote_enabled":   node.RemoteControlEnabled,
	}
}

func requireAuthorizedNode(lease models.MCPLease, uuid string) (models.Client, error) {
	uuid = strings.TrimSpace(uuid)
	if uuid == "" {
		return models.Client{}, errTool("agent_uuid is required")
	}
	if !leaseContainsNode(lease, uuid) {
		return models.Client{}, ErrNodeNotInLease
	}
	node, err := clients.GetClientByUUID(uuid)
	if err != nil {
		return models.Client{}, errTool("node not found")
	}
	if err := remote.AgentRemoteAllowed(node); err != nil {
		return models.Client{}, err
	}
	if !agentSupportsMCP(node) {
		return models.Client{}, ErrAgentUnsupported
	}
	return node, nil
}

func execTool(lease models.MCPLease, args map[string]any, now time.Time) (any, error) {
	node, err := requireAuthorizedNode(lease, stringArg(args, "agent_uuid"))
	if err != nil {
		return nil, err
	}
	command := stringArg(args, "command")
	if strings.TrimSpace(command) == "" {
		return nil, errTool("command is required")
	}
	if stringArg(args, "idempotency_key") == "" {
		return nil, errTool("idempotency_key is required")
	}
	if len(command) > 64<<10 {
		return nil, errTool("command is too long")
	}
	timeout := durationArg(args, "timeout_seconds", DefaultExecTimeout)
	deadline := now.Add(timeout)
	if deadline.After(lease.ExpiresAt) {
		deadline = lease.ExpiresAt
	}
	if !deadline.After(now) {
		return nil, ErrLeaseInactive
	}
	digest := requestDigest(map[string]any{
		"agent_uuid": node.UUID,
		"command":    command,
		"cwd":        stringArg(args, "cwd"),
		"timeout":    int(timeout / time.Second),
	})
	op, reused, err := createOperation(lease, node.UUID, "exec", stringArg(args, "idempotency_key"), digest, deadline)
	if err != nil {
		return nil, err
	}
	if !reused {
		params := v2.MCPExecParams{
			TaskID:                 op.ID,
			LeaseID:                lease.ID,
			OperationID:            op.ID,
			AgentUUID:              node.UUID,
			Mode:                   modeFull,
			Command:                command,
			Cwd:                    stringArg(args, "cwd"),
			ExpiresAt:              lease.ExpiresAt,
			OperationDeadline:      deadline,
			ExecutionLeaseDeadline: minTime(deadline, lease.ExpiresAt, now.Add(15*time.Second)),
			RequestDigest:          digest,
		}
		if !dispatchMCPExec(node.UUID, params) {
			expireOperation(op.ID, "the command could not be delivered")
			return nil, errTool("the command could not be delivered")
		}
		markOperationRunning(op.ID)
	}
	return gin.H{
		"operation_id": op.ID,
		"status":       op.State,
		"deadline":     op.Deadline.UTC().Format(time.RFC3339),
		"next_action":  "get_operation",
	}, nil
}

func getOperationTool(lease models.MCPLease, operationID string) (any, error) {
	op, err := loadOperation(lease.ID, operationID)
	if err != nil {
		return nil, err
	}
	return gin.H{
		"operation_id": op.ID,
		"agent_uuid":   op.AgentUUID,
		"tool_name":    op.ToolName,
		"status":       op.State,
		"exit_code":    op.ExitCode,
		"truncated":    op.Truncated,
		"deadline":     op.Deadline.UTC().Format(time.RFC3339),
		"started_at":   formatTimePtr(op.StartedAt),
		"finished_at":  formatTimePtr(op.FinishedAt),
	}, nil
}

func readOutputTool(lease models.MCPLease, args map[string]any) (any, error) {
	op, err := loadOperation(lease.ID, stringArg(args, "operation_id"))
	if err != nil {
		return nil, err
	}
	output := op.Output
	if op.ToolName == "file.download.read" && op.FinishedAt != nil {
		if transient, truncated, ok := peekTransientOutput(op.ID); ok {
			output = transient
			op.Truncated = op.Truncated || truncated
		} else if op.State == opSucceeded && downloadReadOmitted(output) {
			return nil, errTool("download chunk is no longer available; read it again")
		}
	}
	chunk, next, truncated := outputSlice(output, intArg(args, "cursor"), intArg(args, "max_bytes"))
	return gin.H{
		"operation_id": op.ID,
		"stdout":       chunk,
		"cursor":       next,
		"truncated":    truncated || op.Truncated,
		"done":         op.FinishedAt != nil,
		"status":       op.State,
	}, nil
}

func cancelOperationTool(lease models.MCPLease, operationID string) (any, error) {
	op, err := loadOperation(lease.ID, operationID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if op.ToolName == "file.transfer.upload" || op.ToolName == "file.transfer.download" {
		if op.FinishedAt == nil {
			tr := findTransferByOperationID(lease.ID, op.ID)
			if tr == nil {
				return nil, errTool("transfer not found")
			}
			tr.cancelByClient()
			op, err = loadOperation(lease.ID, operationID)
			if err != nil {
				return nil, err
			}
		}
		return gin.H{"operation_id": op.ID, "status": op.State, "accepted_at": now.Format(time.RFC3339)}, nil
	}
	if op.FinishedAt != nil {
		return gin.H{"operation_id": op.ID, "status": op.State, "accepted_at": now.Format(time.RFC3339)}, nil
	}
	res := database().Model(&models.MCPOperation{}).
		Where("id = ? AND finished_at IS NULL", op.ID).
		Updates(map[string]any{"state": opCancelRequested})
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 {
		if reloaded, loadErr := loadOperation(lease.ID, operationID); loadErr == nil {
			return gin.H{"operation_id": reloaded.ID, "status": reloaded.State, "accepted_at": now.Format(time.RFC3339)}, nil
		}
	}
	agent_runtime.DispatchV2Event(op.AgentUUID, v2.MethodAgentMCPCancel, v2.MCPCancelParams{
		OperationID: op.ID,
		LeaseID:     lease.ID,
	})
	return gin.H{"operation_id": op.ID, "status": opCancelRequested, "accepted_at": now.Format(time.RFC3339)}, nil
}

func terminalOpenTool(lease models.MCPLease, args map[string]any, now time.Time) (any, error) {
	node, err := lookupAuthorizedNode(lease, stringArg(args, "agent_uuid"))
	if err != nil {
		return nil, err
	}
	idem := stringArg(args, "idempotency_key")
	if idem == "" {
		return nil, errTool("idempotency_key is required")
	}
	cols := intArg(args, "cols")
	rows := intArg(args, "rows")
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	digest := requestDigest(map[string]any{
		"agent_uuid": node.UUID,
		"cols":       cols,
		"rows":       rows,
	})
	op, reused, err := createOperation(lease, node.UUID, "terminal.open", idem, digest, lease.ExpiresAt)
	if err != nil {
		return nil, err
	}
	if reused {
		var retry bool
		op, retry, err = resolveIdempotentReuse(lease, op, true)
		if err != nil {
			return nil, err
		}
		if !retry {
			if !operationSucceeded(op) && op.FinishedAt != nil {
				return nil, finishedOperationError(op)
			}
			return gin.H{
				"terminal_id":  strings.TrimSpace(op.Output),
				"status":       op.State,
				"operation_id": op.ID,
				"expires_at":   lease.ExpiresAt.UTC().Format(time.RFC3339),
				"issued_at":    now.UTC().Format(time.RFC3339),
			}, nil
		}
	}
	sessionID, err := mcpStartTerminal(node.UUID, lease.OwnerUserUUID, lease.OwnerLoginSessionHash, lease.ID, lease.ExpiresAt, cols, rows)
	if err != nil {
		failOperation(op.ID, err.Error())
		return nil, err
	}
	CompleteOperation(op.ID, node.UUID, v2.TaskResultParams{TaskID: op.ID, Result: sessionID, ExitCode: 0, FinishedAt: time.Now().UTC()})
	return gin.H{
		"terminal_id":  sessionID,
		"status":       "accepted",
		"operation_id": op.ID,
		"expires_at":   lease.ExpiresAt.UTC().Format(time.RFC3339),
		"issued_at":    now.UTC().Format(time.RFC3339),
	}, nil
}

func terminalWriteTool(lease models.MCPLease, args map[string]any) (any, error) {
	id := stringArg(args, "terminal_id")
	uuid, err := mcpTerminalAgentUUID(id, lease.ID)
	if err != nil {
		return nil, err
	}
	idem := stringArg(args, "idempotency_key")
	if idem == "" {
		return nil, errTool("idempotency_key is required")
	}
	data, err := decodeToolBytes(rawStringArg(args, "data"), stringArg(args, "encoding"))
	if err != nil {
		return nil, err
	}
	digest := requestDigest(map[string]any{
		"terminal_id": id,
		"data":        rawStringArg(args, "data"),
		"encoding":    stringArg(args, "encoding"),
		"sequence":    intArg(args, "sequence"),
	})
	op, reused, err := rememberIdempotentOperation(lease, uuid, "terminal.write", idem, digest, lease.ExpiresAt)
	if err != nil {
		return nil, err
	}
	if reused {
		var retry bool
		op, retry, err = resolveIdempotentReuse(lease, op, false)
		if err != nil {
			return nil, err
		}
		if !retry {
			if operationSucceeded(op) {
				return gin.H{"terminal_id": id, "accepted": true, "operation_id": op.ID}, nil
			}
			if op.FinishedAt == nil {
				return gin.H{"terminal_id": id, "accepted": false, "status": op.State, "operation_id": op.ID}, nil
			}
			return nil, finishedOperationError(op)
		}
	}
	if err := mcpWriteTerminal(id, data); err != nil {
		failOperation(op.ID, err.Error())
		return nil, err
	}
	CompleteOperation(op.ID, uuid, v2.TaskResultParams{TaskID: op.ID, Result: "accepted", ExitCode: 0, FinishedAt: time.Now().UTC()})
	return gin.H{"terminal_id": id, "accepted": true, "operation_id": op.ID}, nil
}

func terminalReadTool(lease models.MCPLease, args map[string]any) (any, error) {
	id := stringArg(args, "terminal_id")
	if err := remote.EnsureMCPTerminal(id, lease.ID); err != nil {
		return nil, err
	}
	chunk, next, closed := remote.ReadMCPTerminal(id, intArg(args, "cursor"), intArg(args, "max_bytes"))
	return gin.H{
		"terminal_id": id,
		"data":        base64.StdEncoding.EncodeToString(chunk),
		"encoding":    "base64",
		"cursor":      next,
		"closed":      closed,
		"ready":       remote.MCPTerminalReady(id),
	}, nil
}

func terminalResizeTool(lease models.MCPLease, args map[string]any) (any, error) {
	id := stringArg(args, "terminal_id")
	if err := remote.EnsureMCPTerminal(id, lease.ID); err != nil {
		return nil, err
	}
	if err := remote.ResizeMCPTerminal(id, intArg(args, "cols"), intArg(args, "rows")); err != nil {
		return nil, err
	}
	return gin.H{"terminal_id": id, "accepted": true}, nil
}

func terminalCloseTool(lease models.MCPLease, id string) (any, error) {
	if err := remote.EnsureMCPTerminal(id, lease.ID); err != nil {
		return nil, err
	}
	remote.CloseMCPTerminal(id)
	return gin.H{"terminal_id": id, "closed": true}, nil
}

const (
	defaultMCPDownloadChunkBytes int64 = 512 << 10
	maxMCPDownloadChunkBytes     int64 = 512 << 10
	maxExactJSONInt64            int64 = (1 << 53) - 1
)

func fileTool(lease models.MCPLease, fileType string, args map[string]any, now time.Time, mutating bool) (any, error) {
	node, err := lookupAuthorizedNode(lease, stringArg(args, "agent_uuid"))
	if err != nil {
		return nil, err
	}
	offsetArg, err := optionalInt64Arg(args, "offset")
	if err != nil {
		return nil, err
	}
	cursorArg, err := optionalInt64Arg(args, "cursor")
	if err != nil {
		return nil, err
	}
	if offsetArg > math.MaxInt64-cursorArg {
		return nil, errTool("offset is out of range")
	}
	combinedOffset := offsetArg + cursorArg
	limitArg, err := optionalInt64Arg(args, "limit")
	if err != nil {
		return nil, err
	}
	maxBytesArg, err := optionalInt64Arg(args, "max_bytes")
	if err != nil {
		return nil, err
	}
	sizeArg, err := optionalInt64Arg(args, "size")
	if err != nil {
		return nil, err
	}
	chunkIndexArg, err := optionalInt64Arg(args, "chunk_index")
	if err != nil {
		return nil, err
	}
	if fileType == "file.upload.start" {
		if !hasArg(args, "size") {
			return nil, errTool("size is required")
		}
		if sizeArg > mcpTransferMaxFileBytes {
			return nil, errTool("file exceeds the 2 GiB transfer limit")
		}
		if agentSupportsMCPTransfer(node) && sizeArg > mcpLegacyMaxFileBytes {
			return nil, errTool("inline chunked upload is limited to 8 MiB on this agent; use file_upload_prepare instead")
		}
	}
	if fileType == "file.download.read" {
		if maxBytesArg <= 0 || maxBytesArg > maxMCPDownloadChunkBytes {
			maxBytesArg = defaultMCPDownloadChunkBytes
		}
	}
	deadline := now.Add(45 * time.Second)
	if deadline.After(lease.ExpiresAt) {
		deadline = lease.ExpiresAt
	}
	idem := stringArg(args, "idempotency_key")
	if mutating && idem == "" {
		if fileType == "file.upload.chunk" {
			if !hasArg(args, "offset") && !hasArg(args, "chunk_index") {
				return nil, errTool("offset is required")
			}
			idem = fileChunkIdempotencyKey(fileType, stringArg(args, "upload_id"), offsetArg, chunkIndexArg)
		} else if fileType == "file.upload.finish" || fileType == "file.upload.cancel" {
			idem = fileType + ":" + stringArg(args, "upload_id") + ":" + hashToken(rawStringArg(args, "data")+stringArg(args, "sha256"))
		} else if fileType == "file.download.close" {
			idem = fileType + ":" + stringArg(args, "download_id")
		} else {
			return nil, errTool("idempotency_key is required")
		}
	}
	if fileType == "file.upload.chunk" {
		if err := validateMCPUploadChunk(rawStringArg(args, "data")); err != nil {
			return nil, err
		}
	}
	request := map[string]any{
		"type":        fileType,
		"id":          "pending",
		"path":        firstNonEmpty(stringArg(args, "path"), stringArg(args, "source")),
		"destination": stringArg(args, "destination"),
		"upload_id":   stringArg(args, "upload_id"),
		"download_id": stringArg(args, "download_id"),
		"data":        rawStringArg(args, "data"),
		"sha256":      stringArg(args, "sha256"),
		"content":     rawStringArg(args, "content"),
		"encoding":    stringArg(args, "encoding"),
		"overwrite":   boolArg(args),
		"recursive":   boolArgNamed(args, "recursive"),
		"offset":      combinedOffset,
		"limit":       limitArg,
		"max_bytes":   maxBytesArg,
		"size":        sizeArg,
	}
	digest := requestDigest(request)
	op, reused, err := createOperation(lease, node.UUID, fileType, idem, digest, deadline)
	if err != nil {
		return nil, err
	}
	request["id"] = fileRequestID(op.ID)
	payload, _ := json.Marshal(request)
	if !reused {
		wait := waitOperation(op.ID)
		params := v2.MCPFileParams{
			TaskID:                 op.ID,
			LeaseID:                lease.ID,
			OperationID:            op.ID,
			Request:                payload,
			ExpiresAt:              lease.ExpiresAt,
			OperationDeadline:      deadline,
			ExecutionLeaseDeadline: minTime(deadline, lease.ExpiresAt, now.Add(15*time.Second)),
		}
		if !dispatchMCPFileFn(node.UUID, params) {
			expireOperation(op.ID, "the file request could not be delivered")
			return nil, errTool("the file request could not be delivered")
		}
		markOperationRunning(op.ID)
		select {
		case <-wait:
		case <-time.After(25 * time.Second):
		}
	} else if op.FinishedAt == nil {
		if beforeReusedFileWaitFn != nil {
			beforeReusedFileWaitFn(op.ID)
		}
		// Register the waiter BEFORE re-reading the DB so any completion that
		// happens after the re-read is guaranteed to close this channel; if
		// the operation already finished before the re-read, remove the waiter.
		wait := waitOperation(op.ID)
		current, loadErr := loadOperation(lease.ID, op.ID)
		if loadErr == nil && current.FinishedAt != nil {
			clearOperationWaiter(op.ID, wait)
		} else {
			select {
			case <-wait:
			case <-time.After(25 * time.Second):
			}
		}
	}
	updated, err := loadOperation(lease.ID, op.ID)
	if err != nil {
		return nil, err
	}
	rawOutput := updated.Output
	truncated := updated.Truncated
	if fileType == "file.download.read" {
		if transient, transientTruncated, ok := takeTransientOutput(op.ID); ok {
			rawOutput = transient
			truncated = truncated || transientTruncated
		}
	}
	if truncated {
		return nil, errTool("file operation output was truncated; reduce max_bytes or use file_download_prepare")
	}
	result := gin.H{
		"operation_id": updated.ID,
		"status":       updated.State,
		"exit_code":    updated.ExitCode,
	}
	if rawOutput != "" {
		var parsed any
		if json.Unmarshal([]byte(rawOutput), &parsed) == nil {
			result["result"] = parsed
		} else {
			result["result"] = rawOutput
		}
	}
	return result, nil
}

func fileDownloadBeginTool(lease models.MCPLease, args map[string]any, now time.Time) (any, error) {
	node, err := lookupAuthorizedNode(lease, stringArg(args, "agent_uuid"))
	if err != nil {
		return nil, err
	}
	id, err := newID("dl_")
	if err != nil {
		return nil, err
	}
	args["download_id"] = id
	result, err := fileTool(lease, "file.download.begin", args, now, false)
	if err != nil {
		return nil, err
	}
	if agentSupportsMCPTransfer(node) {
		if size, ok := extractFileResultSize(result); ok && size > mcpLegacyMaxFileBytes {
			closeArgs := map[string]any{
				"agent_uuid":  node.UUID,
				"download_id": id,
			}
			_, _ = fileTool(lease, "file.download.close", closeArgs, time.Now().UTC(), true)
			return nil, errTool("inline chunked download is limited to 8 MiB on this agent; use file_download_prepare instead")
		}
	}
	rememberDownload(lease.ID, node.UUID, id, lease.ExpiresAt)
	return result, nil
}

func extractFileResultSize(result any) (int64, bool) {
	top, ok := result.(gin.H)
	if !ok {
		return 0, false
	}
	inner, ok := top["result"].(map[string]any)
	if !ok {
		return 0, false
	}
	if data, ok := inner["data"].(map[string]any); ok {
		inner = data
	}
	val, err := optionalInt64Arg(inner, "size")
	if err != nil || !hasArg(inner, "size") {
		return 0, false
	}
	return val, true
}

func fileDownloadFollowTool(lease models.MCPLease, fileType string, args map[string]any, now time.Time, mutating bool) (any, error) {
	id := stringArg(args, "download_id")
	ref, err := lookupDownload(lease.ID, id)
	if err != nil {
		return nil, err
	}
	args["agent_uuid"] = ref.AgentUUID
	result, err := fileTool(lease, fileType, args, now, mutating)
	if err == nil && fileType == "file.download.close" {
		forgetDownload(lease.ID, id)
	}
	return result, err
}

type mcpDownloadRef struct {
	LeaseID   string
	AgentUUID string
	ExpiresAt time.Time
}

var (
	mcpDLMu sync.Mutex
	mcpDLs  = map[string]mcpDownloadRef{}
)

func downloadKey(leaseID, downloadID string) string {
	return leaseID + "\n" + downloadID
}

const (
	maxMCPDownloadRefsPerLease = 32
	mcpDownloadRefIdleTTL      = 30 * time.Minute
)

func rememberDownload(leaseID, agentUUID, downloadID string, expiresAt time.Time) {
	leaseID = strings.TrimSpace(leaseID)
	downloadID = strings.TrimSpace(downloadID)
	agentUUID = strings.TrimSpace(agentUUID)
	if leaseID == "" || downloadID == "" || agentUUID == "" {
		return
	}
	now := time.Now().UTC()
	cappedExpiry := now.Add(mcpDownloadRefIdleTTL)
	if expiresAt.IsZero() || expiresAt.After(cappedExpiry) {
		expiresAt = cappedExpiry
	}
	mcpDLMu.Lock()
	leaseCount := 0
	var oldestKey string
	var oldestExpiry time.Time
	for k, existing := range mcpDLs {
		if !existing.ExpiresAt.After(now) {
			delete(mcpDLs, k)
			continue
		}
		if existing.LeaseID == leaseID {
			leaseCount++
			if oldestKey == "" || existing.ExpiresAt.Before(oldestExpiry) {
				oldestKey = k
				oldestExpiry = existing.ExpiresAt
			}
		}
	}
	if leaseCount >= maxMCPDownloadRefsPerLease && oldestKey != "" {
		delete(mcpDLs, oldestKey)
	}
	mcpDLs[downloadKey(leaseID, downloadID)] = mcpDownloadRef{
		LeaseID:   leaseID,
		AgentUUID: agentUUID,
		ExpiresAt: expiresAt,
	}
	mcpDLMu.Unlock()
}

func lookupDownload(leaseID, downloadID string) (mcpDownloadRef, error) {
	key := downloadKey(leaseID, downloadID)
	now := time.Now().UTC()
	mcpDLMu.Lock()
	ref, ok := mcpDLs[key]
	if ok && (ref.AgentUUID == "" || now.After(ref.ExpiresAt)) {
		delete(mcpDLs, key)
		ok = false
	}
	mcpDLMu.Unlock()
	if !ok {
		return mcpDownloadRef{}, errTool("download session not found")
	}
	return ref, nil
}

func forgetDownload(leaseID, downloadID string) {
	mcpDLMu.Lock()
	delete(mcpDLs, downloadKey(leaseID, downloadID))
	mcpDLMu.Unlock()
}

func forgetLeaseDownloads(leaseID string) {
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return
	}
	mcpDLMu.Lock()
	for k, ref := range mcpDLs {
		if ref.LeaseID == leaseID {
			delete(mcpDLs, k)
		}
	}
	mcpDLMu.Unlock()
}

func pruneExpiredDownloads(now time.Time) {
	mcpDLMu.Lock()
	for k, ref := range mcpDLs {
		if ref.AgentUUID == "" || !ref.ExpiresAt.After(now) {
			delete(mcpDLs, k)
		}
	}
	mcpDLMu.Unlock()
}

func stringArg(args map[string]any, key string) string {
	return strings.TrimSpace(rawStringArg(args, key))
}

func rawStringArg(args map[string]any, key string) string {
	raw, _ := args[key].(string)
	return raw
}

func hasArg(args map[string]any, key string) bool {
	_, ok := args[key]
	return ok
}

func fileChunkIdempotencyKey(fileType, uploadID string, offset, chunkIndex int64) string {
	return fileType + ":" + uploadID + ":" + strconv.FormatInt(offset, 10) + ":" + strconv.FormatInt(chunkIndex, 10)
}

func optionalInt64Arg(args map[string]any, key string) (int64, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return 0, nil
	}
	switch v := raw.(type) {
	case int:
		if v < 0 {
			return 0, errTool(key + " must be a non-negative integer")
		}
		return int64(v), nil
	case int32:
		if v < 0 {
			return 0, errTool(key + " must be a non-negative integer")
		}
		return int64(v), nil
	case int64:
		if v < 0 {
			return 0, errTool(key + " must be a non-negative integer")
		}
		return v, nil
	case uint64:
		if v > math.MaxInt64 {
			return 0, errTool(key + " is out of range")
		}
		return int64(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v < 0 || v > float64(maxExactJSONInt64) {
			return 0, errTool(key + " must be a non-negative integer")
		}
		return int64(v), nil
	case json.Number:
		parsed, err := v.Int64()
		if err != nil || parsed < 0 {
			return 0, errTool(key + " must be a non-negative integer")
		}
		return parsed, nil
	default:
		return 0, errTool(key + " must be a non-negative integer")
	}
}

func intArg(args map[string]any, key string) int {
	switch raw := args[key].(type) {
	case int:
		return raw
	case int64:
		return int(raw)
	case float64:
		return int(raw)
	}
	return 0
}

func boolArg(args map[string]any) bool {
	return boolArgNamed(args, "overwrite")
}

func boolArgNamed(args map[string]any, key string) bool {
	raw, _ := args[key].(bool)
	return raw
}

const maxToolDurationSeconds = HardMaxDurationMinutes * 60

func durationArg(args map[string]any, key string, fallback time.Duration) time.Duration {
	seconds := intArg(args, key)
	if seconds <= 0 {
		return fallback
	}
	if seconds > maxToolDurationSeconds {
		seconds = maxToolDurationSeconds
	}
	return time.Duration(seconds) * time.Second
}

const maxMCPUploadChunkBytes = 1 << 20

func validateMCPUploadChunk(data string) error {
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(data))
	if err != nil {
		return errTool("invalid upload chunk")
	}
	if len(decoded) == 0 {
		return errTool("upload chunk is empty")
	}
	if len(decoded) > maxMCPUploadChunkBytes {
		return errTool("upload chunk is too large")
	}
	return nil
}

func decodeToolBytes(data, encoding string) ([]byte, error) {
	if strings.EqualFold(strings.TrimSpace(encoding), "base64") {
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(data))
		if err != nil {
			return nil, errTool("invalid base64 data")
		}
		return decoded, nil
	}
	return []byte(data), nil
}

func formatTimePtr(value *time.Time) any {
	if value == nil || value.IsZero() {
		return nil
	}
	return value.UTC().Format(time.RFC3339)
}

func minTime(values ...time.Time) time.Time {
	var earliest time.Time
	for _, value := range values {
		if value.IsZero() {
			continue
		}
		if earliest.IsZero() || value.Before(earliest) {
			earliest = value
		}
	}
	return earliest
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
