package jsonrpc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/nuomiiiii/lite/database/accounts"
	"github.com/nuomiiiii/lite/database/clients"
	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/metricstore"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/pkg/config"
	"github.com/nuomiiiii/lite/pkg/metric"
	"github.com/nuomiiiii/lite/pkg/rpc"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	"github.com/nuomiiiii/lite/web/agent"
	"github.com/nuomiiiii/lite/web/api"
)

func TestWebSocketRevocation(t *testing.T) {
	db := dbcore.GetDBInstance()
	old, err := config.GetAll()
	if err != nil {
		t.Fatal(err)
	}
	share, key := uuid.NewString(), uuid.NewString()
	settings := map[string]any{
		config.PrivateSiteKey: true, config.ApiKeyKey: key,
		"tempory_share_token": share, "tempory_share_token_expire_at": time.Now().Add(time.Hour).Unix(),
	}
	t.Cleanup(func() {
		for k := range settings {
			if value, ok := old[k]; ok {
				config.Set(k, value)
			} else {
				db.Where("key = ?", k).Delete(&config.ConfigItem{})
			}
		}
		config.InvalidateCache()
	})
	if err := config.SetMany(settings); err != nil {
		t.Fatal(err)
	}
	node, token, err := clients.CreateClientWithName("socket-revocation")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Where("uuid = ?", node).Delete(&models.Client{}) })
	user := models.User{UUID: uuid.NewString(), Username: "ws-" + uuid.NewString()[:8], Passwd: "unused"}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Where("uuid = ?", user.UUID).Delete(&models.Session{})
		db.Delete(&user)
	})
	session, err := accounts.CreateSession(user.UUID, 3600, "test", "127.0.0.1", "password")
	if err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	engine.Use(api.IdentityMiddleware(), api.PrivateSiteMiddleware())
	engine.GET("/api/clients", api.GetClients)
	engine.GET("/api/rpc2", OnRpcRequest)
	server := httptest.NewServer(engine)
	t.Cleanup(server.Close)
	type connection struct {
		conn              *websocket.Conn
		name, path, frame string
	}
	check := func(c connection, active bool) {
		t.Helper()
		c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if err := c.conn.WriteMessage(websocket.TextMessage, []byte(c.frame)); err != nil {
			t.Fatal(err)
		}
		_, resp, err := c.conn.ReadMessage()
		if active {
			if err != nil || strings.Contains(string(resp), `"error"`) {
				t.Errorf("%s %s should be active: %v", c.path, c.name, err)
			}
		} else if !websocket.IsCloseError(err, websocket.CloseAbnormalClosure, websocket.CloseNormalClosure, websocket.ClosePolicyViolation) && !strings.Contains(string(resp), `"error"`) {
			t.Errorf("%s %s still has access after revocation: %v", c.path, c.name, err)
		}
	}
	var sockets []connection
	for path, frame := range map[string]string{"/api/clients": "get", "/api/rpc2": `{"jsonrpc":"2.0","method":"common:getNodesLatestStatus","id":1}`} {
		for name, headers := range map[string]http.Header{
			"agent":   {"Authorization": {"Bearer " + token}},
			"api key": {"Authorization": {"Bearer " + key}},
			"admin":   {"Cookie": {"session_token=" + session + "; temp_key=" + share}},
			"guest":   {"Cookie": {"temp_key=" + share}},
		} {
			headers.Set("Origin", server.URL)
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+path, headers)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { conn.Close() })
			c := connection{conn, name, path, frame}
			check(c, true)
			sockets = append(sockets, c)
		}
	}
	if err := config.SetMany(map[string]any{config.ApiKeyKey: uuid.NewString(), "tempory_share_token_expire_at": time.Now().Add(-time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	newToken, _, err := clients.RotateClientToken(node, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := clients.GetClientUUIDByToken(newToken); err != nil {
		t.Fatal(err)
	}
	for _, c := range sockets {
		check(c, c.name == "admin")
	}
	if err := accounts.DeleteSession(session); err != nil {
		t.Fatal(err)
	}
	for _, c := range sockets {
		if c.name == "admin" {
			check(c, false)
		}
	}
}

func TestGuestVisibility(t *testing.T) {
	db := dbcore.GetDBInstance()
	id := uuid.NewString()
	node := models.Client{UUID: id, Token: uuid.NewString(), Name: "public-name", CpuName: "cpu-secret", Bandwidth: "bandwidth-secret", IPv4: "192.0.2.1", Tags: "London;<JPY>;<TRD:20>", PublicRemark: `{"billingDataMod":{"amount":"price-secret","startDate":"start-secret","endDate":"expiry-secret"},"planDataMod":{"IPv4":"ip-secret","networkRoute":"route-secret","trafficVol":"traffic-secret","bandwidth":"bandwidth-secret"}}`}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Delete(&node); agent.DeleteLatestReport(id) })
	report := v2.Report{UUID: id, CPU: v2.CPUReport{Name: "cpu-secret", Usage: 24}, Network: v2.NetworkReport{Up: 12, TotalDown: 1234}, GPU: &v2.GPUDetailReport{Count: 1, DetailedInfo: []v2.GPUDeviceInfo{{Name: "gpu-secret", MemoryTotal: 1234}}}}
	agent.RecordReport(report)
	settings := map[string]any{"guest_show_hardware": false, "guest_show_load": false, "guest_show_return_route": false, "guest_show_bandwidth": false, "guest_show_traffic": false, "guest_show_price": false, "guest_show_expiry": false, "send_ip_addr_to_guest": false}
	old, err := config.GetAll()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for key := range settings {
			if value, ok := old[key]; ok {
				config.Set(key, value)
			} else {
				db.Where("key = ?", key).Delete(&config.ConfigItem{})
			}
		}
		config.InvalidateCache()
	})
	set := func(m map[string]any) {
		t.Helper()
		if err := config.SetMany(m); err != nil {
			t.Fatal(err)
		}
	}
	call := func(method string, params any, admin bool) string {
		t.Helper()
		meta := &rpc.ContextMeta{Principal: rpc.NewAnonymousPrincipal(), TempShareValid: true}
		if admin {
			meta.Principal = rpc.NewAPIKeyPrincipal()
		}
		resp := Dispatch(context.Background(), meta, &rpc.JsonRpcRequest{Method: method, Params: params, Version: "2.0"})
		if resp.Error != nil {
			t.Fatalf("%s: %v", method, resp.Error)
		}
		raw, err := json.Marshal(resp.Result)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	single := map[string]any{"uuid": id}
	ctx := context.Background()
	store, err := metric.Open(ctx, metric.SQLite("file:visibility?mode=memory&cache=shared"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	t.Cleanup(metricstore.SwapStoreForTest(store))
	if err := metricstore.EnsureBuiltinMetricDefinitions(ctx, store); err != nil {
		t.Fatal(err)
	}
	report.UpdatedAt = time.Now().Add(-time.Minute).UTC()
	if _, err := metricstore.WriteReport(ctx, report); err != nil {
		t.Fatal(err)
	}
	set(settings)
	engine := gin.New()
	engine.Use(api.IdentityMiddleware())
	engine.GET("/api/nodes", Bind("public:getNodesInformation"))
	engine.GET("/api/clients", api.GetClients)
	engine.GET("/api/rpc2", OnRpcRequest)
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/nodes", nil))
	if recorder.Code != 200 || !strings.Contains(recorder.Body.String(), "public-name") || strings.Contains(recorder.Body.String(), "-secret") {
		t.Errorf("REST projection: %s", recorder.Body.String())
	}
	server := httptest.NewServer(engine)
	t.Cleanup(server.Close)
	socket := func(path string) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+path, http.Header{"Origin": []string{server.URL}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	clientsWS, rpcWS := socket("/api/clients"), socket("/api/rpc2")
	checkFrame := func(conn *websocket.Conn, request string, traffic bool) {
		t.Helper()
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if err := conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
			t.Fatal(err)
		}
		_, body, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), id) || strings.Contains(string(body), "secret") || (strings.Contains(string(body), `"totalDown":1234`) || strings.Contains(string(body), `"net_total_down":1234`)) != traffic {
			t.Errorf("unexpected WebSocket frame: %s", body)
		}
	}
	rpcFrame := `{"jsonrpc":"2.0","id":1,"method":"common:getNodesLatestStatus"}`
	checkFrame(clientsWS, "get", false)
	checkFrame(clientsWS, "get "+id, false)
	checkFrame(rpcWS, rpcFrame, false)
	for _, downsample := range []bool{false, true} {
		result := call("public:queryMetrics", map[string]any{"entity_id": id, "downsample": downsample, "metric_keys": []string{"net.total.up", "cpu.usage"}, "metrics": []string{"traffic.down"}, "metric_key": "gpu.memory.total"}, false)
		if !strings.Contains(result, `"series":[]`) {
			t.Errorf("hidden metrics: %s", result)
		}
	}
	for _, method := range []string{"common:getRecords", "public:getRecordsByUUID"} {
		raw := call(method, single, false)
		if !strings.Contains(raw, id) || strings.Contains(raw, `"cpu":`) || strings.Contains(raw, `"traffic_up":`) || strings.Contains(raw, "gpu-secret") {
			t.Errorf("%s history: %s", method, raw)
		}
	}
	for _, tc := range []struct {
		method string
		params any
		keep   string
	}{
		{"common:getNodes", single, "public-name"},
		{"common:getNodes", nil, "public-name"},
		{"public:getNodesInformation", nil, "public-name"},
		{"common:getNodesLatestStatus", single, `"online"`},
		{"common:getNodesLatestStatus", map[string]any{"uuids": []string{id}, "compact": true}, id},
		{"common:getNodeRecentStatus", single, id},
		{"public:getClientRecentRecords", single, `"updated_at"`},
	} {
		raw := call(tc.method, tc.params, false)
		if !strings.Contains(raw, tc.keep) {
			t.Errorf("%s: missing %s in %s", tc.method, tc.keep, raw)
		}
		for _, bad := range []string{"-secret", "JPY", "TRD:", `"price":`, `"expired_at":`, `"cpu":`, `"cpu_name":`, `"gpu":`, `"ram_total":`, `"net_total_up":`, `"traffic_reset_time":`, `"totalDown":`, `"load":`, `"network":`} {
			if strings.Contains(raw, bad) {
				t.Errorf("%s leaks %s in %s", tc.method, bad, raw)
				break
			}
		}
	}
	if got := call("common:getNodesLatestStatus", single, true); !strings.Contains(got, "gpu-secret") {
		t.Errorf("admin lost GPU detail: %s", got)
	}
	set(map[string]any{"guest_show_price": true, "guest_show_traffic": true, "send_ip_addr_to_guest": true})
	checkFrame(clientsWS, "get", true)
	checkFrame(rpcWS, rpcFrame, true)
	got := call("common:getNodes", single, false)
	if !strings.Contains(got, `"price":0`) || !strings.Contains(got, "192.*.*.*") || !strings.Contains(got, "price-secret") || strings.Contains(got, "expiry-secret") || strings.Contains(got, "start-secret") || strings.Contains(got, "ip-secret") {
		t.Errorf("independent price/IP toggles: %s", got)
	}
	got = call("public:getClientRecentRecords", single, false)
	if !strings.Contains(got, `"totalDown":1234`) || strings.Contains(got, `"up":`) {
		t.Errorf("traffic without rates: %s", got)
	}
	set(map[string]any{"guest_show_price": false, "guest_show_expiry": true})
	for _, method := range []string{"common:getNodes", "public:getNodesInformation"} {
		raw := call(method, single, false)
		if strings.Contains(raw, "start-secret") || strings.Contains(raw, "price-secret") || !strings.Contains(raw, "expiry-secret") {
			t.Errorf("%s: expiry should not reveal the billing cycle: %s", method, raw)
		}
	}
	// Upgrades retain legacy capacity series even though current agents no
	// longer emit these definitions. Temperature still follows the load flag.
	legacy := []string{"memory.total", "swap.total", "disk.total", "temperature"}
	for _, name := range legacy {
		if err := store.CreateMetric(ctx, metric.Definition{Name: name, Type: metric.TypeGauge, RetentionDays: 1}); err != nil {
			t.Fatal(err)
		}
		if err := store.WriteBatch(ctx, []metric.Point{{MetricName: name, EntityID: id, Timestamp: report.UpdatedAt, Value: 91}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, hardware := range []bool{false, true} {
		set(map[string]any{"guest_show_hardware": hardware, "guest_show_load": !hardware})
		verify := func(response string) {
			t.Helper()
			for _, key := range legacy {
				expected := hardware
				if key == "temperature" {
					expected = !hardware
				}
				if strings.Contains(response, `"`+key+`"`) != expected {
					t.Errorf("legacy metric %s, hardware=%v: expected visible=%v", key, hardware, expected)
				}
			}
		}
		verify(call("public:listMetricDefinitions", nil, false))
		for _, downsample := range []bool{false, true} {
			verify(call("public:queryMetrics", map[string]any{"entity_id": id, "metrics": legacy, "downsample": downsample}, false))
		}
	}
	_, e := adminEditSettings(context.Background(), &rpc.JsonRpcRequest{Params: map[string]any{"guest_show_load": "true"}})
	if e == nil || e.Code != rpc.InvalidParams {
		t.Errorf("accepted non-boolean setting: %v", e)
	}
}
