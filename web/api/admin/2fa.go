package admin

import (
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/database/auditlog"
	"github.com/nuomiiiii/lite/web/api"
	"github.com/nuomiiiii/lite/web/remotectl"
)

type pendingTwoFactor struct {
	secret    string
	expiresAt time.Time
}

var (
	pendingTwoFactorMu sync.Mutex
	pendingTwoFactors  = make(map[string]pendingTwoFactor)
)

func Generate2FA(c *gin.Context) {
	session, _ := c.Cookie("session_token")
	uuid, _ := c.Get("uuid")
	userUUID, _ := uuid.(string)
	if session == "" || userUUID == "" {
		api.RespondError(c, 401, "2FA setup requires an administrator session")
		return
	}
	user, err := accounts.GetUserByUUID(userUUID)
	if err != nil {
		api.RespondError(c, 500, "Failed to verify account")
		return
	}
	if user.TwoFactor != "" {
		api.RespondError(c, 409, "2FA is already enabled; disable it first")
		return
	}
	secret, img, err := accounts.Generate2Fa()
	if err != nil {
		api.RespondError(c, 500, "Failed to generate 2FA")
		return
	}
	rememberPendingTwoFactor(session, secret)
	c.Header("Cache-Control", "no-store, private")
	c.Header("Content-Type", "image/png")
	c.Writer.WriteHeader(200)
	_ = png.Encode(c.Writer, img)
}

func Enable2FA(c *gin.Context) {
	uuid, _ := c.Get("uuid")
	userUUID, _ := uuid.(string)
	session, _ := c.Cookie("session_token")
	if userUUID != "" {
		user, err := accounts.GetUserByUUID(userUUID)
		if err != nil {
			api.RespondError(c, 500, "Failed to verify account")
			return
		}
		if user.TwoFactor != "" {
			_ = takePendingTwoFactor(session)
			api.RespondError(c, 409, "2FA is already enabled; disable it first")
			return
		}
	}
	code := readTwoFactorCode(c)
	secret := takePendingTwoFactor(session)
	if secret == "" || userUUID == "" || code == "" {
		api.RespondError(c, 400, "2FA secret or code not provided")
		return
	}
	codes, err := accounts.Enable2FaWithRecoveryCodes(userUUID, secret, code)
	if err != nil {
		if errors.Is(err, accounts.ErrTwoFactorAlreadyEnabled) {
			api.RespondError(c, 409, "2FA is already enabled; disable it first")
			return
		}
		if errors.Is(err, accounts.ErrTwoFactorInvalid) {
			rememberPendingTwoFactor(session, secret)
			api.RespondError(c, 400, "Invalid 2FA code")
			return
		}
		api.RespondError(c, 500, "Failed to enable 2FA")
		return
	}
	_ = accounts.DeleteOtherSessions(userUUID, session)
	auditlog.Event(c.ClientIP(), userUUID, "info", "audit.2fa_enabled", nil)
	c.Header("Cache-Control", "no-store, private")
	api.RespondSuccess(c, gin.H{
		"message":        "2FA enabled successfully",
		"recovery_codes": codes,
		"remaining":      len(codes),
	})
}

func Get2FARecoveryCodes(c *gin.Context) {
	uuid, _ := c.Get("uuid")
	userUUID, _ := uuid.(string)
	if userUUID == "" {
		api.RespondError(c, 401, "2FA requires an administrator session")
		return
	}
	remaining, enabled, err := accounts.CountTwoFactorRecoveryCodes(userUUID)
	if err != nil {
		api.RespondError(c, 500, "Failed to read recovery codes status")
		return
	}
	c.Header("Cache-Control", "no-store, private")
	api.RespondSuccess(c, gin.H{
		"enabled":   enabled,
		"remaining": remaining,
	})
}

func Regenerate2FARecoveryCodes(c *gin.Context) {
	uuid, _ := c.Get("uuid")
	userUUID, _ := uuid.(string)
	if userUUID == "" {
		api.RespondError(c, 401, "2FA requires an administrator session")
		return
	}
	codes, err := accounts.RegenerateTwoFactorRecoveryCodes(userUUID)
	if err != nil {
		if errors.Is(err, accounts.ErrTwoFactorNotEnabled) {
			api.RespondError(c, 400, "2FA is not enabled")
			return
		}
		api.RespondError(c, 500, "Failed to regenerate recovery codes")
		return
	}
	auditlog.Event(c.ClientIP(), userUUID, "warn", "audit.2fa_recovery_regenerated", nil)
	c.Header("Cache-Control", "no-store, private")
	api.RespondSuccess(c, gin.H{
		"recovery_codes": codes,
		"remaining":      len(codes),
	})
}

func Disable2FA(c *gin.Context) {
	uuid, _ := c.Get("uuid")
	userUUID, _ := uuid.(string)
	session, _ := c.Cookie("session_token")
	err := accounts.Disable2Fa(userUUID)
	if err != nil {
		api.RespondError(c, 500, "Failed to disable 2FA")
		return
	}
	_ = takePendingTwoFactor(session)
	_ = accounts.DeleteOtherSessions(userUUID, session)
	remotectl.RevokeUser(userUUID)
	auditlog.Event(c.ClientIP(), userUUID, "warn", "audit.2fa_disabled", nil)
	api.RespondSuccess(c, "")
}

func readTwoFactorCode(c *gin.Context) string {
	if c.Request.Body == nil {
		return ""
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(c.Request.Body, 4096))
	if err != nil || len(bodyBytes) == 0 {
		return ""
	}
	var body struct {
		Code  string `json:"code"`
		TwoFA string `json:"2fa_code"`
		OTP   string `json:"otp"`
	}
	if json.Unmarshal(bodyBytes, &body) != nil {
		return ""
	}
	if body.Code != "" {
		return body.Code
	}
	if body.TwoFA != "" {
		return body.TwoFA
	}
	return body.OTP
}

func rememberPendingTwoFactor(session, secret string) {
	if session == "" || secret == "" {
		return
	}
	now := time.Now()
	pendingTwoFactorMu.Lock()
	for k, v := range pendingTwoFactors {
		if now.After(v.expiresAt) {
			delete(pendingTwoFactors, k)
		}
	}
	pendingTwoFactors[session] = pendingTwoFactor{secret: secret, expiresAt: now.Add(30 * time.Minute)}
	pendingTwoFactorMu.Unlock()
}

func takePendingTwoFactor(session string) string {
	if session == "" {
		return ""
	}
	pendingTwoFactorMu.Lock()
	defer pendingTwoFactorMu.Unlock()
	stored, ok := pendingTwoFactors[session]
	if !ok {
		return ""
	}
	delete(pendingTwoFactors, session)
	if time.Now().After(stored.expiresAt) {
		return ""
	}
	return stored.secret
}
