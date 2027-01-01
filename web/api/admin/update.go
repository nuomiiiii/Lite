package admin

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/database/auditlog"
	"github.com/nuomiiiii/lite/utils/geoip"
	"github.com/nuomiiiii/lite/web/api"
	"github.com/nuomiiiii/lite/web/remotectl"
)

// update.go
// 文件/二进制/敏感操作类的更新接口，保留为 REST handler（不走 RPC 桥）。
// 由原 web/api/admin/update/ 子包合并而来。

func UpdateUser(c *gin.Context) {
	var req struct {
		Uuid       string          `json:"uuid" binding:"required"`
		Name       *string         `json:"username"`
		Password   *string         `json:"password"`
		SsoType    *string         `json:"sso_type"`
		TwoFa      string          `json:"2fa_code"`
		CeremonyID string          `json:"ceremony_id"`
		Credential json.RawMessage `json:"credential"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondError(c, 400, "Invalid or missing request body: "+err.Error())
		return
	}
	currentUUID, _ := c.Get("uuid")
	currentUUIDStr, _ := currentUUID.(string)
	if currentUUIDStr == "" || req.Uuid != currentUUIDStr {
		api.RespondError(c, http.StatusForbidden, "Cannot modify another user account")
		return
	}
	if req.Password == nil && req.Name == nil {
		api.RespondError(c, 400, "At least one field (username or password) must be provided")
		return
	}
	if req.Name != nil && len(*req.Name) < 3 {
		api.RespondError(c, 400, "Username must be at least 3 characters long")
		return
	}
	if req.Password != nil {
		if err := accounts.ValidateNewPassword(*req.Password); err != nil {
			api.RespondError(c, 400, err.Error())
			return
		}
	}
	if req.Password != nil {
		c.Set("2fa_code", req.TwoFa)
		api.SetSensitivePasskey(c, req.CeremonyID, req.Credential)
		if err := api.VerifySensitive2FA(c); err != nil {
			status := http.StatusUnauthorized
			if api.IsSensitive2FARateLimited(err) {
				status = http.StatusTooManyRequests
			}
			api.RespondError(c, status, err.Error())
			return
		}
	}
	if err := accounts.UpdateUser(req.Uuid, req.Name, req.Password, req.SsoType); err != nil {
		if accounts.IsPasswordBusy(err) {
			api.RespondError(c, http.StatusTooManyRequests, err.Error())
			return
		}
		api.RespondError(c, 500, "Failed to update user: "+err.Error())
		return
	}
	if req.Password != nil {
		remotectl.RevokeUser(req.Uuid)
	}
	uuid, _ := c.Get("uuid")
	auditlog.Event(c.ClientIP(), uuid.(string), "warn", "audit.user_update", nil)
	api.RespondSuccess(c, gin.H{"uuid": req.Uuid})
}

func UpdateMmdbGeoIP(c *gin.Context) {
	if err := geoip.UpdateDatabase(); err != nil {
		api.RespondError(c, 500, "Failed to update GeoIP database "+err.Error())
		return
	}
	uuid, _ := c.Get("uuid")
	auditlog.Event(c.ClientIP(), uuid.(string), "info", "audit.geoip_update", nil)
	api.RespondSuccess(c, nil)
}

func UploadFavicon(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 5<<20) // 5MB
	data, err := io.ReadAll(c.Request.Body)
	if err != nil {
		if strings.Contains(err.Error(), "request body too large") {
			api.RespondError(c, http.StatusRequestEntityTooLarge, "File too large. Maximum size is 5MB")
		} else {
			api.RespondError(c, http.StatusBadRequest, err.Error())
		}
		return
	}
	if err := os.WriteFile("./data/favicon.ico", data, 0644); err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to save favicon: "+err.Error())
		return
	}
	uuid, _ := c.Get("uuid")
	auditlog.Event(c.ClientIP(), uuid.(string), "info", "audit.favicon_upload", nil)
	api.RespondSuccess(c, nil)
}

func DeleteFavicon(c *gin.Context) {
	if err := os.Remove("./data/favicon.ico"); err != nil {
		if !os.IsNotExist(err) {
			api.RespondError(c, http.StatusInternalServerError, "Failed to delete favicon: "+err.Error())
			return
		}
	}
	uuid, _ := c.Get("uuid")
	auditlog.Event(c.ClientIP(), uuid.(string), "info", "audit.favicon_restore", nil)
	api.RespondSuccess(c, nil)
}
