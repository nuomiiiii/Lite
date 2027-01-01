package clients

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nuomiiiii/lite/database/models"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestSaveClientRejectsDisallowedSensitiveFields(t *testing.T) {
	dsn := fmt.Sprintf("file:client-allowlist-%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.Client{}, &models.BillingPriceVersion{}, &models.ClientDeploymentProfile{}))

	cli := models.Client{
		UUID:                   "node-allowlist-1",
		Token:                  "original-secret-token",
		Name:                   "Original",
		RemoteProtocol:         1,
		RemoteControlEnabled:   false,
		RemoteControlProtected: true,
		MCPFull:                false,
		MCPFullVersion:         0,
	}
	require.NoError(t, db.Create(&cli).Error)

	disallowed := []map[string]interface{}{
		{"uuid": cli.UUID, "token": "attacker-token"},
		{"uuid": cli.UUID, "previous_token": "attacker-prev"},
		{"uuid": cli.UUID, "remote_control_enabled": true},
		{"uuid": cli.UUID, "remote_control_protected": false},
		{"uuid": cli.UUID, "remote_protocol": 9},
		{"uuid": cli.UUID, "mcp_full": true},
		{"uuid": cli.UUID, "mcp_full_version": 2},
		{"uuid": cli.UUID, "traffic_reset_cycle": "2099-01"},
		{"uuid": cli.UUID, "name": "Renamed", "token": "sneaky-token"},
	}
	for _, payload := range disallowed {
		_, err := saveClientWithDispatch(db, payload, "")
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrFieldNotEditable), "payload %v err = %v", payload, err)
	}

	var stored models.Client
	require.NoError(t, db.Where("uuid = ?", cli.UUID).First(&stored).Error)
	require.Equal(t, "original-secret-token", stored.Token)
	require.Equal(t, "Original", stored.Name)
	require.False(t, stored.RemoteControlEnabled)
	require.True(t, stored.RemoteControlProtected)
	require.False(t, stored.MCPFull)

	// Allowed editable fields still succeed.
	_, err = saveClientWithDispatch(db, map[string]interface{}{
		"uuid":  cli.UUID,
		"name":  "Updated",
		"group": "prod",
	}, "")
	require.NoError(t, err)
	require.NoError(t, db.Where("uuid = ?", cli.UUID).First(&stored).Error)
	require.Equal(t, "Updated", stored.Name)
	require.Equal(t, "prod", stored.Group)
	require.Equal(t, "original-secret-token", stored.Token)
}

func TestSaveClientInfoIgnoresDisallowedAgentFields(t *testing.T) {
	dsn := fmt.Sprintf("file:agent-basicinfo-allowlist-%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.Client{}))

	cli := models.Client{
		UUID:                   "node-agent-allowlist-1",
		Token:                  "real-token",
		PreviousToken:          "prev-token",
		Name:                   "NodeName",
		Hidden:                 true,
		Price:                  99.5,
		PublicRemark:           "clean",
		RemoteControlProtected: true,
	}
	require.NoError(t, db.Create(&cli).Error)

	err = saveClientInfoWithAutoOrder(db, map[string]interface{}{
		"uuid":                   cli.UUID,
		"cpu_name":               "EPYC 9654",
		"cpu_cores":              8,
		"version":                "2.4.1",
		"token":                  "hijacked-token",
		"previous_token":         "hijacked-prev",
		"RemoteControlProtected": false,
		"hidden":                 false,
		"name":                   "Defaced",
		"public_remark":          "<script>alert(1)</script>",
		"price":                  0,
		"mcp_full":               true,
	}, false)
	require.NoError(t, err)

	var stored models.Client
	require.NoError(t, db.Where("uuid = ?", cli.UUID).First(&stored).Error)
	require.Equal(t, "EPYC 9654", stored.CpuName)
	require.Equal(t, 8, stored.CpuCores)
	require.Equal(t, "2.4.1", stored.Version)
	require.Equal(t, "real-token", stored.Token)
	require.Equal(t, "prev-token", stored.PreviousToken)
	require.True(t, stored.RemoteControlProtected)
	require.True(t, stored.Hidden)
	require.Equal(t, "NodeName", stored.Name)
	require.Equal(t, "clean", stored.PublicRemark)
	require.Equal(t, 99.5, stored.Price)
	require.False(t, stored.MCPFull)
}
