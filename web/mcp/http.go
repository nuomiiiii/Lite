package mcp

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/utils"
)

const (
	maxMCPRequestBodyBytes = 2 << 20
	maxMCPBatchMessages    = 32
)

func handleMCP(c *gin.Context) {
	lease, ok := authenticateMCPBearer(c)
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxMCPRequestBodyBytes)
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxMCPRequestBodyBytes+1))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			c.JSON(http.StatusRequestEntityTooLarge, jsonRPCError(nil, -32600, "request body too large"))
			return
		}
		c.JSON(http.StatusBadRequest, jsonRPCError(nil, -32700, "failed to read request"))
		return
	}
	if len(body) > maxMCPRequestBodyBytes {
		c.JSON(http.StatusRequestEntityTooLarge, jsonRPCError(nil, -32600, "request body too large"))
		return
	}
	messages, batch, err := parseJSONRPC(body)
	if err != nil {
		c.JSON(http.StatusBadRequest, jsonRPCError(nil, -32700, "parse error"))
		return
	}
	if len(messages) > maxMCPBatchMessages {
		c.JSON(http.StatusBadRequest, jsonRPCError(nil, -32600, "batch size exceeds limit"))
		return
	}
	results := make([]any, 0, len(messages))
	for _, message := range messages {
		if c.Request.Context().Err() != nil {
			break
		}
		if _, hasID := message["id"]; !hasID {
			continue
		}
		results = append(results, dispatchRPC(c, lease, message))
	}
	if batch {
		c.JSON(http.StatusOK, results)
		return
	}
	if len(results) == 0 {
		c.Status(http.StatusAccepted)
		return
	}
	c.JSON(http.StatusOK, results[0])
}

func negotiateMCPProtocolVersion(params map[string]any) string {
	requested, _ := params["protocolVersion"].(string)
	switch requested {
	case "2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05":
		return requested
	default:
		return "2025-11-25"
	}
}

func dispatchRPC(c *gin.Context, lease models.MCPLease, message map[string]any) gin.H {
	id := message["id"]
	method, _ := message["method"].(string)
	params, _ := message["params"].(map[string]any)
	switch method {
	case "initialize":
		return jsonRPCResult(id, gin.H{
			"protocolVersion": negotiateMCPProtocolVersion(params),
			"capabilities": gin.H{
				"tools": gin.H{"listChanged": false},
			},
			"serverInfo": gin.H{
				"name":    "Lite",
				"version": utils.CurrentVersion,
			},
			"instructions": "This MCP authorization grants monitoring inspection plus terminal, exec, and file management on the selected Lite nodes until it expires or is revoked. It is not an administrator account.",
		})
	case "ping":
		return jsonRPCResult(id, gin.H{})
	case "prompts/list":
		return jsonRPCResult(id, gin.H{"prompts": []gin.H{}})
	case "resources/list":
		return jsonRPCResult(id, gin.H{"resources": []gin.H{}})
	case "resources/templates/list":
		return jsonRPCResult(id, gin.H{"resourceTemplates": []gin.H{}})
	case "tools/list":
		return jsonRPCResult(id, gin.H{"tools": toolDescriptors()})
	case "tools/call":
		name, _ := params["name"].(string)
		args, _ := params["arguments"].(map[string]any)
		result, err := callTool(c, lease, name, args)
		if err != nil {
			return jsonRPCResult(id, gin.H{
				"content": []gin.H{{"type": "text", "text": err.Error()}},
				"isError": true,
			})
		}
		payload, extraContent := unwrapToolResult(result)
		encoded, _ := json.Marshal(payload)
		content := make([]gin.H, 0, 1+len(extraContent))
		content = append(content, gin.H{"type": "text", "text": string(encoded)})
		content = append(content, extraContent...)
		return jsonRPCResult(id, gin.H{
			"content":           content,
			"structuredContent": payload,
			"isError":           false,
		})
	default:
		return jsonRPCError(id, -32601, "method not found")
	}
}
