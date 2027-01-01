package public

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/web/oauth/factory"
)

func TestPasskeySSOConfirmError(t *testing.T) {
	if got := passkeySSOConfirmError("", "user-a", "github_1", "github_1"); got != "passkey_confirm_failed" {
		t.Fatalf("empty session = %s", got)
	}
	if got := passkeySSOConfirmError("user-a", "user-b", "github_1", "github_1"); got != "passkey_confirm_failed" {
		t.Fatalf("uuid mismatch = %s", got)
	}
	if got := passkeySSOConfirmError("user-a", "user-a", "", "github_1"); got != "passkey_confirm_mismatch" {
		t.Fatalf("unbound = %s", got)
	}
	if got := passkeySSOConfirmError("user-a", "user-a", "github_1", "github_2"); got != "passkey_confirm_mismatch" {
		t.Fatalf("provider id mismatch = %s", got)
	}
	if got := passkeySSOConfirmError("user-a", "user-a", "github_1", "github_1"); got != "" {
		t.Fatalf("match = %s", got)
	}
}

type stubPasskeyOAuthProvider struct {
	name   string
	userID string
}

func (p *stubPasskeyOAuthProvider) GetName() string                     { return p.name }
func (p *stubPasskeyOAuthProvider) GetConfiguration() factory.Configuration { return nil }
func (p *stubPasskeyOAuthProvider) Init() error                         { return nil }
func (p *stubPasskeyOAuthProvider) Destroy() error                      { return nil }
func (p *stubPasskeyOAuthProvider) GetAuthorizationURL(string) (string, string) {
	return "https://example.test/auth", "state-1"
}
func (p *stubPasskeyOAuthProvider) OnCallback(*gin.Context, string, map[string]string, string) (factory.OidcCallback, error) {
	return factory.OidcCallback{UserId: p.userID}, nil
}

func TestOAuthCallbackPrioritizesPasskeyConfirmOverStaleBindCookie(t *testing.T) {
	gin.SetMode(gin.TestMode)
	user := models.User{
		UUID:     uuid.NewString(),
		Username: "passkey-cb-" + uuid.NewString()[:8],
		Passwd:   "unused",
		SSOID:    "stub_user-42",
	}
	if err := dbcore.GetDBInstance().Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = dbcore.GetDBInstance().Where("uuid = ?", user.UUID).Delete(&models.Session{}).Error
		_ = dbcore.GetDBInstance().Where("uuid = ?", user.UUID).Delete(&models.User{}).Error
	})
	sess, err := accounts.CreateSession(user.UUID, 3600, "ua", "127.0.0.1", "password")
	if err != nil {
		t.Fatal(err)
	}

	prevProvider := currentOAuthProvider
	currentOAuthProvider = func() factory.IOidcProvider {
		return &stubPasskeyOAuthProvider{name: "stub", userID: "user-42"}
	}
	t.Cleanup(func() { currentOAuthProvider = prevProvider })

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodGet, "/api/oauth_callback?state=state-1", nil)
	req.AddCookie(&http.Cookie{Name: "oauth_state", Value: "state-1"})
	req.AddCookie(&http.Cookie{Name: "session_token", Value: sess})
	req.AddCookie(&http.Cookie{Name: "binding_external_account", Value: user.UUID})
	req.AddCookie(&http.Cookie{Name: "passkey_confirm_account", Value: user.UUID})
	c.Request = req

	OAuthCallback(c)
	if w.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302: %s", w.Code, w.Body.String())
	}
	loc := w.Header().Get("Location")
	if !strings.Contains(loc, "passkey_confirm=ok") {
		t.Fatalf("Location = %q, want passkey_confirm=ok (stale bind cookie shadowed passkey confirm)", loc)
	}
}
