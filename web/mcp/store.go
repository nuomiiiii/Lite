package mcp

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/models"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	"github.com/nuomiiiii/lite/web/api/remote"
	"github.com/nuomiiiii/lite/web/remotectl"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	statusPending = "pending"
	statusActive  = "active"
	statusRevoked = "revoked"
	statusExpired = "expired"
	statusDenied  = "denied"

	kindAccess  = "access"
	kindRefresh = "refresh"
	kindCode    = "code"

	opAccepted        = "accepted"
	opRunning         = "running"
	opSucceeded       = "succeeded"
	opFailed          = "failed"
	opCancelRequested = "cancel_requested"
	opCancelled       = "cancelled"
	opExpired         = "expired"
	opUnknown         = "unknown"

	reasonRestart      = "server_restart"
	reasonRevoked      = "revoked"
	reasonUserSecurity = "user_security"

	adminHistoryRetention    = 3 * 24 * time.Hour
	operationOutputRetention = 15 * time.Minute
	outputCompactMinInterval = time.Minute
	reasonLoginRevoked       = "login_session"
	reasonMCPOff             = "mcp_disabled"
	reasonRemoteOff          = "remote_disabled"
	reasonRefreshReuse       = "refresh_reuse"
	reasonCodeUnredeemed     = "code_unredeemed"
)

var (
	database = dbcore.GetDBInstance

	outputCompactMu   sync.Mutex
	lastOutputCompact time.Time
)

func validateMCPTerminalLease(leaseID, userUUID, nodeUUID string) bool {
	lease, flushes, err := loadLiveLeaseDeferred(leaseID, time.Now().UTC())
	if len(flushes) > 0 {
		// mcpTerminalAuthorizationValid may run inside agent.GuardRemoteDelivery,
		// so flush expired-event persistence asynchronously rather than under
		// remoteDeliveryMu.
		go flushDeferredCallbacks(flushes)
	}
	return err == nil && lease.OwnerUserUUID == userUUID && leaseContainsNode(lease, nodeUUID)
}

func init() {
	remote.SetMCPTerminalLeaseValidator(validateMCPTerminalLease)
	accounts.AddUserSecurityListener(RevokeUser)
	remotectl.AddRevokeAllListener(func() {
		cancelAllTransfers(transferStateRevoked, "remote management disabled")
		flushes, _ := revokeActiveLeasesDeferred("", "", reasonRemoteOff)
		if len(flushes) > 0 {
			// remotectl.RevokeAll runs inside agent.DrainRemoteDelivery, so flush
			// expired-event persistence asynchronously rather than under remoteDeliveryMu.
			go flushDeferredCallbacks(flushes)
		}
	})
	remotectl.AddRevokeLoginListener(func(loginSession string) {
		_ = revokeActiveLeases("", accounts.SessionLookupKey(loginSession), reasonLoginRevoked)
	})
}

func InvalidateActiveLeases() error {
	// Transfer sessions and their temporary files do not survive a restart,
	// even for grants that remain active. A remote commit may have occurred.
	db := database()
	interrupted := db.Model(&models.MCPOperation{}).
		Where("tool_name IN ? AND finished_at IS NULL AND state IN ?", []string{"file.transfer.upload", "file.transfer.download"}, []string{opAccepted, opRunning, opCancelRequested}).
		Updates(map[string]any{"state": opUnknown, "finished_at": time.Now().UTC(), "exit_code": -1, "output": "file transfer interrupted by server restart"})
	return errors.Join(interrupted.Error, normalizeLongTermFlags(db), revokeActiveLeases("", "", reasonRestart))
}

func RevokeUser(userUUID string) {
	_ = revokeActiveLeases(userUUID, "", reasonUserSecurity)
}

func RevokeAllActive(reason string) error {
	if reason == "" {
		reason = reasonRevoked
	}
	return revokeActiveLeases("", "", reason)
}

func revokeActiveLeases(userUUID, loginHash, reason string) error {
	flushes, err := revokeActiveLeasesDeferred(userUUID, loginHash, reason)
	flushDeferredCallbacks(flushes)
	return err
}

func revokeActiveLeasesDeferred(userUUID, loginHash, reason string) ([]func(), error) {
	db := database()
	now := time.Now().UTC()
	query := db.Model(&models.MCPLease{}).Where("status = ? AND revoked_at IS NULL", statusActive)
	if reason == reasonRestart || reason == reasonLoginRevoked {
		query = query.Where("COALESCE(long_term, ?) = ?", false, false)
	}
	if userUUID != "" {
		query = query.Where("owner_user_uuid = ?", userUUID)
	}
	if loginHash != "" {
		query = query.Where("owner_login_session_hash = ?", loginHash)
	}
	var leases []models.MCPLease
	if err := query.Find(&leases).Error; err != nil {
		return nil, err
	}
	if len(leases) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(leases))
	families := make([]string, 0, len(leases))
	var flushes []func()
	for _, lease := range leases {
		ids = append(ids, lease.ID)
		families = append(families, lease.TokenFamilyID)
		remote.CloseMCPLeaseSessions(lease.ID)
		flushes = append(flushes, cancelLeaseOperationsDeferred(lease.ID)...)
	}
	if err := db.Model(&models.MCPLease{}).Where("id IN ?", ids).Updates(map[string]any{
		"status":            statusRevoked,
		"revoked_at":        now,
		"revocation_reason": reason,
	}).Error; err != nil {
		return flushes, err
	}
	_ = compactLeaseOperationOutputs(db, ids...)
	err := db.Model(&models.MCPToken{}).Where("family_id IN ?", families).Updates(map[string]any{
		"used":       true,
		"expires_at": now,
	}).Error
	return flushes, err
}

func parseTargetUUIDs(raw string) []string {
	var ids []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &ids); err != nil {
		return compactStrings(strings.Split(raw, ","))
	}
	return compactStrings(ids)
}

func encodeTargetUUIDs(ids []string) string {
	return encodeJSONList(ids)
}

func leaseLive(lease models.MCPLease, now time.Time) bool {
	if lease.Status != statusActive || lease.RevokedAt != nil {
		return false
	}
	return lease.ExpiresAt.After(now)
}

func loadLiveLease(id string, now time.Time) (models.MCPLease, error) {
	lease, flushes, err := loadLiveLeaseDeferred(id, now)
	flushDeferredCallbacks(flushes)
	return lease, err
}

func loadLiveLeaseDeferred(id string, now time.Time) (models.MCPLease, []func(), error) {
	var lease models.MCPLease
	if err := database().Where("id = ?", id).First(&lease).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.MCPLease{}, nil, ErrLeaseInactive
		}
		return models.MCPLease{}, nil, err
	}
	if !leaseLive(lease, now) {
		if lease.Status == statusActive && !lease.ExpiresAt.After(now) {
			_ = database().Model(&lease).Updates(map[string]any{
				"status":            statusExpired,
				"revocation_reason": statusExpired,
			}).Error
			_ = compactLeaseOperationOutputs(database(), lease.ID)
		}
		return models.MCPLease{}, nil, ErrLeaseInactive
	}
	if lease.LongTerm {
		exists, err := longTermOwnerLookup(lease.OwnerUserUUID)
		if err != nil {
			return models.MCPLease{}, nil, err
		}
		if !exists {
			flushes, _ := revokeActiveLeasesDeferred(lease.OwnerUserUUID, "", reasonUserSecurity)
			return models.MCPLease{}, flushes, ErrLeaseInactive
		}
	} else if !accounts.SessionStillValid(lease.OwnerUserUUID, lease.OwnerLoginSessionHash) {
		flushes, _ := revokeActiveLeasesDeferred(lease.OwnerUserUUID, lease.OwnerLoginSessionHash, reasonLoginRevoked)
		return models.MCPLease{}, flushes, ErrLeaseInactive
	}
	return lease, nil, nil
}

func leaseContainsNode(lease models.MCPLease, uuid string) bool {
	uuid = strings.TrimSpace(uuid)
	if uuid == "" {
		return false
	}
	if lease.AllNodes {
		return true
	}
	for _, item := range parseTargetUUIDs(lease.TargetUUIDs) {
		if item == uuid {
			return true
		}
	}
	return false
}

func agentSupportsMCP(client models.Client) bool {
	return client.RemoteControlEnabled && client.MCPFull && client.MCPFullVersion >= v2.MCPFullVersion
}

func agentSupportsMCPTransfer(client models.Client) bool {
	return agentSupportsMCP(client) && client.MCPFullVersion >= v2.MCPFileTransferVersion
}

func countActiveLeases(userUUID string) (global int, user int, err error) {
	return countActiveLeasesTx(database(), userUUID, time.Now().UTC())
}

func countActiveLeasesTx(db *gorm.DB, userUUID string, now time.Time) (global int, user int, err error) {
	var globalCount int64
	if err = db.Model(&models.MCPLease{}).
		Where("status = ? AND expires_at > ? AND revoked_at IS NULL", statusActive, now).
		Count(&globalCount).Error; err != nil {
		return 0, 0, err
	}
	var userCount int64
	if err = db.Model(&models.MCPLease{}).
		Where("status = ? AND expires_at > ? AND revoked_at IS NULL AND owner_user_uuid = ?", statusActive, now, userUUID).
		Count(&userCount).Error; err != nil {
		return 0, 0, err
	}
	return int(globalCount), int(userCount), nil
}

func saveClient(client models.MCPClient) error {
	return database().Clauses(clause.OnConflict{
		UpdateAll: true,
	}).Create(&client).Error
}

func loadClient(id string) (models.MCPClient, error) {
	var client models.MCPClient
	err := database().Where("client_id = ?", id).First(&client).Error
	return client, err
}

func adminHistoryCutoff(now time.Time) time.Time {
	return now.Add(-adminHistoryRetention)
}

// CleanupHistory drops MCP authorizations, operations, tokens, and pending
// requests older than the 3-day admin history window.
func CleanupHistory() error {
	return cleanupHistory(database(), time.Now().UTC())
}

// expireUnredeemedApprovals retires approvals that were granted but never
// redeemed: the lease is still active, a correctly bound authorization code has
// expired, and there is no remaining access/refresh token or operation evidence. Such a lease can
// never yield a usable credential, but it keeps consuming authorization
// capacity, so it is reported as expired instead of silently holding an active
// slot. Families whose code row was already compacted out of history are left
// untouched: no evidence is left to separate them from a live grant.
func expireUnredeemedApprovals(db *gorm.DB, now time.Time) error {
	if db == nil || !db.Migrator().HasTable(&models.MCPLease{}) || !db.Migrator().HasTable(&models.MCPToken{}) {
		return nil
	}
	return db.Exec(`
		UPDATE mcp_leases
		SET status = ?, revocation_reason = ?
		WHERE status = ?
			AND revoked_at IS NULL
			AND expires_at > ?
			AND EXISTS (
				SELECT 1 FROM mcp_tokens code_row
				WHERE code_row.family_id = mcp_leases.token_family_id
					AND code_row.lease_id = mcp_leases.id
					AND code_row.client_id = mcp_leases.o_auth_client_id
					AND code_row.kind = ?
					AND code_row.expires_at <= ?
			)
			AND NOT EXISTS (
				SELECT 1 FROM mcp_tokens issued
				WHERE (issued.family_id = mcp_leases.token_family_id
					OR issued.lease_id = mcp_leases.id)
					AND issued.kind IN (?, ?)
			)
			AND NOT EXISTS (
				SELECT 1 FROM mcp_operations op
				WHERE op.lease_id = mcp_leases.id
			)
	`, statusExpired, reasonCodeUnredeemed, statusActive, now, kindCode, now, kindAccess, kindRefresh).Error
}

func purgeInactiveHistory(db *gorm.DB, now time.Time) (int, error) {
	if err := expireUnredeemedApprovals(db, now); err != nil {
		return 0, err
	}
	var leases []models.MCPLease
	if err := db.Where(
		"status IN ? OR (status = ? AND expires_at <= ?)",
		[]string{statusDenied, statusExpired, statusRevoked},
		statusActive,
		now,
	).Find(&leases).Error; err != nil {
		return 0, err
	}
	ids := make([]string, 0, len(leases))
	families := make([]string, 0, len(leases))
	for _, lease := range leases {
		if leaseLive(lease, now) {
			continue
		}
		ids = append(ids, lease.ID)
		families = append(families, lease.TokenFamilyID)
		remote.CloseMCPLeaseSessions(lease.ID)
	}
	if len(ids) > 0 {
		if err := db.Where("lease_id IN ?", ids).Delete(&models.MCPOperation{}).Error; err != nil {
			return 0, err
		}
		if err := db.Where("lease_id IN ?", ids).Delete(&models.MCPToken{}).Error; err != nil {
			return 0, err
		}
		if err := db.Where("family_id IN ?", families).Delete(&models.MCPToken{}).Error; err != nil {
			return 0, err
		}
		if err := db.Where("id IN ?", ids).Delete(&models.MCPLease{}).Error; err != nil {
			return 0, err
		}
	}
	if err := db.Where("status = ? OR (status = ? AND expires_at <= ?)", statusDenied, statusPending, now).Delete(&models.MCPAuthorizationRequest{}).Error; err != nil {
		return 0, err
	}
	_ = pruneUnusedMCPClients(db, now)
	if err := compactStaleOperationOutputs(db, now); err != nil {
		return len(ids), err
	}
	return len(ids), nil
}

var errAuthorizationRequestNotFound = errors.New("authorization request not found")

func recordDeniedAuthorization(db *gorm.DB, req models.MCPAuthorizationRequest, ownerUUID, loginHash string, now time.Time) (models.MCPLease, error) {
	claim := db.Model(&models.MCPAuthorizationRequest{}).
		Where("id = ? AND status = ? AND expires_at > ?", req.ID, statusPending, now).
		Updates(map[string]any{
			"status":          statusDenied,
			"owner_user_uuid": ownerUUID,
		})
	if claim.Error != nil {
		return models.MCPLease{}, claim.Error
	}
	if claim.RowsAffected == 0 {
		return models.MCPLease{}, errAuthorizationRequestNotFound
	}
	leaseID, err := newID("ls_")
	if err != nil {
		return models.MCPLease{}, err
	}
	familyID, err := newID("tf_")
	if err != nil {
		return models.MCPLease{}, err
	}
	lease := models.MCPLease{
		ID:                     leaseID,
		OwnerUserUUID:          ownerUUID,
		OwnerLoginSessionHash:  loginHash,
		OAuthClientID:          req.ClientID,
		AuthorizationRequestID: req.ID,
		TokenFamilyID:          familyID,
		TargetUUIDs:            encodeTargetUUIDs(nil),
		Mode:                   modeFull,
		MaxConcurrency:         0,
		Status:                 statusDenied,
		PolicyVersion:          PolicyVersion,
		CreatedAt:              now,
		ExpiresAt:              now,
		RevocationReason:       statusDenied,
	}
	if err := db.Create(&lease).Error; err != nil {
		return models.MCPLease{}, err
	}
	return lease, nil
}

func cleanupHistory(db *gorm.DB, now time.Time) error {
	if err := expireUnredeemedApprovals(db, now); err != nil {
		return err
	}
	cutoff := adminHistoryCutoff(now)
	if err := db.Where("created_at < ?", cutoff).Delete(&models.MCPOperation{}).Error; err != nil {
		return err
	}
	if err := db.Where("created_at < ?", cutoff).Delete(&models.MCPAuthorizationRequest{}).Error; err != nil {
		return err
	}
	var leases []models.MCPLease
	if err := db.Where("created_at < ?", cutoff).Find(&leases).Error; err != nil {
		return err
	}
	ids := make([]string, 0, len(leases))
	families := make([]string, 0, len(leases))
	for _, lease := range leases {
		if leaseLive(lease, now) {
			continue
		}
		ids = append(ids, lease.ID)
		families = append(families, lease.TokenFamilyID)
		remote.CloseMCPLeaseSessions(lease.ID)
	}
	if len(ids) > 0 {
		if err := db.Where("lease_id IN ?", ids).Delete(&models.MCPToken{}).Error; err != nil {
			return err
		}
		if err := db.Where("family_id IN ?", families).Delete(&models.MCPToken{}).Error; err != nil {
			return err
		}
		if err := db.Where("id IN ?", ids).Delete(&models.MCPLease{}).Error; err != nil {
			return err
		}
	}
	if err := db.Where("created_at < ? AND (used = ? OR expires_at <= ?)", cutoff, true, now).Delete(&models.MCPToken{}).Error; err != nil {
		return err
	}
	if err := compactStaleOperationOutputs(db, now); err != nil {
		return err
	}
	return pruneUnusedMCPClients(db, now)
}

func deleteUnusedMCPClients(db *gorm.DB, now time.Time, createdBefore *time.Time, limit int) error {
	if db == nil || !db.Migrator().HasTable(&models.MCPClient{}) {
		return nil
	}
	query := `
		SELECT client_id FROM mcp_clients
		WHERE NOT EXISTS (SELECT 1 FROM mcp_leases WHERE mcp_leases.o_auth_client_id = mcp_clients.client_id)
		AND NOT EXISTS (SELECT 1 FROM mcp_tokens WHERE mcp_tokens.client_id = mcp_clients.client_id)
		AND NOT EXISTS (
			SELECT 1 FROM mcp_authorization_requests
			WHERE mcp_authorization_requests.client_id = mcp_clients.client_id
			AND mcp_authorization_requests.status = ?
			AND mcp_authorization_requests.expires_at > ?
			AND mcp_authorization_requests.code_challenge != ''
		)`
	args := []any{statusPending, now}
	if createdBefore != nil {
		query += "\n\t\tAND created_at < ?"
		args = append(args, *createdBefore)
	}
	if limit > 0 {
		query += "\n\t\tORDER BY created_at ASC\n\t\tLIMIT ?"
		args = append(args, limit)
	}
	var ids []string
	if err := db.Raw(query, args...).Scan(&ids).Error; err != nil || len(ids) == 0 {
		return err
	}
	_ = db.Where("client_id IN ? AND status = ? AND (code_challenge = '' OR expires_at <= ?)", ids, statusPending, now).
		Delete(&models.MCPAuthorizationRequest{}).Error
	return db.Where("client_id IN ?", ids).Delete(&models.MCPClient{}).Error
}

func pruneUnusedMCPClients(db *gorm.DB, now time.Time) error {
	stale := now.Add(-30 * time.Minute)
	return deleteUnusedMCPClients(db, now, &stale, 0)
}

func evictOldestUnusedMCPClients(db *gorm.DB, now time.Time, count int) error {
	if count <= 0 {
		return nil
	}
	return deleteUnusedMCPClients(db, now, nil, count)
}

func unusedMCPClientCount() int64 {
	var count int64
	_ = database().Raw(`
		SELECT COUNT(*) FROM mcp_clients
		WHERE NOT EXISTS (SELECT 1 FROM mcp_leases WHERE mcp_leases.o_auth_client_id = mcp_clients.client_id)
		AND NOT EXISTS (SELECT 1 FROM mcp_tokens WHERE mcp_tokens.client_id = mcp_clients.client_id)
	`).Scan(&count).Error
	return count
}

func maybeCompactOperationOutputs() {
	outputCompactMu.Lock()
	defer outputCompactMu.Unlock()
	now := time.Now().UTC()
	if !lastOutputCompact.IsZero() && now.Sub(lastOutputCompact) < outputCompactMinInterval {
		return
	}
	if err := compactStaleOperationOutputs(database(), now); err != nil {
		return
	}
	lastOutputCompact = now
}

func compactStaleOperationOutputs(db *gorm.DB, now time.Time) error {
	if db == nil {
		return nil
	}
	keepFullAfter := now.Add(-operationOutputRetention)
	return db.Exec(`
		UPDATE mcp_operations
		SET
			output = substr(output, 1, ?),
			truncated = CASE WHEN length(output) > ? THEN 1 ELSE truncated END
		WHERE length(output) > ?
		  AND (
		    lease_id NOT IN (
		      SELECT id FROM mcp_leases
		      WHERE status = ? AND revoked_at IS NULL AND expires_at > ?
		    )
		    OR (finished_at IS NOT NULL AND finished_at <= ?)
		  )
	`, AdminOutputPreviewMax, AdminOutputPreviewMax, AdminOutputPreviewMax, statusActive, now, keepFullAfter).Error
}

func compactLeaseOperationOutputs(db *gorm.DB, leaseIDs ...string) error {
	if db == nil || len(leaseIDs) == 0 {
		return nil
	}
	return db.Exec(`
		UPDATE mcp_operations
		SET
			output = substr(output, 1, ?),
			truncated = CASE WHEN length(output) > ? THEN 1 ELSE truncated END
		WHERE length(output) > ? AND lease_id IN ?
	`, AdminOutputPreviewMax, AdminOutputPreviewMax, AdminOutputPreviewMax, leaseIDs).Error
}
