package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/database/clients"
	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/database/trafficledger"
	"github.com/nuomiiiii/lite/pkg/config"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
)

const (
	wsClientsSnapshotTTL = 500 * time.Millisecond
	wsClientsReadLimit   = 4096
	wsClientsReadTimeout = 60 * time.Second
)

type wsClientsSnapshotKey struct {
	db       *gorm.DB
	cacheGen uint64
	isLogin  bool
	group    string
}

type wsClientsSnapshotEntry struct {
	payload []byte
	expires time.Time
}

var (
	wsSnapshotMu     sync.RWMutex
	wsSnapshotGen    uint64
	wsSnapshotCache  = make(map[wsClientsSnapshotKey]wsClientsSnapshotEntry)
	wsSnapshotFlight singleflight.Group
)

func init() {
	trafficledger.OnCalibrationInvalidated(invalidateWSSnapshotCache)
}

func invalidateWSSnapshotCache() {
	wsSnapshotMu.Lock()
	wsSnapshotGen++
	wsSnapshotCache = make(map[wsClientsSnapshotKey]wsClientsSnapshotEntry)
	wsSnapshotMu.Unlock()
}

type wsClientsPayload struct {
	Online []string             `json:"online"`
	Data   map[string]v2.Report `json:"data"`
}

type wsClientMetaCacheEntry struct {
	db       *gorm.DB
	cacheGen uint64
	hidden   map[string]bool
	groups   map[string]string
}

var (
	wsClientMetaMu    sync.RWMutex
	wsClientMetaCache wsClientMetaCacheEntry
)

func loadWSClientMetadata(db *gorm.DB) (map[string]bool, map[string]string, error) {
	if db == nil {
		return nil, nil, fmt.Errorf("database unavailable")
	}
	gen := clients.CacheGeneration()
	wsClientMetaMu.RLock()
	if wsClientMetaCache.db == db && wsClientMetaCache.cacheGen == gen && wsClientMetaCache.hidden != nil {
		hidden, groups := wsClientMetaCache.hidden, wsClientMetaCache.groups
		wsClientMetaMu.RUnlock()
		return hidden, groups, nil
	}
	wsClientMetaMu.RUnlock()

	var rows []struct {
		UUID   string
		Hidden bool
		Group  string
	}
	if err := db.Model(&models.Client{}).Select("uuid", "hidden", "group").Scan(&rows).Error; err != nil {
		// Fail closed: never cache an empty hidden map on transient DB errors.
		return nil, nil, err
	}
	hidden := make(map[string]bool, len(rows))
	groups := make(map[string]string, len(rows))
	for _, cli := range rows {
		if cli.Hidden {
			hidden[cli.UUID] = true
		}
		if cli.Group != "" {
			groups[cli.UUID] = cli.Group
		}
	}

	wsClientMetaMu.Lock()
	if clients.CacheGeneration() == gen {
		wsClientMetaCache = wsClientMetaCacheEntry{
			db:       db,
			cacheGen: gen,
			hidden:   hidden,
			groups:   groups,
		}
	}
	wsClientMetaMu.Unlock()
	return hidden, groups, nil
}

func buildWSClientsPayload(ctx context.Context, db *gorm.DB, isLogin bool, group, targetUUID string) (wsClientsPayload, error) {
	resp := wsClientsPayload{
		Online: []string{},
		Data:   map[string]v2.Report{},
	}
	var allHidden map[string]bool
	var allGroups map[string]string
	if !isLogin || group != "" {
		var err error
		allHidden, allGroups, err = loadWSClientMetadata(db)
		if err != nil {
			return resp, err
		}
	}
	visible := func(key string) bool {
		if targetUUID != "" && key != targetUUID {
			return false
		}
		if !isLogin && allHidden[key] {
			return false
		}
		if group != "" && allGroups[key] != group {
			return false
		}
		return true
	}

	for _, key := range agent_runtime.GetAllOnlineUUIDs() {
		if !visible(key) {
			continue
		}
		resp.Online = append(resp.Online, key)
	}

	calibrated, _ := trafficledger.CurrentCalibratedCycleUsages(ctx, db, time.Now().UTC())
	for key, report := range agent_runtime.GetLatestReport() {
		if !visible(key) {
			continue
		}

		report.UUID = "" // 不暴露 uuid
		if report.CPU.Usage == 0 {
			report.CPU.Usage = 0.01
		}
		if usage, ok := calibrated[key]; ok {
			report.Network.TotalUp = usage.Up
			report.Network.TotalDown = usage.Down
		}
		resp.Data[key] = *report
	}
	for key, usage := range calibrated {
		if _, exists := resp.Data[key]; exists || !visible(key) {
			continue
		}
		resp.Data[key] = v2.Report{
			Network: v2.NetworkReport{
				TotalUp:   usage.Up,
				TotalDown: usage.Down,
			},
		}
	}
	return resp, nil
}

func getCachedWSClientsSnapshot(ctx context.Context, db *gorm.DB, isLogin bool, group string) ([]byte, error) {
	cacheGen := clients.CacheGeneration()
	key := wsClientsSnapshotKey{
		db:       db,
		cacheGen: cacheGen,
		isLogin:  isLogin,
		group:    group,
	}
	now := time.Now()

	wsSnapshotMu.RLock()
	snapGen := wsSnapshotGen
	if entry, ok := wsSnapshotCache[key]; ok && now.Before(entry.expires) {
		wsSnapshotMu.RUnlock()
		return entry.payload, nil
	}
	wsSnapshotMu.RUnlock()

	sfKey := fmt.Sprintf("%p|%d|%d|%t|%s", db, cacheGen, snapGen, isLogin, group)
	val, err, _ := wsSnapshotFlight.Do(sfKey, func() (any, error) {
		checkNow := time.Now()
		wsSnapshotMu.RLock()
		if wsSnapshotGen == snapGen {
			if entry, ok := wsSnapshotCache[key]; ok && checkNow.Before(entry.expires) {
				wsSnapshotMu.RUnlock()
				return entry.payload, nil
			}
		}
		wsSnapshotMu.RUnlock()

		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		resp, buildErr := buildWSClientsPayload(loadCtx, db, isLogin, group, "")
		if buildErr != nil {
			return nil, buildErr
		}
		encoded, marshalErr := json.Marshal(gin.H{"status": "success", "data": resp})
		if marshalErr != nil {
			return nil, marshalErr
		}

		wsSnapshotMu.Lock()
		if wsSnapshotGen != snapGen {
			wsSnapshotMu.Unlock()
			return encoded, nil
		}
		if len(wsSnapshotCache) >= 32 {
			for k, v := range wsSnapshotCache {
				if !checkNow.Before(v.expires) {
					delete(wsSnapshotCache, k)
				}
			}
			if len(wsSnapshotCache) >= 32 {
				wsSnapshotCache = make(map[wsClientsSnapshotKey]wsClientsSnapshotEntry)
			}
		}
		wsSnapshotCache[key] = wsClientsSnapshotEntry{
			payload: encoded,
			expires: time.Now().Add(wsClientsSnapshotTTL),
		}
		wsSnapshotMu.Unlock()
		return encoded, nil
	})
	if err != nil {
		return nil, err
	}
	return val.([]byte), nil
}

func GetClients(c *gin.Context) {
	// 升级到ws
	if !IsWebSocketUpgrade(c) {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "Require WebSocket upgrade"})
		return
	}
	// Upgrade the HTTP connection to a WebSocket connection
	conn, err := UpgradeWebSocket(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "Failed to upgrade to WebSocket." + err.Error()})
		return
	}
	defer conn.Close()
	conn.SetReadLimit(wsClientsReadLimit)
	_ = conn.SetReadDeadline(time.Now().Add(wsClientsReadTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsClientsReadTimeout))
	})

	// 初始化用户信息
	session, _ := c.Cookie("session_token")
	authHeader := c.GetHeader("Authorization")
	isLogin := false
	isAPIKey := false
	sessionUserUUID := ""
	if user, err := accounts.GetUserBySession(session); err == nil && user.UUID != "" {
		isLogin = true
		sessionUserUUID = user.UUID
	} else if IsSiteAPIKey(authHeader) {
		isLogin = true
		isAPIKey = true
	}
	group := strings.TrimSpace(c.Query("group"))

	// 请求
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(wsClientsReadTimeout))

		if isLogin {
			if isAPIKey {
				if !IsSiteAPIKey(authHeader) {
					_ = conn.WriteJSON(gin.H{"status": "error", "error": "API key revoked"})
					return
				}
			} else if !accounts.SessionStillValid(sessionUserUUID, session) {
				_ = conn.WriteJSON(gin.H{"status": "error", "error": "Session expired"})
				return
			}
		} else {
			privateSite, cfgErr := config.GetAs[bool](config.PrivateSiteKey, false)
			if cfgErr != nil || (privateSite && !HasTempShareAccess(c)) {
				_ = conn.WriteJSON(gin.H{"status": "error", "error": "Private site is enabled, please login first."})
				return
			}
		}

		message := string(data)

		if message == "get" {
			payload, snapErr := getCachedWSClientsSnapshot(c.Request.Context(), dbcore.GetDBInstance(), isLogin, group)
			if snapErr != nil {
				if conn.WriteJSON(gin.H{"status": "error", "error": "Failed to load client status"}) != nil {
					return
				}
				continue
			}
			if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
				return
			}
			continue
		}

		if !strings.HasPrefix(message, "get ") {
			if conn.WriteJSON(gin.H{"status": "error", "error": "Invalid message"}) != nil {
				return
			}
			continue
		}
		uuID := strings.TrimSpace(strings.TrimPrefix(message, "get "))
		resp, payloadErr := buildWSClientsPayload(c.Request.Context(), dbcore.GetDBInstance(), isLogin, group, uuID)
		if payloadErr != nil {
			if conn.WriteJSON(gin.H{"status": "error", "error": "Failed to load client status"}) != nil {
				return
			}
			continue
		}
		if err := conn.WriteJSON(gin.H{"status": "success", "data": resp}); err != nil {
			return
		}
	}
}
