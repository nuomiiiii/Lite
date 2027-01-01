package public

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/database/auditlog"
	"github.com/nuomiiiii/lite/pkg/config"
	"github.com/nuomiiiii/lite/web/api"
	"github.com/nuomiiiii/lite/web/remotectl"

	"github.com/gin-gonic/gin"
)

type LoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	TwoFa    string `json:"2fa_code"`
}

func sessionCookieMaxAgeSeconds() int {
	return accounts.SessionTTLSeconds()
}

func setSessionCookie(c *gin.Context, value string, maxAge int) {
	api.SetAuthCookie(c, "session_token", value, "/", maxAge)
}

func Login(c *gin.Context) {
	DisablePasswordLogin, _ := config.GetAs[bool](config.DisablePasswordLoginKey, false)
	if DisablePasswordLogin {
		api.RespondError(c, http.StatusForbidden, "Password login is disabled")
		return
	}

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10)
	bodyBytes, err := io.ReadAll(c.Request.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			api.RespondError(c, http.StatusRequestEntityTooLarge, "Request body too large")
			return
		}
		api.RespondError(c, http.StatusBadRequest, "Invalid request body: "+err.Error())
		return
	}
	var data LoginRequest
	err = json.Unmarshal(bodyBytes, &data)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid request body: "+err.Error())
		return
	}
	if data.Username == "" || data.Password == "" {
		api.RespondError(c, http.StatusBadRequest, "Invalid request body: Username and password are required")
		return
	}

	uuid, err := accounts.AuthenticatePassword(data.Username, data.Password, c.ClientIP())
	if accounts.IsPasswordBusy(err) {
		api.RespondError(c, http.StatusTooManyRequests, err.Error())
		return
	}
	if err != nil || uuid == "" {
		api.RespondError(c, http.StatusUnauthorized, "Invalid credentials")
		return
	}
	user, err := accounts.GetUserByUUID(uuid)
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to verify login")
		return
	}
	if user.TwoFactor != "" {
		if strings.TrimSpace(data.TwoFa) == "" {
			api.RespondError(c, http.StatusUnauthorized, "2FA code is required")
			return
		}
		ok, verifyErr := accounts.Verify2FaWithIP(uuid, data.TwoFa, c.ClientIP())
		if verifyErr != nil {
			api.RespondError(c, http.StatusInternalServerError, "Failed to verify login")
			return
		}
		if !ok {
			accounts.RecordLoginFailure(c.ClientIP(), data.Username)
			api.RespondError(c, http.StatusUnauthorized, "Invalid credentials")
			return
		}
	}
	session, err := accounts.CreateSession(uuid, sessionCookieMaxAgeSeconds(), c.Request.UserAgent(), c.ClientIP(), "password")
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to create session: "+err.Error())
		return
	}
	setSessionCookie(c, session, sessionCookieMaxAgeSeconds())
	accounts.ClearLoginFailures(c.ClientIP(), data.Username)
	auditlog.Event(c.ClientIP(), uuid, "login", "audit.login_password", nil)
	api.RespondSuccess(c, gin.H{})
}
func Logout(c *gin.Context) {
	session, _ := c.Cookie("session_token")
	accounts.DeleteSession(session)
	remotectl.RevokeLogin(session)
	setSessionCookie(c, "", -1)
	auditlog.Event(c.ClientIP(), "", "logout", "audit.logout", nil)
	c.Redirect(302, "/")
}
