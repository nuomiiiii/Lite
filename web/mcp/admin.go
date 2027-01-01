package mcp

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/database/auditlog"
	"github.com/nuomiiiii/lite/database/clients"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/pkg/config"
	"github.com/nuomiiiii/lite/pkg/rpc"
	"github.com/nuomiiiii/lite/web/api"
	"github.com/nuomiiiii/lite/web/api/remote"
	"github.com/nuomiiiii/lite/web/remotectl"
	"github.com/nuomiiiii/lite/web/security"
	"gorm.io/gorm"
)

func RegisterAdmin(g gin.IRouter) {
	g.GET("/mcp/settings", getSettings)
	g.POST("/mcp/settings", saveSettings)
	g.GET("/mcp/authorization-requests", listAuthorizationRequests)
	g.GET("/mcp/authorization-requests/:id", getAuthorizationRequest)
	g.POST("/mcp/authorization-requests/:id/approve", approveAuthorization)
	g.POST("/mcp/authorization-requests/:id/deny", denyAuthorization)
	g.GET("/mcp/leases", listLeases)
	g.GET("/mcp/leases/:id", getLease)
	g.POST("/mcp/leases/:id", updateLease)
	g.POST("/mcp/leases/:id/revoke", revokeLease)
	g.POST("/mcp/leases/revoke-all", revokeAllLeases)
	g.GET("/mcp/operations", listOperations)
	g.POST("/mcp/history/purge", purgeHistory)
}

func requireAdminSession(c *gin.Context) (*rpc.Principal, string, bool) {
	if !security.RemoteOriginAllowed(c.Request) {
		api.RespondError(c, http.StatusForbidden, "Remote origin is not allowed")
		return nil, "", false
	}
	principal := api.GetPrincipal(c)
	if principal == nil || principal.IsAPIKey || principal.Type == rpc.PrincipalAPIKey {
		api.RespondError(c, http.StatusForbidden, remotectl.ErrAPIKeyForbidden.Error())
		return nil, "", false
	}
	if principal.Type != rpc.PrincipalUser {
		api.RespondError(c, http.StatusForbidden, "MCP administration requires an administrator session")
		return nil, "", false
	}
	loginSession, _ := c.Cookie("session_token")
	if loginSession == "" {
		api.RespondError(c, http.StatusForbidden, "MCP administration requires an administrator session")
		return nil, "", false
	}
	return principal, loginSession, true
}

func getSettings(c *gin.Context) {
	if _, _, ok := requireAdminSession(c); !ok {
		return
	}
	settings := siteDurationSettings()
	api.RespondSuccess(c, gin.H{
		"allow_mcp":                    mcpEnabled(),
		"allow_remote_management":      remote.RemoteManagementEnabled(),
		"mcp_default_duration_minutes": settings.DefaultMinutes,
		"mcp_max_duration_minutes":     settings.MaxMinutes,
		"mcp_max_concurrency":          settings.MaxConcurrency,
		"endpoint":                     instanceResource(c),
		"hard_max_duration_minutes":    HardMaxDurationMinutes,
		"min_duration_minutes":         MinDurationMinutes,
	})
}

func saveSettings(c *gin.Context) {
	if _, _, ok := requireAdminSession(c); !ok {
		return
	}
	var body struct {
		AllowMCP       *bool `json:"allow_mcp"`
		DefaultMinutes any   `json:"mcp_default_duration_minutes"`
		MaxMinutes     any   `json:"mcp_max_duration_minutes"`
		MaxConcurrency any   `json:"mcp_max_concurrency"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		api.RespondError(c, http.StatusBadRequest, "invalid settings")
		return
	}
	current := siteDurationSettings()
	defaultMinutes := current.DefaultMinutes
	maxMinutes := current.MaxMinutes
	concurrency := current.MaxConcurrency
	if body.DefaultMinutes != nil {
		parsed, err := ParseDurationMinutes(body.DefaultMinutes)
		if err != nil {
			api.RespondError(c, http.StatusBadRequest, err.Error())
			return
		}
		defaultMinutes = parsed
	}
	if body.MaxMinutes != nil {
		parsed, err := ParseDurationMinutes(body.MaxMinutes)
		if err != nil {
			api.RespondError(c, http.StatusBadRequest, err.Error())
			return
		}
		maxMinutes = parsed
	}
	if body.MaxConcurrency != nil {
		switch typed := body.MaxConcurrency.(type) {
		case float64:
			if typed != float64(int(typed)) {
				api.RespondError(c, http.StatusBadRequest, "MCP concurrency must be between 1 and 16")
				return
			}
			concurrency = int(typed)
		case int:
			concurrency = typed
		case string:
			parsed, err := ParseDurationMinutes(typed)
			if err != nil {
				api.RespondError(c, http.StatusBadRequest, "MCP concurrency must be between 1 and 16")
				return
			}
			concurrency = parsed
		default:
			api.RespondError(c, http.StatusBadRequest, "MCP concurrency must be between 1 and 16")
			return
		}
		if concurrency < 1 || concurrency > MaxConcurrencyCap {
			api.RespondError(c, http.StatusBadRequest, "MCP concurrency must be between 1 and 16")
			return
		}
	}
	normalized, err := NormalizeSettings(defaultMinutes, maxMinutes, concurrency)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, "default duration must be between 1 minute and the site maximum")
		return
	}
	previousMCP := mcpEnabled()
	updates := map[string]any{
		config.MCPDefaultDurationMinKey: normalized.DefaultMinutes,
		config.MCPMaxDurationMinKey:     normalized.MaxMinutes,
		config.MCPMaxConcurrencyKey:     normalized.MaxConcurrency,
	}
	if body.AllowMCP != nil {
		updates[config.AllowMCPKey] = *body.AllowMCP
	}
	if err := config.SetMany(updates); err != nil {
		api.RespondError(c, http.StatusInternalServerError, err.Error())
		return
	}
	if body.AllowMCP != nil && previousMCP && !*body.AllowMCP {
		DrainMCPDelivery()
	}
	getSettings(c)
}

func listAuthorizationRequests(c *gin.Context) {
	if _, _, ok := requireAdminSession(c); !ok {
		return
	}
	rows, err := pendingAuthorizationRequests(time.Now().UTC(), maxPendingAuthGlobal+maxPendingUnreadyGlobal)
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, err.Error())
		return
	}
	items := make([]gin.H, 0, len(rows))
	for _, req := range rows {
		items = append(items, authorizationRequestJSON(req))
	}
	api.RespondSuccess(c, gin.H{"requests": items})
}

func pendingAuthorizationRequests(now time.Time, limit int) ([]models.MCPAuthorizationRequest, error) {
	queryLimit := 100
	if limit > queryLimit {
		queryLimit = limit
	}
	var rows []models.MCPAuthorizationRequest
	if err := database().Where("status = ? AND expires_at > ?", statusPending, now).
		Order("CASE WHEN code_challenge != '' THEN 0 ELSE 1 END ASC, created_at DESC").Limit(queryLimit).Find(&rows).Error; err != nil {
		return nil, err
	}
	fresh := make([]models.MCPAuthorizationRequest, 0, len(rows))
	for _, req := range rows {
		if req.ExpiresAt.After(now) {
			fresh = append(fresh, req)
		}
	}
	out := uniquePendingAuthorizationRequests(fresh)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func uniquePendingAuthorizationRequests(rows []models.MCPAuthorizationRequest) []models.MCPAuthorizationRequest {
	seen := make(map[string]struct{}, len(rows))
	out := make([]models.MCPAuthorizationRequest, 0, len(rows))
	for _, req := range rows {
		key := strings.Join([]string{
			req.ClientID,
			req.RedirectURI,
			req.State,
			req.CodeChallenge,
			req.CodeChallengeMethod,
			req.Resource,
			req.Scope,
		}, "\x1f")
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, req)
	}
	return out
}

func getAuthorizationRequest(c *gin.Context) {
	if _, _, ok := requireAdminSession(c); !ok {
		return
	}
	req, err := loadAuthRequest(c.Param("id"))
	if err != nil {
		api.RespondError(c, http.StatusNotFound, "authorization request not found")
		return
	}
	api.RespondSuccess(c, authorizationRequestJSON(req))
}

func authorizationRequestJSON(req models.MCPAuthorizationRequest) gin.H {
	client, _ := loadClient(req.ClientID)
	return gin.H{
		"id":           req.ID,
		"status":       req.Status,
		"client_id":    req.ClientID,
		"client_name":  client.ClientName,
		"redirect_uri": req.RedirectURI,
		"scope":        req.Scope,
		"resource":     req.Resource,
		"ready":        authorizationRequestReady(req),
		"expires_at":   req.ExpiresAt.UTC(),
	}
}

func approveAuthorization(c *gin.Context) {
	principal, loginSession, ok := requireAdminSession(c)
	if !ok {
		return
	}
	req, err := loadAuthRequest(c.Param("id"))
	if err != nil || req.Status != statusPending || !req.ExpiresAt.After(time.Now().UTC()) {
		api.RespondError(c, http.StatusNotFound, "authorization request not found")
		return
	}
	if !authorizationRequestReady(req) {
		api.RespondError(c, http.StatusConflict, "authorization request is not ready")
		return
	}
	var body struct {
		adminReauthorization
		TargetUUIDs     []string `json:"target_uuids"`
		AllNodes        bool     `json:"all_nodes"`
		DurationMinutes any      `json:"duration_minutes"`
		LongTerm        *bool    `json:"long_term"`
		Note            string   `json:"note"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		api.RespondError(c, http.StatusBadRequest, "invalid authorization request")
		return
	}
	if !reauthorizeAdmin(c, principal.UserUUID, body.adminReauthorization) {
		return
	}
	if !mcpEnabled() || !remote.RemoteManagementEnabled() {
		api.RespondError(c, http.StatusConflict, ErrMCPDisabled.Error())
		return
	}
	settings := siteDurationSettings()
	minutes, err := ParseDurationMinutes(body.DurationMinutes)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}
	minutes, err = ValidateLeaseDuration(minutes, settings.MaxMinutes)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}
	targets, err := validateTargetSelection(body.AllNodes, body.TargetUUIDs)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}
	// Atomically claim the pending request, verify lease capacity, create the
	// lease, and mint the authorization code inside one serialized transaction so
	// concurrent approve/deny calls can never double-issue leases.
	authorizeMu.Lock()
	var (
		lease   models.MCPLease
		code    string
		txErr   error
		txState int
	)
	now := time.Now().UTC()
	longTerm, expiresAt, err := authorizationPolicy(body.LongTerm, now, minutes)
	if err != nil {
		authorizeMu.Unlock()
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}
	leaseID, err := newID("ls_")
	if err != nil {
		authorizeMu.Unlock()
		api.RespondError(c, http.StatusInternalServerError, "failed to create authorization")
		return
	}
	familyID, err := newID("tf_")
	if err != nil {
		authorizeMu.Unlock()
		api.RespondError(c, http.StatusInternalServerError, "failed to create authorization")
		return
	}
	lease = models.MCPLease{
		ID:                     leaseID,
		OwnerUserUUID:          principal.UserUUID,
		OwnerLoginSessionHash:  accounts.SessionLookupKey(loginSession),
		OAuthClientID:          req.ClientID,
		AuthorizationRequestID: req.ID,
		TokenFamilyID:          familyID,
		TargetUUIDs:            encodeTargetUUIDs(targets),
		AllNodes:               body.AllNodes,
		Mode:                   modeFull,
		Note:                   strings.TrimSpace(body.Note),
		MaxConcurrency:         settings.MaxConcurrency,
		Status:                 statusActive,
		PolicyVersion:          PolicyVersion,
		LongTerm:               longTerm,
		CreatedAt:              now,
		ExpiresAt:              expiresAt,
	}
	txErr = database().Transaction(func(tx *gorm.DB) error {
		if err := expireUnredeemedApprovals(tx, now); err != nil {
			txState = http.StatusInternalServerError
			return err
		}
		claim := tx.Model(&models.MCPAuthorizationRequest{}).
			Where("id = ? AND status = ? AND expires_at > ?", req.ID, statusPending, now).
			Updates(map[string]any{
				"status":          statusActive,
				"owner_user_uuid": principal.UserUUID,
			})
		if claim.Error != nil {
			txState = http.StatusInternalServerError
			return claim.Error
		}
		if claim.RowsAffected == 0 {
			txState = http.StatusNotFound
			return errors.New("authorization request not found")
		}
		global, user, err := countActiveLeasesTx(tx, principal.UserUUID, now)
		if err != nil {
			txState = http.StatusInternalServerError
			return err
		}
		if global >= MaxActiveLeases || user >= MaxActiveLeasesPerUser {
			txState = http.StatusTooManyRequests
			return errors.New("too many active MCP authorizations")
		}
		if err := tx.Create(&lease).Error; err != nil {
			txState = http.StatusInternalServerError
			return err
		}
		issued, err := issueAuthorizationCodeTx(tx, lease, req, now)
		if err != nil {
			txState = http.StatusInternalServerError
			return err
		}
		code = issued
		return nil
	})
	if txErr == nil {
		delete(pendingAuthOwnerIP, req.ID)
	}
	authorizeMu.Unlock()
	if txErr != nil {
		if txState == 0 {
			txState = http.StatusInternalServerError
		}
		api.RespondError(c, txState, txErr.Error())
		return
	}
	redirect, _ := urlWithQuery(req.RedirectURI, "code", code, req.State)
	approveKey := "audit.mcp_approve"
	if lease.LongTerm {
		approveKey = "audit.mcp_approve_long"
	}
	auditlog.Event(c.ClientIP(), principal.UserUUID, "warn", approveKey, map[string]string{
		"id":         lease.ID,
		"expires_at": lease.ExpiresAt.UTC().Format(time.RFC3339),
	})
	api.RespondSuccess(c, gin.H{
		"lease_id":     lease.ID,
		"expires_at":   lease.ExpiresAt.UTC(),
		"redirect_uri": redirect,
	})
}

func denyAuthorization(c *gin.Context) {
	principal, loginSession, ok := requireAdminSession(c)
	if !ok {
		return
	}
	req, err := loadAuthRequest(c.Param("id"))
	if err != nil || req.Status != statusPending || !req.ExpiresAt.After(time.Now().UTC()) {
		api.RespondError(c, http.StatusNotFound, "authorization request not found")
		return
	}
	now := time.Now().UTC()
	authorizeMu.Lock()
	var lease models.MCPLease
	var notFound bool
	err = database().Transaction(func(tx *gorm.DB) error {
		created, createErr := recordDeniedAuthorization(tx, req, principal.UserUUID, accounts.SessionLookupKey(loginSession), now)
		if createErr != nil {
			if errors.Is(createErr, errAuthorizationRequestNotFound) {
				notFound = true
			}
			return createErr
		}
		lease = created
		return nil
	})
	if err == nil {
		delete(pendingAuthOwnerIP, req.ID)
	}
	authorizeMu.Unlock()
	if err != nil {
		if notFound {
			api.RespondError(c, http.StatusNotFound, "authorization request not found")
			return
		}
		api.RespondError(c, http.StatusInternalServerError, err.Error())
		return
	}
	redirect, _ := urlWithQuery(req.RedirectURI, "error", "access_denied", req.State)
	auditlog.Event(c.ClientIP(), principal.UserUUID, "warn", "audit.mcp_deny", map[string]string{"id": lease.ID})
	api.RespondSuccess(c, gin.H{
		"lease_id":     lease.ID,
		"redirect_uri": redirect,
	})
}

func purgeHistory(c *gin.Context) {
	if _, _, ok := requireAdminSession(c); !ok {
		return
	}
	deleted, err := purgeInactiveHistory(database(), time.Now().UTC())
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, err.Error())
		return
	}
	api.RespondSuccess(c, gin.H{"deleted": deleted})
}

func listLeases(c *gin.Context) {
	if _, _, ok := requireAdminSession(c); !ok {
		return
	}
	now := time.Now().UTC()
	leases, err := visibleAdminLeases(database(), now)
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, err.Error())
		return
	}
	items := make([]gin.H, 0, len(leases))
	for _, lease := range leases {
		if lease.Status == statusActive && !lease.ExpiresAt.After(now) {
			lease.Status = statusExpired
		}
		client, _ := loadClient(lease.OAuthClientID)
		ownerName := ""
		if owner, err := accounts.GetUserByUUID(lease.OwnerUserUUID); err == nil {
			ownerName = owner.Username
		}
		items = append(items, gin.H{
			"id":              lease.ID,
			"status":          lease.Status,
			"client_id":       lease.OAuthClientID,
			"client_name":     client.ClientName,
			"owner_username":  ownerName,
			"note":            lease.Note,
			"mode":            lease.Mode,
			"target_uuids":    parseTargetUUIDs(lease.TargetUUIDs),
			"all_nodes":       lease.AllNodes,
			"created_at":      lease.CreatedAt.UTC(),
			"expires_at":      lease.ExpiresAt.UTC(),
			"long_term":         lease.LongTerm,
			"revoked_at":        lease.RevokedAt,
			"revocation_reason": lease.RevocationReason,
			"max_concurrency":   lease.MaxConcurrency,
			"running":         runningOperationCount(lease.ID),
		})
	}
	api.RespondSuccess(c, gin.H{"leases": items})
}

func getLease(c *gin.Context) {
	if _, _, ok := requireAdminSession(c); !ok {
		return
	}
	var lease models.MCPLease
	if err := database().Where("id = ?", c.Param("id")).First(&lease).Error; err != nil {
		api.RespondError(c, http.StatusNotFound, "authorization not found")
		return
	}
	client, _ := loadClient(lease.OAuthClientID)
	api.RespondSuccess(c, gin.H{
		"id":              lease.ID,
		"status":          lease.Status,
		"client_name":     client.ClientName,
		"note":            lease.Note,
		"target_uuids":    parseTargetUUIDs(lease.TargetUUIDs),
		"all_nodes":       lease.AllNodes,
		"created_at":      lease.CreatedAt.UTC(),
		"expires_at":      lease.ExpiresAt.UTC(),
		"long_term":         lease.LongTerm,
		"revoked_at":        lease.RevokedAt,
		"revocation_reason": lease.RevocationReason,
		"max_concurrency":   lease.MaxConcurrency,
		"running":         runningOperationCount(lease.ID),
	})
}

func revokeLease(c *gin.Context) {
	if _, _, ok := requireAdminSession(c); !ok {
		return
	}
	var lease models.MCPLease
	if err := database().Where("id = ?", c.Param("id")).First(&lease).Error; err != nil {
		api.RespondError(c, http.StatusNotFound, "authorization not found")
		return
	}
	_ = revokeFamily(lease.TokenFamilyID, reasonRevoked)
	api.RespondSuccess(c, gin.H{"revoked": true})
}

func revokeAllLeases(c *gin.Context) {
	if _, _, ok := requireAdminSession(c); !ok {
		return
	}
	DrainMCPDelivery()
	api.RespondSuccess(c, gin.H{"revoked": true})
}

func listOperations(c *gin.Context) {
	if _, _, ok := requireAdminSession(c); !ok {
		return
	}
	maybeCompactOperationOutputs()
	now := time.Now().UTC()
	query := database().Model(&models.MCPOperation{}).
		Select(fmt.Sprintf("id, lease_id, agent_uuid, tool_name, state, exit_code, truncated, substr(output, 1, %d) AS output, created_at, started_at, finished_at", AdminOutputPreviewMax)).
		Where("created_at >= ?", adminHistoryCutoff(now)).
		Order("created_at DESC")
	if leaseID := strings.TrimSpace(c.Query("lease_id")); leaseID != "" {
		query = query.Where("lease_id = ?", leaseID)
	}
	if agentUUID := strings.TrimSpace(c.Query("agent_uuid")); agentUUID != "" {
		query = query.Where("agent_uuid = ?", agentUUID)
	}
	var ops []models.MCPOperation
	_ = query.Find(&ops).Error
	items := make([]gin.H, 0, len(ops))
	for _, op := range ops {
		items = append(items, gin.H{
			"id":          op.ID,
			"lease_id":    op.LeaseID,
			"agent_uuid":  op.AgentUUID,
			"tool_name":   op.ToolName,
			"state":       op.State,
			"exit_code":   op.ExitCode,
			"truncated":   op.Truncated,
			"preview":     clipText(op.Output, AdminOutputPreviewMax),
			"created_at":  op.CreatedAt.UTC(),
			"started_at":  op.StartedAt,
			"finished_at": op.FinishedAt,
		})
	}
	api.RespondSuccess(c, gin.H{"operations": items})
}

func loadAuthRequest(id string) (models.MCPAuthorizationRequest, error) {
	var req models.MCPAuthorizationRequest
	err := database().Where("id = ?", id).First(&req).Error
	return req, err
}

func validateTargets(ids []string) ([]string, error) {
	ids = compactStrings(ids)
	if len(ids) == 0 {
		return nil, errTool("select at least one node")
	}
	known, err := clients.GetClientsByUUIDs(ids)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		node, ok := known[id]
		if !ok {
			return nil, errTool("node not found: " + id)
		}
		if err := remote.AgentRemoteAllowed(node); err != nil {
			return nil, err
		}
		if !agentSupportsMCP(node) {
			return nil, ErrAgentUnsupported
		}
	}
	return ids, nil
}

func validateTargetSelection(allNodes bool, ids []string) ([]string, error) {
	if allNodes {
		// Store the policy, not a snapshot; future eligible nodes are included.
		return []string{}, nil
	}
	return validateTargets(ids)
}

func urlWithQuery(redirectURI, key, val, state string) (string, error) {
	parsed, err := parseRedirectURI(redirectURI)
	if err != nil {
		return "", err
	}
	query := parsed.Query()
	query.Set(key, val)
	if state != "" {
		query.Set("state", state)
	}
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

var ansiEscapePattern = regexp.MustCompile(`\x1b(?:[@-Z\\-_]|\[[0-?]*[ -/]*[@-~])`)

func stripANSI(value string) string {
	if value == "" {
		return value
	}
	return strings.ReplaceAll(ansiEscapePattern.ReplaceAllString(value, ""), "\r", "")
}

func clipText(value string, max int) string {
	value = strings.TrimSpace(stripANSI(value))
	if max <= 0 || utf8.RuneCountInString(value) <= max {
		return value
	}
	return string([]rune(value)[:max])
}
