package public

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/pkg/config"
	"github.com/pquerna/otp/totp"
)

func TestOAuth2FAChallengeAndVerifyWithRecoveryCode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbcore.GetDBInstance()
	config.SetDb(db)
	prevOAuthEnabled, _ := config.GetAs[bool](config.OAuthEnabledKey, false)
	if err := config.Set(config.OAuthEnabledKey, true); err != nil {
		t.Fatal(err)
	}
	user := models.User{
		UUID:     uuid.NewString(),
		Username: "oauth2fa-" + uuid.NewString()[:8],
		Passwd:   "unused",
		SSOID:    "github_" + uuid.NewString()[:8],
	}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = config.Set(config.OAuthEnabledKey, prevOAuthEnabled)
		_ = db.Where("uuid = ?", user.UUID).Delete(&models.Session{}).Error
		_ = db.Where("uuid = ?", user.UUID).Delete(&models.User{}).Error
	})

	secret, _, err := accounts.Generate2Fa()
	if err != nil {
		t.Fatal(err)
	}
	totpCode, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	recoveryCodes, err := accounts.Enable2FaWithRecoveryCodes(user.UUID, secret, totpCode)
	if err != nil {
		t.Fatal(err)
	}

	token := putPendingOAuth2FA(user.UUID, user.Username, user.SSOID, accounts.UserSecurityEpoch(user.UUID), time.Now())
	if token == "" {
		t.Fatal("expected pending oauth 2fa token")
	}

	r := gin.New()
	r.GET("/api/oauth/2fa/status", OAuth2FAStatus)
	r.POST("/api/oauth/2fa/verify", OAuth2FAVerify)
	r.POST("/api/oauth/2fa/cancel", OAuth2FACancel)

	// Status reports pending=true.
	w1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodGet, "/api/oauth/2fa/status", nil)
	req1.AddCookie(&http.Cookie{Name: oauth2FACookieName, Value: token})
	r.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w1.Code, w1.Body.String())
	}
	var st struct {
		Data struct {
			Pending  bool   `json:"pending"`
			Username string `json:"username"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w1.Body.Bytes(), &st); err != nil || !st.Data.Pending || st.Data.Username != user.Username {
		t.Fatalf("unexpected status response: %s", w1.Body.String())
	}

	// Wrong code returns 401 and does not set session_token.
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/oauth/2fa/verify", bytes.NewBufferString(`{"2fa_code":"000000"}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.AddCookie(&http.Cookie{Name: oauth2FACookieName, Value: token})
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusUnauthorized {
		t.Fatalf("wrong code status = %d, want 401", w2.Code)
	}

	// Valid recovery code succeeds and sets session_token cookie.
	w3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/api/oauth/2fa/verify", bytes.NewBufferString(`{"2fa_code":"`+recoveryCodes[0]+`"}`))
	req3.Header.Set("Content-Type", "application/json")
	req3.AddCookie(&http.Cookie{Name: oauth2FACookieName, Value: token})
	r.ServeHTTP(w3, req3)
	if w3.Code != http.StatusOK {
		t.Fatalf("verify status = %d: %s", w3.Code, w3.Body.String())
	}
	foundSession := false
	for _, ck := range w3.Result().Cookies() {
		if ck.Name == "session_token" && ck.Value != "" {
			foundSession = true
		}
	}
	if !foundSession {
		t.Fatalf("expected session_token cookie after OAuth 2FA verify")
	}

	// Password-login failures on username (even with colon prefixes matching internal
	// scope names) must not DoS OAuth 2FA for another flow, while OAuth 2FA failures
	// on the user's scoped bucket must return 429 even with a fresh challenge.
	for i := 0; i < 12; i++ {
		accounts.RecordLoginFailure("192.0.2.10", oauth2FAThrottleScope+":"+user.UUID)
	}
	token2 := putPendingOAuth2FA(user.UUID, user.Username, user.SSOID, accounts.UserSecurityEpoch(user.UUID), time.Now())
	for i := 0; i < 5; i++ {
		accounts.RecordScopedFailure("192.0.2.10", oauth2FAThrottleScope, user.UUID)
	}
	w4 := httptest.NewRecorder()
	req4 := httptest.NewRequest(http.MethodPost, "/api/oauth/2fa/verify", bytes.NewBufferString(`{"2fa_code":"`+recoveryCodes[1]+`"}`))
	req4.RemoteAddr = "192.0.2.10:12345"
	req4.Header.Set("Content-Type", "application/json")
	req4.AddCookie(&http.Cookie{Name: oauth2FACookieName, Value: token2})
	r.ServeHTTP(w4, req4)
	if w4.Code != http.StatusTooManyRequests {
		t.Fatalf("throttled verify status = %d, want 429: %s", w4.Code, w4.Body.String())
	}
	accounts.ClearScopedFailures("192.0.2.10", oauth2FAThrottleScope, user.UUID)

	// Rebinding SSO ID invalidates pending challenge with 410 Gone.
	tokenRebind := putPendingOAuth2FA(user.UUID, user.Username, user.SSOID, accounts.UserSecurityEpoch(user.UUID), time.Now())
	if err := accounts.UnbindExternalAccount(user.UUID); err != nil {
		t.Fatal(err)
	}
	if err := accounts.BindExternalAccountIfUnbound(user.UUID, "github_rebound_"+uuid.NewString()[:8]); err != nil {
		t.Fatal(err)
	}
	wRebind := httptest.NewRecorder()
	reqRebind := httptest.NewRequest(http.MethodPost, "/api/oauth/2fa/verify", bytes.NewBufferString(`{"2fa_code":"`+recoveryCodes[1]+`"}`))
	reqRebind.Header.Set("Content-Type", "application/json")
	reqRebind.AddCookie(&http.Cookie{Name: oauth2FACookieName, Value: tokenRebind})
	r.ServeHTTP(wRebind, reqRebind)
	if wRebind.Code != http.StatusGone {
		t.Fatalf("rebound SSO verify status = %d, want 410: %s", wRebind.Code, wRebind.Body.String())
	}
	if err := accounts.UnbindExternalAccount(user.UUID); err != nil {
		t.Fatal(err)
	}
	if err := accounts.BindExternalAccountIfUnbound(user.UUID, user.SSOID); err != nil {
		t.Fatal(err)
	}

	// Cancel endpoint deletes pending challenge and clears cookie.
	tokenCancel := putPendingOAuth2FA(user.UUID, user.Username, user.SSOID, accounts.UserSecurityEpoch(user.UUID), time.Now())
	wCancel := httptest.NewRecorder()
	reqCancel := httptest.NewRequest(http.MethodPost, "/api/oauth/2fa/cancel", nil)
	reqCancel.AddCookie(&http.Cookie{Name: oauth2FACookieName, Value: tokenCancel})
	r.ServeHTTP(wCancel, reqCancel)
	if wCancel.Code != http.StatusOK {
		t.Fatalf("cancel status = %d, want 200: %s", wCancel.Code, wCancel.Body.String())
	}
	wAfterCancel := httptest.NewRecorder()
	reqAfterCancel := httptest.NewRequest(http.MethodPost, "/api/oauth/2fa/verify", bytes.NewBufferString(`{"2fa_code":"`+recoveryCodes[1]+`"}`))
	reqAfterCancel.Header.Set("Content-Type", "application/json")
	reqAfterCancel.AddCookie(&http.Cookie{Name: oauth2FACookieName, Value: tokenCancel})
	r.ServeHTTP(wAfterCancel, reqAfterCancel)
	if wAfterCancel.Code != http.StatusGone {
		t.Fatalf("post-cancel verify status = %d, want 410: %s", wAfterCancel.Code, wAfterCancel.Body.String())
	}

	// Disabling OAuth mid-challenge must reject pending verification with 403.
	if err := config.Set(config.OAuthEnabledKey, false); err != nil {
		t.Fatal(err)
	}
	w5 := httptest.NewRecorder()
	req5 := httptest.NewRequest(http.MethodPost, "/api/oauth/2fa/verify", bytes.NewBufferString(`{"2fa_code":"`+recoveryCodes[1]+`"}`))
	req5.Header.Set("Content-Type", "application/json")
	req5.AddCookie(&http.Cookie{Name: oauth2FACookieName, Value: token2})
	r.ServeHTTP(w5, req5)
	if w5.Code != http.StatusForbidden {
		t.Fatalf("disabled OAuth verify status = %d, want 403: %s", w5.Code, w5.Body.String())
	}
}
