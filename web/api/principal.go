package api

// principal.go
// 统一身份识别。IdentifyPrincipal 是全局唯一的主体识别入口,替代此前散落在
// IdentityMiddleware / transport.detectPermissionGroup / transport.buildContextMeta
// 三处的重复逻辑。识别优先级:API Key > Session(用户) > Client Token(agent) > 匿名。

import (
	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/pkg/rpc"
)

// principalContextKey 是 principal 在 gin.Context 中的存储键。
const principalContextKey = "principal"

// IdentifyPrincipal 识别当前请求的调用主体。不写入任何状态,可安全多次调用。
// 识别优先级与历史 IdentityMiddleware 一致:API Key > Session > Client Token > 匿名。
func IdentifyPrincipal(c *gin.Context) *rpc.Principal {
	// 1. API Key(Authorization: Bearer <key>)
	if isApiKeyValid(c.GetHeader("Authorization")) {
		return rpc.NewAPIKeyPrincipal()
	}

	// 2. Session(管理员用户)
	if session, err := c.Cookie("session_token"); err == nil && session != "" {
		if uuid, err := accounts.GetSession(session); err == nil && uuid != "" {
			if _, uerr := accounts.GetUserByUUID(uuid); uerr == nil {
				return rpc.NewUserPrincipal(uuid)
			}
			return rpc.NewAnonymousPrincipal()
		}
	}

	// 3. Client Token(agent 客户端)
	if token := extractClientToken(c); token != "" {
		if uuid, err := checkTokenAndGetUUID(token); err == nil && uuid != "" {
			return rpc.NewAgentPrincipal(uuid)
		}
	}

	// 4. 匿名访客
	return rpc.NewAnonymousPrincipal()
}

// WebSocketPrincipalValid rechecks the credentials granted at the handshake.
// A connection cannot switch identities when one of several credentials expires.
func WebSocketPrincipalValid(c *gin.Context, initial *rpc.Principal) bool {
	if initial == nil {
		return false
	}
	switch initial.Type {
	case rpc.PrincipalAnonymous:
		return true
	case rpc.PrincipalUser:
		session, _ := c.Cookie("session_token")
		return accounts.SessionStillValid(initial.UserUUID, session)
	case rpc.PrincipalAPIKey, rpc.PrincipalAgent:
		current := IdentifyPrincipal(c)
		return current.Type == initial.Type && current.ClientUUID == initial.ClientUUID
	default:
		return false
	}
}

// SetPrincipal 将已识别的主体写入 gin.Context,供下游(RPC 边界等)复用。
func SetPrincipal(c *gin.Context, p *rpc.Principal) {
	c.Set(principalContextKey, p)
}

// GetPrincipal 读取已识别的主体;若中间件未运行则返回 nil。
func GetPrincipal(c *gin.Context) *rpc.Principal {
	if v, ok := c.Get(principalContextKey); ok {
		if p, ok := v.(*rpc.Principal); ok {
			return p
		}
	}
	return nil
}
