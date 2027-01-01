package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/pquerna/otp/totp"
)

func TestPasskeyAssertionFromBody(t *testing.T) {
	ceremonyID, credential := passkeyAssertionFromBody([]byte(`{"ceremony_id":"c1","credential":{"id":"cred"}}`))
	if ceremonyID != "c1" {
		t.Fatalf("ceremony id = %q", ceremonyID)
	}
	if !bytes.Contains(credential, []byte(`"id":"cred"`)) {
		t.Fatalf("credential = %s", credential)
	}

	ceremonyID, credential = passkeyAssertionFromBody([]byte(`{"otp":"123456"}`))
	if ceremonyID != "" || len(credential) != 0 {
		t.Fatalf("otp body should not look like a passkey: %q %s", ceremonyID, credential)
	}

	ceremonyID, credential = passkeyAssertionFromBody([]byte(`{"ceremony_id":"c1","credential":null}`))
	if ceremonyID != "c1" || credential != nil {
		t.Fatalf("null credential: %q %s", ceremonyID, credential)
	}
}

func TestPeekRequestBodyRespectsSizeCap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oversized := bytes.Repeat([]byte("a"), maxSensitive2FABodyBytes+128)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/admin/2fa/disable", bytes.NewReader(oversized))
	if got := peekRequestBody(c); got != nil {
		t.Fatalf("oversized peekRequestBody returned %d bytes, want nil", len(got))
	}
	restored, err := io.ReadAll(c.Request.Body)
	if err != nil || len(restored) != len(oversized) {
		t.Fatalf("restored body len = %d, err = %v, want %d", len(restored), err, len(oversized))
	}
}

func TestSensitive2FAThrottlesRepeatedFailures(t *testing.T) {
	db := dbcore.GetDBInstance()
	user := models.User{
		UUID:     uuid.NewString(),
		Username: "sens2fa-" + uuid.NewString()[:8],
		Passwd:   "unused",
	}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		accounts.ClearScopedFailures("198.51.100.7", sensitive2FAThrottleScope, user.UUID)
		_ = db.Where("uuid = ?", user.UUID).Delete(&models.User{}).Error
	})

	secret, _, err := accounts.Generate2Fa()
	if err != nil {
		t.Fatal(err)
	}
	validCode, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := accounts.Enable2Fa(user.UUID, secret, validCode); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 5; i++ {
		err := VerifySensitive2FACoreWithIP(user.UUID, "000000", "198.51.100.7", false)
		if err == nil || IsSensitive2FARateLimited(err) {
			t.Fatalf("attempt %d err = %v, want invalid 2FA", i+1, err)
		}
	}
	err = VerifySensitive2FACoreWithIP(user.UUID, validCode, "198.51.100.7", false)
	if !IsSensitive2FARateLimited(err) {
		t.Fatalf("6th attempt err = %v, want rate limited", err)
	}
}
