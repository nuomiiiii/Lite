package remote

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/pkg/config"
	"github.com/nuomiiiii/lite/pkg/rpc"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
	"github.com/nuomiiiii/lite/web/api"
	"github.com/nuomiiiii/lite/web/remotectl"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestAuthorizeRejectsAPIKeyPrincipal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/api/admin/client/remote/authorize", strings.NewReader(`{"password":"x"}`))
	context.Request.Host = "127.0.0.1:27777"
	context.Request.RemoteAddr = "127.0.0.1:5273"
	context.Request.Header.Set("Origin", "http://127.0.0.1:27777")
	context.Request.Header.Set("Content-Type", "application/json")
	api.SetPrincipal(context, rpc.NewAPIKeyPrincipal())

	Authorize(context)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestCreateSessionRequiresGrant(t *testing.T) {
	gin.SetMode(gin.TestMode)
	remotectl.ResetForTest()
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/api/admin/client/remote/session", strings.NewReader(`{"uuid":"node-a"}`))
	context.Request.Host = "127.0.0.1:27777"
	context.Request.RemoteAddr = "127.0.0.1:5273"
	context.Request.Header.Set("Origin", "http://127.0.0.1:27777")
	context.Request.Header.Set("Content-Type", "application/json")
	context.Request.AddCookie(&http.Cookie{Name: "session_token", Value: "login-a"})
	api.SetPrincipal(context, rpc.NewUserPrincipal("user-a"))

	CreateSession(context)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", recorder.Code, recorder.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if message, _ := payload["message"].(string); message != remotectl.ErrGrantRequired.Error() {
		t.Fatalf("message = %v, want grant required", payload["message"])
	}
}

func TestDispatchRemoteRequestAndCreateSessionUseDeliveryGate(t *testing.T) {
	src, err := os.ReadFile("request.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	if !strings.Contains(text, "GuardRemoteDelivery(") {
		t.Fatal("remote session dispatch is not on the same gate as disabling remote management")
	}
	if !strings.Contains(text, "putSessionUnderDeliveryGate(") {
		t.Fatal("remote session creation is not on the same gate as disabling remote management")
	}
	if !strings.Contains(text, "ConsumeAndRotateGrant(") {
		t.Fatal("creating a remote session must consume and rotate the grant")
	}
	if !strings.Contains(text, `"next_grant"`) {
		t.Fatal("creating a remote session must return the rotated grant")
	}
	if !strings.Contains(text, "peekRemoteSessionAdmission(") {
		t.Fatal("creating a remote session must check capacity before consuming the grant")
	}
	if !strings.Contains(text, "respondCreateSessionAdmissionError(") {
		t.Fatal("session admission failures after grant rotation must return the rotated grant")
	}
	if !strings.Contains(text, "rotatedGrantData(") {
		t.Fatal("session creation errors after grant rotation must include next_grant")
	}
}

func TestAuthorizeAndSessionSetNoStore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:27777/api/admin/client/remote/authorize", strings.NewReader(`{}`))
	context.Request.Host = "127.0.0.1:27777"
	context.Request.RemoteAddr = "127.0.0.1:5273"
	context.Request.Header.Set("Origin", "http://127.0.0.1:27777")
	api.SetPrincipal(context, rpc.NewAPIKeyPrincipal())
	Authorize(context)
	if got := recorder.Header().Get("Cache-Control"); got != "no-store, private" {
		t.Fatalf("Cache-Control = %q", got)
	}
}

func TestDispatchRemoteRequestDefersExpiredCallbackOutsideDeliveryLock(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	config.SetDb(db)
	if err := config.Set(config.AllowRemoteManagementKey, true); err != nil {
		t.Fatal(err)
	}

	nodeUUID := "remote-defer-node"
	agent_runtime.KeepAlivePresence(nodeUUID, 1, time.Minute)
	t.Cleanup(func() {
		agent_runtime.DeleteConnectedClients(nodeUUID)
		agent_runtime.SetExpiredV2ExecHandler(nil)
	})

	ev := agent_runtime.EnqueueV2Event(nodeUUID, v2.MethodAgentMCPExec, v2.MCPExecParams{
		TaskID:            "op-exp-remote",
		LeaseID:           "ls-exp",
		OperationID:       "op-exp-remote",
		OperationDeadline: time.Now().UTC().Add(time.Second),
	})
	if ev.ID == "" {
		t.Fatal("failed to seed expiring event")
	}
	time.Sleep(1100 * time.Millisecond)

	var expired []string
	agent_runtime.SetExpiredV2ExecHandler(func(uuid, taskID string) {
		// Re-entering GuardRemoteDelivery must not deadlock, proving
		// remoteDeliveryMu was released before flushExpired ran.
		_ = agent_runtime.GuardRemoteDelivery(func() bool { return false }, nil)
		expired = append(expired, uuid+"/"+taskID)
	})

	if err := dispatchRemoteRequest(nodeUUID, v2.RemoteRequestParams{RequestID: "req-1", Ticket: "t1"}); err != nil {
		t.Fatalf("dispatchRemoteRequest: %v", err)
	}
	if len(expired) != 1 || expired[0] != nodeUUID+"/op-exp-remote" {
		t.Fatalf("expired=%v, want [%s/op-exp-remote]", expired, nodeUUID)
	}
}
