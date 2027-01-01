package public

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/database/auditlog"
	"github.com/nuomiiiii/lite/pkg/config"
	"github.com/nuomiiiii/lite/utils"
	"github.com/nuomiiiii/lite/web/api"
	"github.com/nuomiiiii/lite/web/oauth"
	"github.com/nuomiiiii/lite/web/passkey"
)

const (
	oauth2FACookieName    = "oauth_2fa_challenge"
	oauth2FATTLSeconds    = 300
	oauth2FAMaxAttempts   = 5
	oauth2FAMaxPendingCap = 256
)

type pendingOAuth2FA struct {
	userUUID      string
	username      string
	ssoID         string
	securityEpoch uint64
	expiresAt     time.Time
	attempts      int
	verifying     bool
}

var (
	pendingOAuth2FAMu sync.Mutex
	pendingOAuth2FAs  = make(map[string]*pendingOAuth2FA)
)

func init() {
	accounts.AddUserSecurityListener(clearPendingOAuth2FAForUser)
}

func clearPendingOAuth2FAForUser(userUUID string) {
	if userUUID == "" {
		return
	}
	pendingOAuth2FAMu.Lock()
	for token, entry := range pendingOAuth2FAs {
		if entry != nil && entry.userUUID == userUUID {
			delete(pendingOAuth2FAs, token)
		}
	}
	pendingOAuth2FAMu.Unlock()
}

const oauth2FAThrottleScope = "oauth-2fa"

func putPendingOAuth2FA(userUUID, username, ssoID string, securityEpoch uint64, now time.Time) string {
	token := utils.GenerateRandomString(32)
	if token == "" {
		return ""
	}
	pendingOAuth2FAMu.Lock()
	defer pendingOAuth2FAMu.Unlock()
	for k, v := range pendingOAuth2FAs {
		if now.After(v.expiresAt) {
			delete(pendingOAuth2FAs, k)
		}
	}
	for len(pendingOAuth2FAs) >= oauth2FAMaxPendingCap {
		var oldestKey string
		var oldestExp time.Time
		for k, v := range pendingOAuth2FAs {
			if oldestKey == "" || v.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.expiresAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(pendingOAuth2FAs, oldestKey)
	}
	pendingOAuth2FAs[token] = &pendingOAuth2FA{
		userUUID:      userUUID,
		username:      username,
		ssoID:         ssoID,
		securityEpoch: securityEpoch,
		expiresAt:     now.Add(oauth2FATTLSeconds * time.Second),
	}
	return token
}

func setOAuth2FACookie(c *gin.Context, value string, maxAge int) {
	api.SetAuthCookie(c, oauth2FACookieName, value, "/api/oauth/2fa", maxAge)
}

func validatePendingOAuth2FA(c *gin.Context, token, userUUID, expectedSSOID string, expectedEpoch uint64) (int, string, bool) {
	if oauthEnabled, _ := config.GetAs[bool](config.OAuthEnabledKey, false); !oauthEnabled {
		pendingOAuth2FAMu.Lock()
		delete(pendingOAuth2FAs, token)
		pendingOAuth2FAMu.Unlock()
		setOAuth2FACookie(c, "", -1)
		return http.StatusForbidden, "OAuth is not enabled", false
	}
	currentUser, userErr := accounts.GetUserByUUID(userUUID)
	if userErr != nil ||
		currentUser.TwoFactor == "" ||
		currentUser.SSOID == "" ||
		currentUser.SSOID != expectedSSOID ||
		accounts.UserSecurityEpoch(userUUID) != expectedEpoch {
		pendingOAuth2FAMu.Lock()
		delete(pendingOAuth2FAs, token)
		pendingOAuth2FAMu.Unlock()
		setOAuth2FACookie(c, "", -1)
		return http.StatusGone, "OAuth account binding is no longer active", false
	}
	return 0, "", true
}

func OAuth2FAStatus(c *gin.Context) {
	c.Header("Cache-Control", "no-store, private")
	token, _ := c.Cookie(oauth2FACookieName)
	if token == "" {
		api.RespondSuccess(c, gin.H{"pending": false})
		return
	}
	now := time.Now()
	pendingOAuth2FAMu.Lock()
	entry := pendingOAuth2FAs[token]
	if entry != nil && now.After(entry.expiresAt) {
		delete(pendingOAuth2FAs, token)
		entry = nil
	}
	var userUUID, username, expectedSSOID string
	var expectedEpoch uint64
	if entry != nil {
		userUUID = entry.userUUID
		username = entry.username
		expectedSSOID = entry.ssoID
		expectedEpoch = entry.securityEpoch
	}
	pendingOAuth2FAMu.Unlock()
	if entry == nil {
		setOAuth2FACookie(c, "", -1)
		api.RespondSuccess(c, gin.H{"pending": false})
		return
	}
	if _, _, ok := validatePendingOAuth2FA(c, token, userUUID, expectedSSOID, expectedEpoch); !ok {
		api.RespondSuccess(c, gin.H{"pending": false})
		return
	}
	api.RespondSuccess(c, gin.H{"pending": true, "username": username})
}

func OAuth2FACancel(c *gin.Context) {
	c.Header("Cache-Control", "no-store, private")
	if token, _ := c.Cookie(oauth2FACookieName); token != "" {
		pendingOAuth2FAMu.Lock()
		delete(pendingOAuth2FAs, token)
		pendingOAuth2FAMu.Unlock()
	}
	setOAuth2FACookie(c, "", -1)
	api.RespondSuccess(c, gin.H{"cancelled": true})
}

func OAuth2FAVerify(c *gin.Context) {
	c.Header("Cache-Control", "no-store, private")
	token, _ := c.Cookie(oauth2FACookieName)
	if token == "" {
		api.RespondError(c, http.StatusGone, "OAuth 2FA challenge expired or missing")
		return
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(c.Request.Body, 4096))
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid request body")
		return
	}
	var payload struct {
		TwoFA string `json:"2fa_code"`
		Code  string `json:"code"`
		OTP   string `json:"otp"`
	}
	if json.Unmarshal(bodyBytes, &payload) != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid request body")
		return
	}
	code := strings.TrimSpace(payload.TwoFA)
	if code == "" {
		code = strings.TrimSpace(payload.Code)
	}
	if code == "" {
		code = strings.TrimSpace(payload.OTP)
	}
	if code == "" {
		api.RespondError(c, http.StatusBadRequest, "2FA code is required")
		return
	}

	now := time.Now()
	pendingOAuth2FAMu.Lock()
	entry := pendingOAuth2FAs[token]
	if entry != nil && now.After(entry.expiresAt) {
		delete(pendingOAuth2FAs, token)
		entry = nil
	}
	var userUUID, expectedSSOID string
	var expectedEpoch uint64
	inFlight := false
	exhausted := false
	if entry != nil {
		if entry.attempts >= oauth2FAMaxAttempts {
			delete(pendingOAuth2FAs, token)
			exhausted = true
			entry = nil
		} else if entry.verifying {
			inFlight = true
		} else {
			entry.verifying = true
			userUUID = entry.userUUID
			expectedSSOID = entry.ssoID
			expectedEpoch = entry.securityEpoch
		}
	}
	pendingOAuth2FAMu.Unlock()

	if exhausted {
		setOAuth2FACookie(c, "", -1)
		api.RespondError(c, http.StatusTooManyRequests, "Too many failed 2FA attempts; please sign in again")
		return
	}
	if inFlight {
		api.RespondError(c, http.StatusConflict, "2FA verification is already in progress")
		return
	}
	if entry == nil {
		setOAuth2FACookie(c, "", -1)
		api.RespondError(c, http.StatusGone, "OAuth 2FA challenge expired or missing")
		return
	}

	verifyingOwned := true
	defer func() {
		if !verifyingOwned {
			return
		}
		pendingOAuth2FAMu.Lock()
		if cur := pendingOAuth2FAs[token]; cur != nil {
			cur.verifying = false
		}
		pendingOAuth2FAMu.Unlock()
	}()

	if status, msg, ok := validatePendingOAuth2FA(c, token, userUUID, expectedSSOID, expectedEpoch); !ok {
		verifyingOwned = false
		api.RespondError(c, status, msg)
		return
	}

	clientIP := c.ClientIP()
	if accounts.ScopedThrottled(clientIP, oauth2FAThrottleScope, userUUID) {
		api.RespondError(c, http.StatusTooManyRequests, "Too many failed login attempts; please try again later")
		return
	}

	ok, verifyErr := accounts.Verify2FaWithIP(userUUID, code, clientIP)
	if verifyErr != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to verify 2FA")
		return
	}
	if !ok {
		accounts.RecordScopedFailure(clientIP, oauth2FAThrottleScope, userUUID)
		pendingOAuth2FAMu.Lock()
		if cur := pendingOAuth2FAs[token]; cur != nil {
			cur.verifying = false
			cur.attempts++
			if cur.attempts >= oauth2FAMaxAttempts {
				delete(pendingOAuth2FAs, token)
				exhausted = true
			}
		}
		pendingOAuth2FAMu.Unlock()
		verifyingOwned = false
		if exhausted {
			setOAuth2FACookie(c, "", -1)
			api.RespondError(c, http.StatusTooManyRequests, "Too many failed 2FA attempts; please sign in again")
			return
		}
		api.RespondError(c, http.StatusUnauthorized, "Invalid 2FA code")
		return
	}

	pendingOAuth2FAMu.Lock()
	_, stillPresent := pendingOAuth2FAs[token]
	delete(pendingOAuth2FAs, token)
	pendingOAuth2FAMu.Unlock()
	verifyingOwned = false
	setOAuth2FACookie(c, "", -1)
	if !stillPresent {
		api.RespondError(c, http.StatusGone, "OAuth 2FA challenge expired or missing")
		return
	}

	session, err := accounts.CreateSession(userUUID, sessionCookieMaxAgeSeconds(), c.Request.UserAgent(), clientIP, "oauth")
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to create session")
		return
	}
	setSessionCookie(c, session, sessionCookieMaxAgeSeconds())
	accounts.ClearScopedFailures(clientIP, oauth2FAThrottleScope, userUUID)
	auditlog.Event(clientIP, userUUID, "login", "audit.login_oauth", nil)
	api.RespondSuccess(c, gin.H{})
}

var currentOAuthProvider = oauth.CurrentProvider

// /api/oauth
func OAuth(c *gin.Context) {
	OAuthEnabled, _ := config.GetAs[bool](config.OAuthEnabledKey, false)
	if !OAuthEnabled {
		c.JSON(403, gin.H{"status": "error", "error": "OAuth is not enabled"})
		return
	}

	authURL, state := currentOAuthProvider().GetAuthorizationURL(utils.GetCallbackURL(c))
	api.SetAuthCookie(c, "oauth_state", state, "/", 3600)

	c.Redirect(302, authURL)
}

// /api/oauth_callback
func OAuthCallback(c *gin.Context) {
	// 验证state防止CSRF攻击
	state, _ := c.Cookie("oauth_state")
	api.SetAuthCookie(c, "oauth_state", "", "/", -1)

	if state == "" || state != c.Query("state") {
		c.JSON(400, gin.H{"status": "error", "error": "Invalid state"})
		return
	}

	queries := make(map[string]string)
	for key, values := range c.Request.URL.Query() {
		if len(values) > 0 {
			queries[key] = values[0]
		}
	}
	provider := currentOAuthProvider()
	oidcUser, err := provider.OnCallback(c, state, queries, utils.GetCallbackURL(c))
	if err != nil {
		bindUUID, _ := c.Cookie("binding_external_account")
		confirmUUID, _ := c.Cookie("passkey_confirm_account")
		if confirmUUID != "" {
			if bindUUID != "" {
				api.SetAuthCookie(c, "binding_external_account", "", "/", -1)
			}
			redirectPasskeyConfirmError(c, "passkey_confirm_failed")
			return
		}
		if bindUUID != "" {
			api.SetAuthCookie(c, "binding_external_account", "", "/", -1)
			redirectOAuthAccountError(c, "oauth_error")
			return
		}
		c.JSON(500, gin.H{"status": "error", "error": "Failed to get user info: " + err.Error()})
		return
	}

	// ID作为SSO ID
	sso_id := fmt.Sprintf("%s_%s", provider.GetName(), oidcUser.UserId)

	// 如果cookie中有binding_external_account，说明是绑定外部账号
	// 否则如果是 passkey_confirm_account，说明是添加通行密钥时的 SSO 确认
	// 否则是登录
	uuid, _ := c.Cookie("binding_external_account")
	confirmUUID, _ := c.Cookie("passkey_confirm_account")
	api.SetAuthCookie(c, "binding_external_account", "", "/", -1)
	if confirmUUID != "" {
		api.SetAuthCookie(c, "passkey_confirm_account", "", "/", -1)
	}
	if uuid != "" && confirmUUID != "" {
		session, _ := c.Cookie("session_token")
		if user, userErr := accounts.GetUserBySession(session); userErr == nil && user.SSOID != "" {
			// An already-bound account cannot bind without unbinding first, so
			// prioritize the passkey confirmation flow over a stale bind cookie.
			uuid = ""
		}
	}
	if uuid != "" {
		// 绑定外部账号（原子防覆盖，禁止静默覆盖已绑定的外部账号，必须先显式解绑）
		session, _ := c.Cookie("session_token")
		user, err := accounts.GetUserBySession(session)
		if err != nil || user.UUID != uuid || user.SSOID != "" {
			redirectOAuthAccountError(c, "bind_failed")
			return
		}
		err = accounts.BindExternalAccountIfUnbound(user.UUID, sso_id)
		if err != nil {
			redirectOAuthAccountError(c, "bind_failed")
			return
		}
		auditlog.Event(c.ClientIP(), user.UUID, "login", "audit.sso_bind", nil)
		c.Redirect(302, "/admin/settings/account-security?tab=github")
		return
	}

	if confirmUUID != "" {
		session, _ := c.Cookie("session_token")
		user, err := accounts.GetUserBySession(session)
		sessionUUID := ""
		boundSSID := ""
		if err == nil {
			sessionUUID = user.UUID
			boundSSID = user.SSOID
		}
		if code := passkeySSOConfirmError(sessionUUID, confirmUUID, boundSSID, sso_id); code != "" {
			redirectPasskeyConfirmError(c, code)
			return
		}
		token := passkey.PutConfirmGrant(user.UUID)
		api.SetAuthCookie(c, "passkey_confirm_ok", token, "/", int(passkeyConfirmCookieSeconds))
		auditlog.Event(c.ClientIP(), user.UUID, "info", "audit.sso_passkey", nil)
		c.Redirect(302, "/admin/settings/account-security?tab=passkeys&passkey_confirm=ok")
		return
	}

	if oauthEnabled, _ := config.GetAs[bool](config.OAuthEnabledKey, false); !oauthEnabled {
		c.JSON(403, gin.H{"status": "error", "error": "OAuth is not enabled"})
		return
	}

	// 尝试获取用户
	user, err := accounts.GetUserBySSO(sso_id)
	if err != nil {
		c.JSON(401, gin.H{
			"status":  "error",
			"message": "please log in and bind your external account first.",
		})
		return
	}

	// 已开启 2FA 的账号通过 OAuth 登录时，需先完成两步验证再签发正式会话。
	if user.TwoFactor != "" {
		if accounts.ScopedThrottled(c.ClientIP(), oauth2FAThrottleScope, user.UUID) {
			c.JSON(http.StatusTooManyRequests, gin.H{"status": "error", "message": "Too many failed login attempts; please try again later"})
			return
		}
		challenge := putPendingOAuth2FA(user.UUID, user.Username, user.SSOID, accounts.UserSecurityEpoch(user.UUID), time.Now())
		if challenge == "" {
			c.JSON(500, gin.H{"status": "error", "message": "failed to initialize 2FA challenge"})
			return
		}
		setOAuth2FACookie(c, challenge, oauth2FATTLSeconds)
		c.Redirect(302, "/admin?oauth_2fa=1")
		return
	}

	// 创建会话
	session, err := accounts.CreateSession(user.UUID, sessionCookieMaxAgeSeconds(), c.Request.UserAgent(), c.ClientIP(), "oauth")
	if err != nil {
		c.JSON(500, gin.H{"status": "error", "message": err.Error()})
		return
	}

	// 设置cookie并返回
	setSessionCookie(c, session, sessionCookieMaxAgeSeconds())
	auditlog.Event(c.ClientIP(), user.UUID, "login", "audit.login_oauth", nil)
	c.Redirect(302, "/admin")
}

func redirectOAuthAccountError(c *gin.Context, code string) {
	switch code {
	case "bind_failed", "oauth_denied", "oauth_error":
	default:
		code = "oauth_error"
	}
	c.Redirect(302, "/admin/settings/account-security?tab=github&oauth_error="+url.QueryEscape(code))
}

const passkeyConfirmCookieSeconds = 300

func passkeySSOConfirmError(sessionUUID, cookieUUID, boundSSID, callbackSSID string) string {
	if sessionUUID == "" || cookieUUID == "" || sessionUUID != cookieUUID {
		return "passkey_confirm_failed"
	}
	if boundSSID == "" || boundSSID != callbackSSID {
		return "passkey_confirm_mismatch"
	}
	return ""
}

func redirectPasskeyConfirmError(c *gin.Context, code string) {
	switch code {
	case "passkey_confirm_failed", "passkey_confirm_mismatch":
	default:
		code = "passkey_confirm_failed"
	}
	api.SetAuthCookie(c, "passkey_confirm_account", "", "/", -1)
	api.SetAuthCookie(c, "passkey_confirm_ok", "", "/", -1)
	c.Redirect(302, "/admin/settings/account-security?tab=passkeys&oauth_error="+url.QueryEscape(code))
}
