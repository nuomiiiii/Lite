package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/web/passkey"
	"github.com/nuomiiiii/lite/web/security"
)

const maxSensitive2FABodyBytes = 64 << 10

func RequireSensitive2FA() gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := VerifySensitive2FA(c); err != nil {
			status := http.StatusUnauthorized
			if IsSensitive2FARateLimited(err) {
				status = http.StatusTooManyRequests
			}
			RespondError(c, status, err.Error())
			c.Abort()
			return
		}
		// 标记本请求已通过敏感操作校验，避免下游（RPC 边界）重复校验。
		c.Set("sensitive_2fa_verified", true)
		c.Next()
	}
}

const sensitive2FAThrottleScope = "sensitive-2fa"

func sensitive2FAClientIP(clientIP string) string {
	if strings.TrimSpace(clientIP) == "" {
		return "unknown"
	}
	return clientIP
}

// VerifySensitive2FACoreWithIP verifies a sensitive 2FA code while enforcing
// per-account/IP brute-force throttling.
func VerifySensitive2FACoreWithIP(userUUID, code, clientIP string, isAPIKey bool) error {
	if isAPIKey {
		return nil
	}
	if userUUID == "" {
		return err2FARequired()
	}
	user, err := accounts.GetUserByUUID(userUUID)
	if err != nil {
		return err
	}
	if user.TwoFactor == "" {
		return nil
	}
	ip := sensitive2FAClientIP(clientIP)
	if accounts.ScopedThrottled(ip, sensitive2FAThrottleScope, userUUID) {
		return err2FARateLimited()
	}
	if code == "" {
		return err2FARequired()
	}
	valid, err := accounts.Verify2FaWithIP(userUUID, code, clientIP)
	if err != nil {
		return err
	}
	if !valid {
		accounts.RecordScopedFailure(ip, sensitive2FAThrottleScope, userUUID)
		return err2FAInvalid()
	}
	accounts.ClearScopedFailures(ip, sensitive2FAThrottleScope, userUUID)
	return nil
}

// VerifySensitive2FA gin 适配层:从 gin.Context 提取参数后委托核心校验。
// 已启用 2FA 时，通行密钥断言可以代替动态口令。
func VerifySensitive2FA(c *gin.Context) error {
	_, isAPIKey := c.Get("api_key")
	uuidRaw, _ := c.Get("uuid")
	uuid, _ := uuidRaw.(string)
	clientIP := ""
	if c != nil {
		clientIP = c.ClientIP()
	}
	if ceremonyID, credential, ok := getPasskeyAssertion(c); ok {
		if isAPIKey {
			return nil
		}
		if uuid == "" {
			return err2FARequired()
		}
		user, err := accounts.GetUserByUUID(uuid)
		if err != nil {
			return err
		}
		if user.TwoFactor == "" {
			return nil
		}
		ip := sensitive2FAClientIP(clientIP)
		if accounts.ScopedThrottled(ip, sensitive2FAThrottleScope, uuid) {
			return err2FARateLimited()
		}
		if err := passkey.FinishUserAssertion(c, uuid, ceremonyID, credential); err != nil {
			accounts.RecordScopedFailure(ip, sensitive2FAThrottleScope, uuid)
			return err
		}
		accounts.ClearScopedFailures(ip, sensitive2FAThrottleScope, uuid)
		return nil
	}
	return VerifySensitive2FACoreWithIP(uuid, get2FACode(c), clientIP, isAPIKey)
}

func get2FACode(c *gin.Context) string {
	if code, ok := c.Get("2fa_code"); ok {
		if codeString, ok := code.(string); ok && codeString != "" {
			return codeString
		}
	}
	if code := c.GetHeader("X-2FA-Code"); code != "" {
		return code
	}
	if code := c.GetHeader("X-Two-Factor-Code"); code != "" {
		return code
	}
	bodyBytes := peekRequestBody(c)
	if len(bodyBytes) == 0 {
		return ""
	}
	var body map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		return ""
	}
	for _, key := range []string{"2fa_code", "two_factor_code", "otp"} {
		if value, ok := body[key].(string); ok && value != "" {
			return value
		}
	}
	return ""
}

func SetSensitivePasskey(c *gin.Context, ceremonyID string, credential json.RawMessage) {
	if c == nil {
		return
	}
	trimmedID := strings.TrimSpace(ceremonyID)
	trimmedCred := bytes.TrimSpace(credential)
	if len(trimmedCred) == 0 || bytes.Equal(trimmedCred, []byte("null")) {
		trimmedCred = nil
	}
	if trimmedID != "" {
		c.Set("passkey_ceremony_id", trimmedID)
	}
	if len(trimmedCred) > 0 {
		c.Set("passkey_credential", trimmedCred)
	}
}

func RejectNonSameOriginFetch() gin.HandlerFunc {
	return func(c *gin.Context) {
		secFetchSite := strings.ToLower(strings.TrimSpace(c.GetHeader("Sec-Fetch-Site")))
		if secFetchSite != "" && secFetchSite != "same-origin" && secFetchSite != "none" {
			RespondError(c, http.StatusForbidden, "Cross-site or same-site request is not allowed")
			c.Abort()
			return
		}
		origin := strings.TrimSpace(c.GetHeader("Origin"))
		if origin != "" {
			if !security.RemoteOriginAllowed(c.Request) {
				RespondError(c, http.StatusForbidden, "Cross-origin request is not allowed")
				c.Abort()
				return
			}
		} else if referer := strings.TrimSpace(c.GetHeader("Referer")); referer != "" {
			if parsed, err := url.Parse(referer); err != nil || parsed.Scheme == "" || parsed.Host == "" ||
				!security.OriginMatchesRequest(parsed.Scheme+"://"+parsed.Host, c.Request) {
				RespondError(c, http.StatusForbidden, "Cross-origin request is not allowed")
				c.Abort()
				return
			}
		}
		c.Next()
	}
}

func getPasskeyAssertion(c *gin.Context) (string, json.RawMessage, bool) {
	if c != nil {
		ceremonyID, _ := c.Get("passkey_ceremony_id")
		credential, _ := c.Get("passkey_credential")
		idStr, _ := ceremonyID.(string)
		credBytes, _ := credential.(json.RawMessage)
		if idStr != "" || len(credBytes) > 0 {
			return idStr, credBytes, true
		}
	}
	ceremonyID, credential := passkeyAssertionFromBody(peekRequestBody(c))
	if ceremonyID == "" && len(credential) == 0 {
		return "", nil, false
	}
	return ceremonyID, credential, true
}

func peekRequestBody(c *gin.Context) []byte {
	if c == nil || c.Request == nil || c.Request.Body == nil || c.Request.Method == http.MethodGet {
		return nil
	}
	origBody := c.Request.Body
	head, err := io.ReadAll(io.LimitReader(origBody, maxSensitive2FABodyBytes+1))
	if err != nil {
		return nil
	}
	if len(head) > maxSensitive2FABodyBytes {
		c.Request.Body = struct {
			io.Reader
			io.Closer
		}{
			Reader: io.MultiReader(bytes.NewReader(head), origBody),
			Closer: origBody,
		}
		return nil
	}
	_ = origBody.Close()
	c.Request.Body = io.NopCloser(bytes.NewReader(head))
	return head
}

func passkeyAssertionFromBody(bodyBytes []byte) (string, json.RawMessage) {
	if len(bytes.TrimSpace(bodyBytes)) == 0 {
		return "", nil
	}
	var body struct {
		CeremonyID string          `json:"ceremony_id"`
		Credential json.RawMessage `json:"credential"`
	}
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		return "", nil
	}
	credential := bytes.TrimSpace(body.Credential)
	if len(credential) == 0 || bytes.Equal(credential, []byte("null")) {
		credential = nil
	}
	return strings.TrimSpace(body.CeremonyID), credential
}

func err2FARequired() error {
	return &sensitive2FAError{message: "2FA code is required"}
}

func err2FAInvalid() error {
	return &sensitive2FAError{message: "Invalid 2FA code"}
}

func err2FARateLimited() error {
	return &sensitive2FAError{message: "Too many failed 2FA attempts; please try again later", rateLimited: true}
}

func IsSensitive2FARateLimited(err error) bool {
	if se, ok := err.(*sensitive2FAError); ok {
		return se.rateLimited
	}
	return false
}

type sensitive2FAError struct {
	message     string
	rateLimited bool
}

func (e *sensitive2FAError) Error() string {
	return e.message
}
