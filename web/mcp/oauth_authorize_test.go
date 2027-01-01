package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/pkg/rpc"
	"github.com/nuomiiiii/lite/web/api"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestCreateAuthorizationRequestReusesIdenticalPending(t *testing.T) {
	db := openMCPAuthTestDB(t)
	old := database
	database = func() *gorm.DB { return db }
	t.Cleanup(func() { database = old })

	now := time.Now().UTC()
	first, err := createAuthorizationRequest(sampleAuthRequest("cli-a", "https://app.example/cb", "state-1", "challenge-1", now))
	if err != nil {
		t.Fatal(err)
	}
	second, err := createAuthorizationRequest(sampleAuthRequest("cli-a", "https://app.example/cb", "state-1", "challenge-1", now.Add(time.Second)))
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID {
		t.Fatalf("identical authorize created %s, want reuse of %s", second.ID, first.ID)
	}
	var count int64
	if err := db.Model(&models.MCPAuthorizationRequest{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("pending rows = %d, want 1", count)
	}
}

func TestCreateAuthorizationRequestKeepsDifferentPKCE(t *testing.T) {
	db := openMCPAuthTestDB(t)
	old := database
	database = func() *gorm.DB { return db }
	t.Cleanup(func() { database = old })

	now := time.Now().UTC()
	first, err := createAuthorizationRequest(sampleAuthRequest("cli-a", "https://app.example/cb", "state-1", "challenge-1", now))
	if err != nil {
		t.Fatal(err)
	}
	second, err := createAuthorizationRequest(sampleAuthRequest("cli-a", "https://app.example/cb", "state-1", "challenge-2", now))
	if err != nil {
		t.Fatal(err)
	}
	if second.ID == first.ID {
		t.Fatal("different PKCE must not reuse the pending request")
	}
}

func TestRegisterQueuesPendingAndAuthorizeReusesID(t *testing.T) {
	db := openMCPAuthTestDB(t)
	old := database
	database = func() *gorm.DB { return db }
	t.Cleanup(func() { database = old })

	now := time.Now().UTC()
	client := models.MCPClient{ClientID: "cli-reg", ClientName: "Codex"}
	if err := queueRegisteredClientAuthorization(client, "http://127.0.0.1:49981/cb", now); err != nil {
		t.Fatal(err)
	}
	pending, err := pendingAuthorizationRequests(now, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending after register = %d, want 1", len(pending))
	}
	if authorizationRequestReady(pending[0]) {
		t.Fatal("register placeholder must not be ready until authorize")
	}
	attached, err := createAuthorizationRequest(sampleAuthRequest("cli-reg", "http://127.0.0.1:49981/cb", "state-1", "challenge-1", now.Add(time.Second)))
	if err != nil {
		t.Fatal(err)
	}
	if attached.ID != pending[0].ID {
		t.Fatalf("authorize id = %s, want reuse of %s", attached.ID, pending[0].ID)
	}
	if !authorizationRequestReady(attached) {
		t.Fatal("authorize must attach PKCE onto the register placeholder")
	}
	var count int64
	if err := db.Model(&models.MCPAuthorizationRequest{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("rows = %d, want 1 after attach", count)
	}
}

func TestDeniedClientBlocksLaterAuthorize(t *testing.T) {
	db := openMCPAuthTestDB(t)
	old := database
	database = func() *gorm.DB { return db }
	t.Cleanup(func() { database = old })

	now := time.Now().UTC()
	client := models.MCPClient{ClientID: "cli-denied", ClientName: "Codex"}
	if err := queueRegisteredClientAuthorization(client, "http://127.0.0.1:49981/cb", now); err != nil {
		t.Fatal(err)
	}
	pending, err := pendingAuthorizationRequests(now, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending = %d, want 1", len(pending))
	}
	if err := db.Model(&pending[0]).Update("status", statusDenied).Error; err != nil {
		t.Fatal(err)
	}
	_, err = createAuthorizationRequest(sampleAuthRequest("cli-denied", "http://127.0.0.1:49981/cb", "state-1", "challenge-1", now.Add(time.Second)))
	if !errors.Is(err, errAuthorizationDenied) {
		t.Fatalf("authorize after deny = %v, want errAuthorizationDenied", err)
	}
	var count int64
	if err := db.Model(&models.MCPAuthorizationRequest{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("rows = %d, want 1 denied placeholder and no new pending", count)
	}
	live, err := pendingAuthorizationRequests(now.Add(time.Second), 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 0 {
		t.Fatalf("pending after deny = %d, want 0", len(live))
	}
}

func TestPendingAuthorizationRequestsSkipsExpiredInGo(t *testing.T) {
	db := openMCPAuthTestDB(t)
	old := database
	database = func() *gorm.DB { return db }
	t.Cleanup(func() { database = old })

	now := time.Now().UTC()
	live, err := createAuthorizationRequest(sampleAuthRequest("cli-live", "https://app.example/cb", "state-live", "challenge-live", now))
	if err != nil {
		t.Fatal(err)
	}
	expired := sampleAuthRequest("cli-expired", "https://app.example/cb", "state-x", "challenge-x", now.Add(-time.Hour))
	expired.ExpiresAt = now.Add(-time.Minute)
	if _, err := createAuthorizationRequest(expired); err != nil {
		t.Fatal(err)
	}
	got, err := pendingAuthorizationRequests(now, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != live.ID {
		t.Fatalf("got %+v, want only %s", got, live.ID)
	}
}

func TestUniquePendingAuthorizationRequestsDropsExactDuplicates(t *testing.T) {
	rows := []models.MCPAuthorizationRequest{
		{ID: "ar_new", ClientID: "cli", RedirectURI: "https://cb", State: "s", CodeChallenge: "c", CodeChallengeMethod: pkceS256, Resource: "r", Scope: scopeAgentFull},
		{ID: "ar_old", ClientID: "cli", RedirectURI: "https://cb", State: "s", CodeChallenge: "c", CodeChallengeMethod: pkceS256, Resource: "r", Scope: scopeAgentFull},
		{ID: "ar_other", ClientID: "cli", RedirectURI: "https://cb", State: "s", CodeChallenge: "other", CodeChallengeMethod: pkceS256, Resource: "r", Scope: scopeAgentFull},
	}
	got := uniquePendingAuthorizationRequests(rows)
	if len(got) != 2 || got[0].ID != "ar_new" || got[1].ID != "ar_other" {
		t.Fatalf("got %+v", got)
	}
}

func sampleAuthRequest(clientID, redirect, state, challenge string, now time.Time) models.MCPAuthorizationRequest {
	return models.MCPAuthorizationRequest{
		ClientID:            clientID,
		RedirectURI:         redirect,
		State:               state,
		CodeChallenge:       challenge,
		CodeChallengeMethod: pkceS256,
		Resource:            "http://127.0.0.1:27777/mcp",
		Scope:               scopeAgentFull,
		Status:              statusPending,
		CreatedAt:           now,
		ExpiresAt:           now.Add(10 * time.Minute),
	}
}

func openMCPAuthTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:mcp-auth-"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.MCPAuthorizationRequest{}, &models.MCPClient{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func TestHandleAuthorizeValidatesClientAndRedirectBeforeOAuthErrorRedirect(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openMCPAuthTestDB(t)
	oldDB := database
	database = func() *gorm.DB { return db }
	t.Cleanup(func() { database = oldDB })

	oldEnabled := isMCPEnabled
	oldRemote := isRemoteMgmtEnabled
	isMCPEnabled = func() bool { return true }
	isRemoteMgmtEnabled = func() bool { return true }
	t.Cleanup(func() {
		isMCPEnabled = oldEnabled
		isRemoteMgmtEnabled = oldRemote
	})

	if err := db.Create(&models.MCPClient{
		ClientID:     "cli-valid",
		ClientName:   "ValidClient",
		RedirectURIs: `["http://127.0.0.1:49981/cb"]`,
		CreatedAt:    time.Now().UTC(),
	}).Error; err != nil {
		t.Fatal(err)
	}

	for _, urlStr := range []string{
		"http://127.0.0.1:27777/oauth/authorize?client_id=unknown&redirect_uri=https://evil.example/cb&response_type=token",
		"http://127.0.0.1:27777/oauth/authorize?client_id=cli-valid&redirect_uri=https://evil.example/cb&response_type=token",
		"http://127.0.0.1:27777/oauth/authorize?client_id=cli-valid&redirect_uri=https://evil.example/cb&response_type=code",
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, urlStr, nil)
		handleAuthorize(c)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s -> status %d (location=%q), want 400 Bad Request", urlStr, rec.Code, rec.Header().Get("Location"))
		}
		if loc := rec.Header().Get("Location"); loc != "" {
			t.Fatalf("%s -> unexpected redirect Location %q", urlStr, loc)
		}
	}
}

func TestRequestIsHTTPSRequiresTrustedForwardedProxy(t *testing.T) {
	gin.SetMode(gin.TestMode)

	recPub := httptest.NewRecorder()
	cPub, _ := gin.CreateTestContext(recPub)
	reqPub := httptest.NewRequest(http.MethodGet, "http://panel.example/.well-known/oauth-authorization-server", nil)
	reqPub.RemoteAddr = "203.0.113.10:43000"
	reqPub.Header.Set("X-Forwarded-Proto", "https")
	cPub.Request = reqPub
	if requestIsHTTPS(cPub) {
		t.Fatal("public RemoteAddr must not spoof X-Forwarded-Proto: https")
	}

	recLoop := httptest.NewRecorder()
	cLoop, _ := gin.CreateTestContext(recLoop)
	reqLoop := httptest.NewRequest(http.MethodGet, "http://panel.example/.well-known/oauth-authorization-server", nil)
	reqLoop.RemoteAddr = "127.0.0.1:43000"
	reqLoop.Header.Set("X-Forwarded-Proto", "https")
	cLoop.Request = reqLoop
	if !requestIsHTTPS(cLoop) {
		t.Fatal("loopback reverse proxy X-Forwarded-Proto: https should be trusted")
	}

	recPriv := httptest.NewRecorder()
	cPriv, _ := gin.CreateTestContext(recPriv)
	reqPriv := httptest.NewRequest(http.MethodGet, "http://panel.example/.well-known/oauth-authorization-server", nil)
	reqPriv.RemoteAddr = "172.18.0.3:43000"
	reqPriv.Header.Set("X-Forwarded-Proto", "https")
	cPriv.Request = reqPriv
	if !requestIsHTTPS(cPriv) {
		t.Fatal("private network reverse proxy X-Forwarded-Proto: https should be trusted")
	}
}

func openMCPFullOAuthTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:mcp-oauth-full-"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if sqlDB, sqlErr := db.DB(); sqlErr == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	if err := db.AutoMigrate(
		&models.MCPAuthorizationRequest{},
		&models.MCPClient{},
		&models.MCPLease{},
		&models.MCPToken{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func resetMCPOAuthRateAndOwners(t *testing.T) {
	t.Helper()
	reset := func() {
		registerMu.Lock()
		registerHits = map[string][]time.Time{}
		registerMu.Unlock()
		authRateMu.Lock()
		authRateHits = map[string][]time.Time{}
		authRateMu.Unlock()
		authorizeMu.Lock()
		pendingAuthOwnerIP = map[string]string{}
		authorizeMu.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

func TestPlaceholderUpgradeEnforcesReadyCapAndRefreshesCreatedAt(t *testing.T) {
	db := openMCPFullOAuthTestDB(t)
	oldDB := database
	database = func() *gorm.DB { return db }
	t.Cleanup(func() { database = oldDB })
	resetMCPOAuthRateAndOwners(t)

	base := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)

	// 1. Placeholder upgrade refreshes created_at to the authorize timestamp.
	client := models.MCPClient{ClientID: "cli-refresh", ClientName: "Refresh", CreatedAt: base}
	if err := queueRegisteredClientAuthorization(client, "http://127.0.0.1:49981/cb", base); err != nil {
		t.Fatal(err)
	}
	upgradeTime := base.Add(2 * time.Minute)
	upgraded, err := createAuthorizationRequestForIP(
		sampleAuthRequest("cli-refresh", "http://127.0.0.1:49981/cb", "st-1", "ch-refresh", upgradeTime),
		"198.51.100.10",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !upgraded.CreatedAt.Equal(upgradeTime) {
		t.Fatalf("upgraded CreatedAt=%v, want refreshed %v", upgraded.CreatedAt, upgradeTime)
	}
	var reloaded models.MCPAuthorizationRequest
	if err := db.Where("id = ?", upgraded.ID).First(&reloaded).Error; err != nil {
		t.Fatal(err)
	}
	if !reloaded.CreatedAt.UTC().Equal(upgradeTime) {
		t.Fatalf("persisted CreatedAt=%v, want %v", reloaded.CreatedAt.UTC(), upgradeTime)
	}

	// 2. Single IP upgrading > maxPendingAuthPerIP distinct placeholders is capped at maxPendingAuthPerIP.
	attackerIP := "203.0.113.50"
	for i := 0; i < maxPendingAuthPerIP+4; i++ {
		ts := upgradeTime.Add(time.Duration(i+1) * time.Second)
		cid := fmt.Sprintf("cli-single-ip-%d", i)
		if err := queueRegisteredClientAuthorization(models.MCPClient{ClientID: cid, CreatedAt: ts}, "http://127.0.0.1:49981/cb", ts); err != nil {
			t.Fatalf("queue %d: %v", i, err)
		}
		if _, err := createAuthorizationRequestForIP(
			sampleAuthRequest(cid, "http://127.0.0.1:49981/cb", fmt.Sprintf("st-%d", i), fmt.Sprintf("ch-%d", i), ts.Add(100*time.Millisecond)),
			attackerIP,
		); err != nil {
			t.Fatalf("upgrade %d: %v", i, err)
		}
	}
	var ipCount int64
	if err := db.Model(&models.MCPAuthorizationRequest{}).
		Where("status = ? AND code_challenge != '' AND client_id LIKE ?", statusPending, "cli-single-ip-%").
		Count(&ipCount).Error; err != nil {
		t.Fatal(err)
	}
	if ipCount != maxPendingAuthPerIP {
		t.Fatalf("single IP ready count=%d, want cap %d", ipCount, maxPendingAuthPerIP)
	}

	// 3. Multi-IP placeholder upgrades cannot bypass maxPendingAuthGlobal.
	for ipIdx := 0; ipIdx < 20; ipIdx++ {
		ip := fmt.Sprintf("203.0.113.%d", 100+ipIdx)
		for j := 0; j < maxPendingAuthPerIP; j++ {
			ts := upgradeTime.Add(time.Minute + time.Duration(ipIdx*10+j)*time.Second)
			cid := fmt.Sprintf("cli-multi-%d-%d", ipIdx, j)
			if err := queueRegisteredClientAuthorization(models.MCPClient{ClientID: cid, CreatedAt: ts}, "http://127.0.0.1:49981/cb", ts); err != nil {
				t.Fatal(err)
			}
			if _, err := createAuthorizationRequestForIP(
				sampleAuthRequest(cid, "http://127.0.0.1:49981/cb", "st", fmt.Sprintf("ch-%d-%d", ipIdx, j), ts.Add(100*time.Millisecond)),
				ip,
			); err != nil {
				t.Fatal(err)
			}
		}
	}
	var readyTotal int64
	if err := db.Model(&models.MCPAuthorizationRequest{}).
		Where("status = ? AND code_challenge != ''", statusPending).
		Count(&readyTotal).Error; err != nil {
		t.Fatal(err)
	}
	if readyTotal > maxPendingAuthGlobal {
		t.Fatalf("global ready pending count=%d exceeds cap %d", readyTotal, maxPendingAuthGlobal)
	}
}

func TestFairShareEvictionPreservesQuietLegitimateAdminPendingAuth(t *testing.T) {
	db := openMCPFullOAuthTestDB(t)
	oldDB := database
	database = func() *gorm.DB { return db }
	t.Cleanup(func() { database = oldDB })
	resetMCPOAuthRateAndOwners(t)

	base := time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC)

	// Quiet legitimate admin creates the OLDEST pending authorization globally.
	legitClient := models.MCPClient{ClientID: "cli-legit-admin", ClientName: "LegitAdmin", CreatedAt: base}
	if err := queueRegisteredClientAuthorization(legitClient, "http://127.0.0.1:49981/cb", base); err != nil {
		t.Fatal(err)
	}
	legitReq, err := createAuthorizationRequestForIP(
		sampleAuthRequest("cli-legit-admin", "http://127.0.0.1:49981/cb", "legit-state", "legit-challenge", base.Add(time.Second)),
		"198.51.100.1",
	)
	if err != nil {
		t.Fatal(err)
	}

	// 12 attacker IPs flood 8 ready pending authorizations each (96 attempts > 64 global cap).
	for ipIdx := 0; ipIdx < 12; ipIdx++ {
		attackerIP := fmt.Sprintf("203.0.113.%d", ipIdx+1)
		for j := 0; j < 8; j++ {
			ts := base.Add(time.Duration(10+ipIdx*10+j) * time.Second)
			cid := fmt.Sprintf("cli-flood-%d-%d", ipIdx, j)
			if err := queueRegisteredClientAuthorization(models.MCPClient{ClientID: cid, CreatedAt: ts}, "http://127.0.0.1:49981/cb", ts); err != nil {
				t.Fatal(err)
			}
			if _, err := createAuthorizationRequestForIP(
				sampleAuthRequest(cid, "http://127.0.0.1:49981/cb", "atk", fmt.Sprintf("ch-%d-%d", ipIdx, j), ts.Add(100*time.Millisecond)),
				attackerIP,
			); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Legitimate admin's pending authorization MUST survive untouched.
	var stored models.MCPAuthorizationRequest
	if err := db.Where("id = ? AND status = ?", legitReq.ID, statusPending).First(&stored).Error; err != nil {
		t.Fatalf("quiet legitimate admin pending auth %s was evicted: %v", legitReq.ID, err)
	}

	// Global ready pending count stays strictly capped at maxPendingAuthGlobal.
	var readyRows []models.MCPAuthorizationRequest
	if err := db.Where("status = ? AND code_challenge != ''", statusPending).Find(&readyRows).Error; err != nil {
		t.Fatal(err)
	}
	if len(readyRows) != maxPendingAuthGlobal {
		t.Fatalf("ready count=%d, want %d", len(readyRows), maxPendingAuthGlobal)
	}
	authorizeMu.Lock()
	perIP := map[string]int{}
	for _, row := range readyRows {
		perIP[pendingAuthOwnerIP[row.ID]]++
	}
	authorizeMu.Unlock()
	for ip, count := range perIP {
		if count > maxPendingAuthPerIP {
			t.Fatalf("IP %s holds %d ready pending requests, exceeds per-IP cap %d", ip, count, maxPendingAuthPerIP)
		}
	}
}

func TestOAuthRegisterNeverLocksOutUnderRegisterAuthorizeFlood(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openMCPFullOAuthTestDB(t)
	oldDB := database
	oldEnabled := isMCPEnabled
	oldRemote := isRemoteMgmtEnabled
	database = func() *gorm.DB { return db }
	isMCPEnabled = func() bool { return true }
	isRemoteMgmtEnabled = func() bool { return true }
	t.Cleanup(func() {
		database = oldDB
		isMCPEnabled = oldEnabled
		isRemoteMgmtEnabled = oldRemote
	})
	resetMCPOAuthRateAndOwners(t)

	registerClient := func(remoteIP, name string) (int, string) {
		body, _ := json.Marshal(map[string]any{
			"client_name":   name,
			"redirect_uris": []string{"http://127.0.0.1:49981/cb"},
		})
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/oauth/register", bytes.NewReader(body))
		req.RemoteAddr = remoteIP + ":50000"
		req.Header.Set("Content-Type", "application/json")
		c.Request = req
		handleRegister(c)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		cid, _ := out["client_id"].(string)
		return rec.Code, cid
	}

	authorizeClient := func(remoteIP, clientID, challenge string) int {
		u := "http://127.0.0.1:27777/oauth/authorize?" + url.Values{
			"client_id":             {clientID},
			"redirect_uri":          {"http://127.0.0.1:49981/cb"},
			"response_type":         {"code"},
			"code_challenge":        {challenge},
			"code_challenge_method": {pkceS256},
			"state":                 {"s1"},
		}.Encode()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		req := httptest.NewRequest(http.MethodGet, u, nil)
		req.RemoteAddr = remoteIP + ":50001"
		c.Request = req
		handleAuthorize(c)
		return rec.Code
	}

	// 40 attacker IPs alternating register + authorize 8 times each (320 > maxUnusedMCPClients=256).
	for ipIdx := 0; ipIdx < 40; ipIdx++ {
		ip := fmt.Sprintf("198.51.100.%d", ipIdx+1)
		for j := 0; j < 8; j++ {
			regCode, cid := registerClient(ip, fmt.Sprintf("atk-%d-%d", ipIdx, j))
			if regCode != http.StatusCreated || cid == "" {
				t.Fatalf("attacker %s #%d register status=%d cid=%q, want 201", ip, j, regCode, cid)
			}
			authCode := authorizeClient(ip, cid, fmt.Sprintf("challenge-%d-%d", ipIdx, j))
			if authCode != http.StatusFound {
				t.Fatalf("attacker %s #%d authorize status=%d, want 302", ip, j, authCode)
			}
		}
	}

	var readyCount int64
	if err := db.Model(&models.MCPAuthorizationRequest{}).
		Where("status = ? AND code_challenge != ''", statusPending).
		Count(&readyCount).Error; err != nil {
		t.Fatal(err)
	}
	if readyCount > maxPendingAuthGlobal {
		t.Fatalf("ready pending count=%d exceeds global cap %d", readyCount, maxPendingAuthGlobal)
	}
	if unused := unusedMCPClientCount(); unused > maxUnusedMCPClients {
		t.Fatalf("unused clients=%d exceeds cap %d", unused, maxUnusedMCPClients)
	}

	// A brand-new legitimate client MUST still be able to register without hitting 429 lockout.
	legitCode, legitCID := registerClient("203.0.113.250", "LegitimateClient")
	if legitCode != http.StatusCreated || legitCID == "" {
		t.Fatalf("legitimate register locked out: status=%d cid=%q, want 201", legitCode, legitCID)
	}
}

func TestConcurrentHandleRegisterDoesNotOvershootUnusedCap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openMCPFullOAuthTestDB(t)
	oldDB := database
	oldEnabled := isMCPEnabled
	oldRemote := isRemoteMgmtEnabled
	database = func() *gorm.DB { return db }
	isMCPEnabled = func() bool { return true }
	isRemoteMgmtEnabled = func() bool { return true }
	t.Cleanup(func() {
		database = oldDB
		isMCPEnabled = oldEnabled
		isRemoteMgmtEnabled = oldRemote
	})
	resetMCPOAuthRateAndOwners(t)

	// Pre-populate 250 unused clients so a concurrent burst of 20 would overshoot 256 if unsynchronized.
	base := time.Now().UTC().Add(-time.Minute)
	for i := 0; i < maxUnusedMCPClients-6; i++ {
		if err := db.Create(&models.MCPClient{
			ClientID:                fmt.Sprintf("cli-seed-%03d", i),
			ClientName:              "seed",
			RedirectURIs:            `["http://127.0.0.1:49981/cb"]`,
			TokenEndpointAuthMethod: "none",
			CreatedAt:               base.Add(time.Duration(i) * time.Millisecond),
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	const burst = 20
	var wg sync.WaitGroup
	codes := make([]int, burst)
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			body, _ := json.Marshal(map[string]any{
				"client_name":   fmt.Sprintf("burst-%d", idx),
				"redirect_uris": []string{"http://127.0.0.1:49981/cb"},
			})
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/oauth/register", bytes.NewReader(body))
			req.RemoteAddr = fmt.Sprintf("198.51.101.%d:51000", idx+1)
			req.Header.Set("Content-Type", "application/json")
			c.Request = req
			handleRegister(c)
			codes[idx] = rec.Code
		}(i)
	}
	wg.Wait()

	for i, code := range codes {
		if code != http.StatusCreated {
			t.Fatalf("burst[%d] status=%d, want 201", i, code)
		}
	}
	if unused := unusedMCPClientCount(); unused > maxUnusedMCPClients {
		t.Fatalf("concurrent register overshot cap: unused=%d, want <= %d", unused, maxUnusedMCPClients)
	}
}

func TestListAuthorizationRequestsReturnsBeyondTwentyFairShareCap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openMCPFullOAuthTestDB(t)
	oldDB := database
	database = func() *gorm.DB { return db }
	t.Cleanup(func() { database = oldDB })
	resetMCPOAuthRateAndOwners(t)

	base := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

	// Quiet legitimate admin creates the OLDEST pending authorization globally.
	legitClient := models.MCPClient{
		ClientID:     "cli-legit-list",
		ClientName:   "LegitAdminList",
		RedirectURIs: `["http://127.0.0.1:49981/cb"]`,
		CreatedAt:    base,
	}
	if err := db.Create(&legitClient).Error; err != nil {
		t.Fatal(err)
	}
	legitReq, err := createAuthorizationRequestForIP(
		sampleAuthRequest(legitClient.ClientID, "http://127.0.0.1:49981/cb", "legit-state", "legit-challenge", base.Add(time.Second)),
		"198.51.100.1",
	)
	if err != nil {
		t.Fatal(err)
	}
	// Keep expires_at in the future relative to real wall clock for listAuthorizationRequests.
	liveNow := time.Now().UTC()
	if err := db.Model(&models.MCPAuthorizationRequest{}).Where("id = ?", legitReq.ID).Updates(map[string]any{
		"created_at": liveNow.Add(-5 * time.Minute),
		"expires_at": liveNow.Add(10 * time.Minute),
	}).Error; err != nil {
		t.Fatal(err)
	}

	// 5 attacker IPs flood 6 ready pending authorizations each (30 newer requests > old limit 20).
	for ipIdx := 0; ipIdx < 5; ipIdx++ {
		attackerIP := fmt.Sprintf("203.0.113.%d", ipIdx+1)
		for j := 0; j < maxPendingAuthPerIP; j++ {
			ts := liveNow.Add(-time.Minute + time.Duration(ipIdx*10+j)*time.Second)
			cid := fmt.Sprintf("cli-list-flood-%d-%d", ipIdx, j)
			if err := db.Create(&models.MCPClient{
				ClientID:     cid,
				ClientName:   cid,
				RedirectURIs: `["http://127.0.0.1:49981/cb"]`,
				CreatedAt:    ts,
			}).Error; err != nil {
				t.Fatal(err)
			}
			req := sampleAuthRequest(cid, "http://127.0.0.1:49981/cb", "atk", fmt.Sprintf("ch-%d-%d", ipIdx, j), ts)
			req.ExpiresAt = liveNow.Add(10 * time.Minute)
			if _, err := createAuthorizationRequestForIP(req, attackerIP); err != nil {
				t.Fatal(err)
			}
		}
	}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:27777/api/admin/mcp/authorization-requests", nil)
	req.Host = "127.0.0.1:27777"
	req.AddCookie(&http.Cookie{Name: "session_token", Value: "admin-sess"})
	c.Request = req
	api.SetPrincipal(c, rpc.NewUserPrincipal("admin-1"))

	listAuthorizationRequests(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("listAuthorizationRequests status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data struct {
			Requests []struct {
				ID string `json:"id"`
			} `json:"requests"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Data.Requests) != 31 {
		t.Fatalf("returned %d requests, want 31 (must not truncate at 20)", len(resp.Data.Requests))
	}
	foundLegit := false
	for _, item := range resp.Data.Requests {
		if item.ID == legitReq.ID {
			foundLegit = true
			break
		}
	}
	if !foundLegit {
		t.Fatalf("legitimate admin pending auth %s was pushed off listAuthorizationRequests", legitReq.ID)
	}
}

func TestHandleAuthorizeRejectsClientEvictedBeforeLock(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openMCPFullOAuthTestDB(t)
	oldDB := database
	oldEnabled := isMCPEnabled
	oldRemote := isRemoteMgmtEnabled
	oldHook := beforeAuthorizeCommitFn
	database = func() *gorm.DB { return db }
	isMCPEnabled = func() bool { return true }
	isRemoteMgmtEnabled = func() bool { return true }
	t.Cleanup(func() {
		database = oldDB
		isMCPEnabled = oldEnabled
		isRemoteMgmtEnabled = oldRemote
		beforeAuthorizeCommitFn = oldHook
	})
	resetMCPOAuthRateAndOwners(t)

	now := time.Now().UTC()
	if err := db.Create(&models.MCPClient{
		ClientID:     "cli-evicted-toctou",
		ClientName:   "EvictedClient",
		RedirectURIs: `["http://127.0.0.1:49981/cb"]`,
		CreatedAt:    now,
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Simulate handleRegister evicting the unused client in the TOCTOU window
	// between handleAuthorize's initial loadClient and acquiring authorizeMu.
	beforeAuthorizeCommitFn = func() {
		if err := db.Where("client_id = ?", "cli-evicted-toctou").Delete(&models.MCPClient{}).Error; err != nil {
			t.Errorf("delete client during TOCTOU hook: %v", err)
		}
	}

	u := "http://127.0.0.1:27777/oauth/authorize?" + url.Values{
		"client_id":             {"cli-evicted-toctou"},
		"redirect_uri":          {"http://127.0.0.1:49981/cb"},
		"response_type":         {"code"},
		"code_challenge":        {"challenge-toctou"},
		"code_challenge_method": {pkceS256},
		"state":                 {"s1"},
	}.Encode()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodGet, u, nil)
	req.RemoteAddr = "198.51.100.77:50001"
	c.Request = req

	handleAuthorize(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("evicted client authorize status=%d loc=%q body=%q, want 400", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Fatalf("evicted client authorize unexpectedly redirected to %q", loc)
	}
	var count int64
	if err := db.Model(&models.MCPAuthorizationRequest{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("evicted client received %d pending authorization requests, want 0", count)
	}

	// Also verify redirect URI mismatch inside authorizeMu is rejected.
	beforeAuthorizeCommitFn = nil
	if err := db.Create(&models.MCPClient{
		ClientID:     "cli-redirect-check",
		ClientName:   "RedirectCheck",
		RedirectURIs: `["http://127.0.0.1:49981/cb"]`,
		CreatedAt:    now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := createAuthorizedClientRequestForIP(
		sampleAuthRequest("cli-redirect-check", "https://evil.example/cb", "s", "ch", now),
		"198.51.100.77",
	); !errors.Is(err, errInvalidRedirectURI) {
		t.Fatalf("mismatched redirect inside authorizeMu err=%v, want errInvalidRedirectURI", err)
	}
}
