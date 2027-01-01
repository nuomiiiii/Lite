package jsonrpc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/database/clients"
	"github.com/nuomiiiii/lite/pkg/rpc"
	"github.com/nuomiiiii/lite/web/api"
	"github.com/nuomiiiii/lite/web/connection"
)

// OnRpcRequest 是 /api/rpc2 的统一入口：GET 升级为 WebSocket，POST 处理单条/批量 JSON-RPC。
func OnRpcRequest(c *gin.Context) {
	// GET -> WebSocket
	if c.Request.Method == http.MethodGet {
		serveWebSocket(c)
		return
	}

	if c.Request.Method != http.MethodPost {
		c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "method not allowed"})
		return
	}
	servePost(c)
}

// CallFromGin 供传统 gin handler / 路由桥转调 RPC 方法。
// 复用 IdentityMiddleware 已识别的 principal；未识别时兜底调用 IdentifyPrincipal。
func CallFromGin(c *gin.Context, method string, params any) *rpc.JsonRpcResponse {
	meta := buildContextMeta(c)
	req := &rpc.JsonRpcRequest{Version: rpc.RPC_VERSION, Method: method, Params: params}
	return dispatchWithSensitive(c.Request.Context(), c, meta, req)
}

// dispatchWithSensitive 在统一分发前对敏感方法补充二次验证，使各调用入口行为一致。
// 对已通过命名空间权限校验的敏感方法，要求调用方满足敏感操作 2FA。
// 校验基于 Principal(API Key 放行、未配置 2FA 的账号放行),Dispatch 仍为权威鉴权点。
//
// 2FA code 按"每请求"提取:优先取自本条 RPC 请求的 params(2fa_code/two_factor_code/otp),
// 这对 WebSocket 长连接尤其重要——每条敏感消息携带新鲜的 TOTP 码,避免连接级握手码过期或被复用;
// 缺失时回退到 X-2FA-Code / X-Two-Factor-Code 请求头（REST/直连场景）。
//
// 若请求已被 RequireSensitive2FA 中间件校验过(sensitive_2fa_verified),则跳过,避免重复校验。
func dispatchWithSensitive(ctx context.Context, c *gin.Context, meta *rpc.ContextMeta, req *rpc.JsonRpcRequest) *rpc.JsonRpcResponse {
	if meta != nil && meta.Principal != nil && (c == nil || !c.GetBool("sensitive_2fa_verified")) &&
		rpc.IsSensitive(req.Method) && rpc.CheckPrincipal(meta.Principal, req.Method) {
		code := extractRequestTwoFACode(req)
		if code == "" && c != nil {
			code = headerOrQueryTwoFACode(c)
		}
		clientIP := ""
		if c != nil {
			clientIP = c.ClientIP()
		}
		if err := api.VerifySensitive2FACoreWithIP(meta.Principal.UserUUID, code, clientIP, meta.Principal.IsAPIKey); err != nil {
			return rpc.ErrorResponse(req.ID, rpc.PermissionDenied, err.Error(), nil)
		}
	}
	return Dispatch(ctx, meta, req)
}

// extractRequestTwoFACode 从单条 RPC 请求的命名参数中提取 2FA code。
// 仅支持对象(map)形式的 params;按 2fa_code / two_factor_code / otp 顺序查找。
func extractRequestTwoFACode(req *rpc.JsonRpcRequest) string {
	for _, key := range []string{"2fa_code", "two_factor_code", "otp"} {
		if v, ok := rpc.GetParamAs[string](req, key); ok && v != "" {
			return v
		}
	}
	return ""
}

// headerOrQueryTwoFACode 从请求头 / query 兜底提取 2FA code(不读取 body,避免消费请求体)。
func headerOrQueryTwoFACode(c *gin.Context) string {
	if code := c.GetHeader("X-2FA-Code"); code != "" {
		return code
	}
	if code := c.GetHeader("X-Two-Factor-Code"); code != "" {
		return code
	}
	return ""
}

const (
	rpcAnonymousBodyLimit      int64 = 64 << 10
	rpcAuthenticatedBodyLimit  int64 = 8 << 20
	rpcAnonymousBatchLimit           = 20
	rpcAuthenticatedBatchLimit       = 100
)

func rpcRequestSizeLimit(meta *rpc.ContextMeta) int64 {
	if meta != nil && meta.Principal != nil && meta.Principal.Type != rpc.PrincipalAnonymous {
		return rpcAuthenticatedBodyLimit
	}
	return rpcAnonymousBodyLimit
}

func rpcBatchLimit(meta *rpc.ContextMeta) int {
	if meta != nil && meta.Principal != nil && meta.Principal.Type != rpc.PrincipalAnonymous {
		return rpcAuthenticatedBatchLimit
	}
	return rpcAnonymousBatchLimit
}

const rpcWebSocketReadTimeout = 60 * time.Second

func serveWebSocket(c *gin.Context) {
	_conn, err := api.UpgradeWebSocket(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "Failed to upgrade to WebSocket." + err.Error()})
		return
	}
	meta := buildContextMeta(c)
	_conn.SetReadLimit(rpcRequestSizeLimit(meta))
	_ = _conn.SetReadDeadline(time.Now().Add(rpcWebSocketReadTimeout))
	_conn.SetPongHandler(func(string) error {
		return _conn.SetReadDeadline(time.Now().Add(rpcWebSocketReadTimeout))
	})
	conn := connection.NewSafeConn(_conn)
	defer conn.Close()

	for {
		var req rpc.JsonRpcRequest
		if err := conn.ReadJSON(&req); err != nil {
			var se *json.SyntaxError
			var ute *json.UnmarshalTypeError
			if errors.As(err, &se) || errors.As(err, &ute) {
				conn.WriteJSON(rpc.ErrorResponse(nil, rpc.InvalidRequest, "bad request: "+err.Error(), nil))
				continue
			}
			// 其它视为连接/IO 错误，结束循环
			break
		}
		_ = _conn.SetReadDeadline(time.Now().Add(rpcWebSocketReadTimeout))
		if jerr := req.Validate(); jerr != nil {
			conn.WriteJSON(jerr.ResponseWithID(req.ID))
			continue
		}
		if errMsg := revalidateRPCWebSocketAuth(c, meta); errMsg != "" {
			conn.WriteJSON(rpc.ErrorResponse(req.ID, rpc.PermissionDenied, errMsg, nil))
			break
		}
		// 同步写：SafeConn 内部有锁，串行写避免响应乱序与并发竞态。
		conn.WriteJSON(dispatchWithSensitive(c.Request.Context(), c, meta, &req))
	}
}

func revalidateRPCWebSocketAuth(c *gin.Context, meta *rpc.ContextMeta) string {
	if meta == nil || meta.Principal == nil {
		return ""
	}
	switch meta.Principal.Type {
	case rpc.PrincipalUser:
		if meta.SessionToken != "" && !accounts.SessionStillValid(meta.Principal.UserUUID, meta.SessionToken) {
			return "session expired"
		}
	case rpc.PrincipalAPIKey:
		if !api.IsSiteAPIKey(c.GetHeader("Authorization")) {
			return "API key revoked"
		}
	case rpc.PrincipalAgent:
		if meta.ClientToken == "" || meta.ClientUUID == "" {
			return "agent token revoked"
		}
		if uuid, err := clients.GetClientUUIDByToken(meta.ClientToken); err != nil || uuid != meta.ClientUUID {
			return "agent token revoked"
		}
	case rpc.PrincipalAnonymous:
		meta.TempShareValid = api.HasTempShareAccess(c)
	}
	return ""
}

func servePost(c *gin.Context) {
	meta := buildContextMeta(c)
	limit := rpcRequestSizeLimit(meta)
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			c.JSON(http.StatusRequestEntityTooLarge, rpc.ErrorResponse(nil, rpc.InvalidRequest, "request body exceeds size limit", nil))
			return
		}
		c.JSON(http.StatusBadRequest, rpc.ErrorResponse(nil, rpc.ParseError, "read body error", err.Error()))
		return
	}
	requests, jerr := rpc.ParseRequests(body)
	if jerr != nil {
		c.JSON(http.StatusBadRequest, jerr.Response())
		return
	}
	if len(requests) > rpcBatchLimit(meta) {
		c.JSON(http.StatusBadRequest, rpc.ErrorResponse(nil, rpc.InvalidRequest, "batch size exceeds limit", nil))
		return
	}

	responses := make([]*rpc.JsonRpcResponse, 0, len(requests))
	for _, rreq := range requests {
		if c.Request.Context().Err() != nil {
			break
		}
		applyTokenResponseHeaders(c, rreq.Method)
		responses = append(responses, dispatchWithSensitive(c.Request.Context(), c, meta, rreq))
	}
	// 单条直接对象，批量数组（符合 JSON-RPC 2.0）。
	if len(responses) == 1 {
		c.JSON(http.StatusOK, responses[0])
	} else {
		c.JSON(http.StatusOK, responses)
	}
}

// buildContextMeta 从 gin.Context 构建 *rpc.ContextMeta。
// 复用 IdentityMiddleware 已识别的 principal(api.GetPrincipal)；若未识别则兜底调用
// api.IdentifyPrincipal。填充 principal、Permission(兼容)、User、各 UUID、token 等字段。
func buildContextMeta(c *gin.Context) *rpc.ContextMeta {
	// 优先读取中间件已识别的 principal；未识别时兜底自行识别(如 /api/rpc2 请求)。
	p := api.GetPrincipal(c)
	if p == nil {
		p = api.ResolvePrincipalAndCacheSession(c)
	}

	meta := &rpc.ContextMeta{
		Principal:  p,
		Permission: p.PrimaryRole(), // 兼容现有 handler 与 Dispatch
		RemoteIP:   c.ClientIP(),
		UserAgent:  c.GetHeader("User-Agent"),
	}

	// 根据主体类型填充具体字段。
	switch p.Type {
	case rpc.PrincipalUser:
		meta.UserUUID = p.UserUUID
		if session, err := c.Cookie("session_token"); err == nil && session != "" {
			meta.SessionToken = session
			if cached, ok := api.GetCachedSessionAuth(c, session); ok && cached.UserUUID == p.UserUUID {
				meta.User = cached.User
			} else if user, err := accounts.GetUserBySession(session); err == nil {
				meta.User = &user
				api.SetCachedSessionAuth(c, api.CachedSessionAuth{
					SessionToken: session,
					UserUUID:     user.UUID,
					User:         &user,
				})
			}
		}
	case rpc.PrincipalAgent:
		meta.ClientUUID = p.ClientUUID
		if auth := c.GetHeader("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			meta.ClientToken = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
	}

	// 临时分享访问许可。
	meta.TempShareValid = api.HasTempShareAccess(c)
	return meta
}
