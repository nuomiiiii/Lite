package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/models"
)

func TestConfirmPasskeyExternalAccountClearsStaleBindCookie(t *testing.T) {
	gin.SetMode(gin.TestMode)
	user := models.User{
		UUID:     uuid.NewString(),
		Username: "oauth-confirm-" + uuid.NewString()[:8],
		Passwd:   "unused",
		SSOID:    "github_" + uuid.NewString()[:8],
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

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodGet, "/api/admin/oauth2/passkey/confirm", nil)
	req.AddCookie(&http.Cookie{Name: "session_token", Value: sess})
	req.AddCookie(&http.Cookie{Name: "binding_external_account", Value: user.UUID})
	c.Request = req

	ConfirmPasskeyExternalAccount(c)
	if w.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", w.Code)
	}
	var clearedBind, setConfirm bool
	for _, ck := range w.Result().Cookies() {
		if ck.Name == "binding_external_account" && ck.MaxAge < 0 {
			clearedBind = true
		}
		if ck.Name == "passkey_confirm_account" && ck.Value == user.UUID && ck.HttpOnly && ck.SameSite == http.SameSiteLaxMode {
			setConfirm = true
		}
	}
	if !clearedBind {
		t.Fatal("ConfirmPasskeyExternalAccount did not clear stale binding_external_account cookie")
	}
	if !setConfirm {
		t.Fatal("ConfirmPasskeyExternalAccount did not set passkey_confirm_account cookie")
	}
}
