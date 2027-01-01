package remote

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/database/auditlog"
	"github.com/nuomiiiii/lite/database/clients"
	"github.com/nuomiiiii/lite/pkg/rpc"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	"github.com/nuomiiiii/lite/utils"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
	"github.com/nuomiiiii/lite/web/api"
	"github.com/nuomiiiii/lite/web/passkey"
	"github.com/nuomiiiii/lite/web/remotectl"
)

type browserAuthorization struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Ticket    string `json:"ticket"`
}

type cancelSessionRequest struct {
	SessionID string `json:"session_id" binding:"required"`
}

type revokeGrantRequest struct {
	Grant string `json:"grant"`
}

func (authorization browserAuthorization) valid() bool {
	return authorization.Type == "auth" && authorization.SessionID != "" && authorization.Ticket != ""
}

func CreateSession(c *gin.Context) {
	noStore(c)
	if !rejectIfRemoteOriginDenied(c) {
		return
	}
	principal := api.GetPrincipal(c)
	if principal == nil || principal.Type != rpc.PrincipalUser {
		api.RespondError(c, http.StatusForbidden, "Remote control requires an administrator session")
		return
	}
	loginSession, _ := c.Cookie("session_token")
	if loginSession == "" {
		api.RespondError(c, http.StatusForbidden, "Remote control requires an administrator session")
		return
	}
	var request struct {
		UUID     string `json:"uuid" binding:"required"`
		Grant    string `json:"grant"`
		PageID   string `json:"page_id"`
		StartDir string `json:"start_dir"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		api.RespondError(c, http.StatusBadRequest, "Client UUID is required")
		return
	}
	startDir := sanitizeRemoteStartDir(request.StartDir)
	if request.Grant == "" {
		respondGrantError(c, remotectl.ErrGrantRequired)
		return
	}
	client, err := clients.GetClientByUUID(request.UUID)
	if err != nil {
		api.RespondError(c, http.StatusNotFound, "Client not found")
		return
	}
	if !agent_runtime.IsAgentOnline(request.UUID) {
		api.RespondError(c, http.StatusConflict, "Client is offline")
		return
	}
	if err := ensureRemoteAllowed(client); err != nil {
		api.RespondError(c, remotePolicyStatus(err), err.Error())
		return
	}
	if err := peekRemoteSessionAdmission(loginSession, request.UUID); err != nil {
		respondCreateSessionAdmissionError(c, err, "", time.Time{})
		return
	}
	nextGrant, grantExpires, err := remotectl.ConsumeAndRotateGrant(request.Grant, principal.UserUUID, loginSession, remotectl.ScopeRemote, request.PageID)
	if err != nil {
		respondGrantError(c, err)
		return
	}

	now := time.Now()
	session := &remoteSession{
		ID:            utils.GenerateRandomString(32),
		UUID:          request.UUID,
		UserUUID:      principal.UserUUID,
		LoginSession:  accounts.SessionLookupKey(loginSession),
		RequesterIP:   c.ClientIP(),
		BrowserTicket: utils.GenerateRandomString(32),
		AgentTicket:   utils.GenerateRandomString(32),
		StartDir:      startDir,
		CreatedAt:     now,
		ExpiresAt:     now.Add(pendingSessionTTL),
		LastActivity:  now,
	}
	if session.ID == "" || session.BrowserTicket == "" || session.AgentTicket == "" {
		respondCreateSessionError(c, http.StatusInternalServerError, "Failed to create secure remote session", nextGrant, grantExpires)
		return
	}
	if err := putSessionUnderDeliveryGate(session); err != nil {
		respondCreateSessionAdmissionError(c, err, nextGrant, grantExpires)
		return
	}
	auditlog.Event(session.RequesterIP, session.UserUUID, "terminal", "audit.remote_request", map[string]string{"name": clients.DisplayName(request.UUID)})
	time.AfterFunc(pendingSessionTTL, func() {
		session.mu.Lock()
		pending := session.StartedAt.IsZero()
		session.mu.Unlock()
		if pending {
			deleteSession(session.ID)
		}
	})
	api.RespondSuccess(c, gin.H{
		"session_id":     session.ID,
		"browser_ticket": session.BrowserTicket,
		"expires_at":     session.ExpiresAt.UTC(),
		"next_grant":     nextGrant,
		"grant_expires":  grantExpires.UTC(),
	})
}

func Authorize(c *gin.Context) {
	noStore(c)
	if !rejectIfRemoteOriginDenied(c) {
		return
	}
	principal := api.GetPrincipal(c)
	if principal == nil || principal.IsAPIKey || principal.Type == rpc.PrincipalAPIKey {
		api.RespondError(c, http.StatusForbidden, remotectl.ErrAPIKeyForbidden.Error())
		return
	}
	if principal.Type != rpc.PrincipalUser {
		api.RespondError(c, http.StatusForbidden, "Remote control requires an administrator session")
		return
	}
	loginSession, _ := c.Cookie("session_token")
	if loginSession == "" {
		api.RespondError(c, http.StatusForbidden, "Remote control requires an administrator session")
		return
	}
	var request struct {
		Password   string          `json:"password"`
		OTP        string          `json:"otp"`
		TwoFA      string          `json:"2fa_code"`
		CeremonyID string          `json:"ceremony_id"`
		Credential json.RawMessage `json:"credential"`
		Scope      string          `json:"scope"`
		PageID     string          `json:"page_id"`
	}
	_ = c.ShouldBindJSON(&request)
	otp := request.OTP
	if otp == "" {
		otp = request.TwoFA
	}
	scope := request.Scope
	if scope == "" {
		scope = remotectl.ScopeRemote
	}
	confirmedEpoch := accounts.UserSecurityEpoch(principal.UserUUID)
	var err error
	if len(request.Credential) > 0 || request.CeremonyID != "" {
		err = remotectl.ReauthorizePasskey(principal.UserUUID, c.ClientIP(), func() error {
			return passkey.FinishUserAssertion(c, principal.UserUUID, request.CeremonyID, request.Credential)
		})
	} else {
		err = remotectl.Reauthorize(principal.UserUUID, request.Password, otp, c.ClientIP())
	}
	if err != nil {
		respondGrantError(c, err)
		return
	}
	grant, expires, err := remotectl.IssueGrantAtEpoch(principal.UserUUID, loginSession, scope, request.PageID, confirmedEpoch)
	if err != nil {
		respondGrantError(c, err)
		return
	}
	api.RespondSuccess(c, gin.H{
		"grant":      grant,
		"expires_at": expires.UTC(),
		"scope":      scope,
	})
}

func RevokeGrant(c *gin.Context) {
	noStore(c)
	if !rejectIfRemoteOriginDenied(c) {
		return
	}
	principal := api.GetPrincipal(c)
	if principal == nil || principal.Type != rpc.PrincipalUser {
		api.RespondError(c, http.StatusForbidden, "Remote control requires an administrator session")
		return
	}
	var request revokeGrantRequest
	_ = c.ShouldBindJSON(&request)
	remotectl.RevokeGrant(request.Grant)
	api.RespondSuccess(c, gin.H{"revoked": true})
}

func CancelSession(c *gin.Context) {
	noStore(c)
	if !rejectIfRemoteOriginDenied(c) {
		return
	}
	principal := api.GetPrincipal(c)
	if principal == nil || principal.Type != rpc.PrincipalUser {
		api.RespondError(c, http.StatusForbidden, "Remote control requires an administrator session")
		return
	}
	var request cancelSessionRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		api.RespondError(c, http.StatusBadRequest, "Remote session ID is required")
		return
	}
	loginSession, _ := c.Cookie("session_token")
	if loginSession == "" || !deleteOwnedSession(request.SessionID, principal.UserUUID, loginSession) {
		api.RespondError(c, http.StatusNotFound, "Remote session not found")
		return
	}
	api.RespondSuccess(c, gin.H{"released": true})
}

func ConnectBrowser(c *gin.Context) {
	if !rejectIfRemoteOriginDenied(c) {
		return
	}
	principal := api.GetPrincipal(c)
	loginSession, _ := c.Cookie("session_token")
	if principal == nil || principal.Type != rpc.PrincipalUser || loginSession == "" {
		api.RespondError(c, http.StatusNotFound, "Remote session not found")
		return
	}
	conn, err := api.UpgradeWebSocket(c, api.RequireRemoteBrowserOrigin)
	if err != nil {
		return
	}
	conn.SetReadLimit(remoteReadLimit)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var auth browserAuthorization
	if err := conn.ReadJSON(&auth); err != nil || !auth.valid() {
		_ = conn.Close()
		return
	}
	session := getSession(auth.SessionID)
	if session == nil || principal.UserUUID != session.UserUUID ||
		accounts.SessionLookupKey(loginSession) != session.LoginSession ||
		time.Now().After(session.ExpiresAt) {
		_ = conn.WriteJSON(gin.H{"type": "remote.error", "message": "Remote session authorization failed"})
		_ = conn.Close()
		return
	}

	valid := session.attachBrowser(auth.Ticket, conn, time.Now())
	if !valid {
		_ = conn.WriteJSON(gin.H{"type": "remote.error", "message": "Remote session authorization failed"})
		_ = conn.Close()
		return
	}
	agentTicket := session.pendingAgentTicket()
	_ = conn.SetReadDeadline(time.Time{})
	_ = conn.WriteJSON(gin.H{"type": "remote.status", "status": "waiting"})
	params := v2.RemoteRequestParams{RequestID: session.ID, Ticket: agentTicket, StartDir: session.StartDir}
	if err := dispatchRemoteRequest(session.UUID, params); err != nil {
		_ = conn.WriteJSON(gin.H{"type": "remote.error", "message": err.Error()})
		deleteSession(session.ID)
	}
}

func dispatchRemoteRequest(uuid string, params v2.RemoteRequestParams) error {
	var dispatchErr error
	var flushExpired func()
	accepted := agent_runtime.GuardRemoteDelivery(RemoteManagementEnabled, func() {
		dispatchErr, flushExpired = enqueueOrSendRemoteRequest(uuid, params)
	})
	if flushExpired != nil {
		flushExpired()
	}
	if !accepted {
		return errRemoteManagementDisabled
	}
	return dispatchErr
}

func enqueueOrSendRemoteRequest(uuid string, params v2.RemoteRequestParams) (error, func()) {
	if conn := agent_runtime.GetConnectedClient(uuid); conn != nil {
		payload := v2.Request{JSONRPC: v2.Version, Method: v2.MethodAgentRemote, Params: params}
		if conn.WriteJSON(payload) == nil {
			return nil, nil
		}
	}
	if !agent_runtime.IsAgentOnline(uuid) {
		return errRemoteClientOffline, nil
	}
	event, flushExpired := agent_runtime.EnqueueV2EventDeferred(uuid, v2.MethodAgentRemote, params)
	if event.ID == "" {
		return errRemoteQueueFull, flushExpired
	}
	return nil, flushExpired
}

func putSessionUnderDeliveryGate(session *remoteSession) error {
	var putErr error
	accepted := agent_runtime.GuardRemoteDelivery(RemoteManagementEnabled, func() {
		if session.mcp && !mcpTerminalAuthorizationValid(session) {
			putErr = errors.New("MCP authorization is no longer valid for this node")
			return
		}
		putErr = putSession(session)
	})
	if !accepted {
		return errRemoteManagementDisabled
	}
	return putErr
}

func noStore(c *gin.Context) {
	c.Header("Cache-Control", "no-store, private")
}

func sanitizeRemoteStartDir(raw string) string {
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || r == '\u2028' || r == '\u2029' {
			return ""
		}
	}
	dir := strings.TrimSpace(raw)
	if dir == "" || len(dir) > 1024 {
		return ""
	}
	// Reject UNC / network share / device paths (e.g. \\server\share, //server/share,
	// /\server\share, \/server/share) so opening a terminal on Windows cannot trigger
	// outbound SMB authentication or open NT devices.
	if strings.HasPrefix(dir, `\\`) || strings.HasPrefix(dir, "//") ||
		strings.HasPrefix(dir, `/\`) || strings.HasPrefix(dir, `\/`) {
		return ""
	}
	if strings.HasPrefix(dir, "/") {
		if strings.Contains(dir, `\`) {
			return ""
		}
		return dir
	}
	if len(dir) >= 3 &&
		((dir[0] >= 'a' && dir[0] <= 'z') || (dir[0] >= 'A' && dir[0] <= 'Z')) &&
		dir[1] == ':' && (dir[2] == '\\' || dir[2] == '/') {
		return dir
	}
	return ""
}

func rotatedGrantData(nextGrant string, grantExpires time.Time) gin.H {
	if nextGrant == "" {
		return nil
	}
	return gin.H{
		"next_grant":    nextGrant,
		"grant_expires": grantExpires.UTC(),
	}
}

func respondCreateSessionError(c *gin.Context, status int, message, nextGrant string, grantExpires time.Time) {
	api.Respond(c, status, "error", message, rotatedGrantData(nextGrant, grantExpires))
}

func respondCreateSessionAdmissionError(c *gin.Context, err error, nextGrant string, grantExpires time.Time) {
	switch {
	case errors.Is(err, errRemoteManagementDisabled):
		respondCreateSessionError(c, remotePolicyStatus(err), err.Error(), nextGrant, grantExpires)
	case errors.Is(err, errRemoteSessionLimit), errors.Is(err, errLoginSessionLimit):
		respondCreateSessionError(c, http.StatusTooManyRequests, "远程会话数量已满，请关闭不用的终端后重试", nextGrant, grantExpires)
	default:
		respondCreateSessionError(c, http.StatusConflict, err.Error(), nextGrant, grantExpires)
	}
}

func respondGrantError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, remotectl.ErrRateLimited), accounts.IsPasswordBusy(err):
		api.RespondError(c, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, remotectl.ErrAPIKeyForbidden), errors.Is(err, remotectl.ErrSSOReauth):
		api.RespondError(c, http.StatusForbidden, err.Error())
	default:
		api.RespondError(c, http.StatusUnauthorized, err.Error())
	}
}
