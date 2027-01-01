package remote

import (
	"strings"
	"testing"
	"time"
)

func TestFileOperationAuditOmitsPaths(t *testing.T) {
	mutation := fileOperationAuditDetail([]byte(`{"type":"file.rename","path":"/tmp/old\nname","destination":"/tmp/new"}`))
	if mutation != "operation:file.rename" {
		t.Fatalf("unexpected audit detail: %q", mutation)
	}
	if strings.Contains(mutation, "/tmp") || strings.Contains(mutation, "old") {
		t.Fatalf("audit leaked a path: %q", mutation)
	}
	copyMutation := fileOperationAuditDetail([]byte(`{"type":"file.copy","path":"/tmp/source","destination":"/tmp/destination"}`))
	if copyMutation != "operation:file.copy" {
		t.Fatalf("copy was not audited correctly: %q", copyMutation)
	}
	for _, payload := range []string{
		`{"type":"file.list","path":"/tmp"}`,
		`{"type":"file.download","path":"/tmp/file"}`,
		`{"type":"file.upload.chunk","data":"large"}`,
		`not-json`,
	} {
		if detail := fileOperationAuditDetail([]byte(payload)); detail != "" {
			t.Fatalf("read-only or invalid payload was audited: %q", detail)
		}
	}
}

func TestKeepaliveHopTrafficDoesNotResetIdleTimeout(t *testing.T) {
	start := time.Now().Add(-remoteIdleTimeout - time.Minute)
	session := &remoteSession{
		ExpiresAt:    time.Now().Add(time.Hour),
		StartedAt:    start,
		LastActivity: start,
	}
	now := time.Now()
	// Ping/Pong and browser heartbeats only refresh hop liveness, not LastActivity.
	session.recordHopTraffic(true, now)
	session.recordHopTraffic(false, now)
	if !session.stale(now) {
		t.Fatal("keepalive hop traffic prevented idle session timeout")
	}
	// Real interactive traffic resets idle timeout.
	session.recordUserActivity(now)
	if session.stale(now) {
		t.Fatal("real user activity did not keep session alive")
	}
}

func TestSanitizeRemoteStartDirSecurity(t *testing.T) {
	valid := []string{"/var/log", "/home/admin", `C:\Users\Admin`, "D:/Projects"}
	for _, p := range valid {
		if got := sanitizeRemoteStartDir(p); got != p {
			t.Fatalf("sanitizeRemoteStartDir(%q) = %q, want %q", p, got, p)
		}
	}
	invalid := []string{
		"",
		"relative/path",
		"../etc",
		`\\attacker.example\share`,
		`//attacker.example/share`,
		`/\attacker.example\share`,
		`\/attacker.example/share`,
		`/tmp\backslash`,
		"/tmp/bad\npath",
		"/tmp/bad\rpath",
		"/tmp/bad\x00path",
		"/tmp/bad\u009bpath",
		"/tmp/bad\u2028path",
		"/tmp/trailing\n",
	}
	for _, p := range invalid {
		if got := sanitizeRemoteStartDir(p); got != "" {
			t.Fatalf("sanitizeRemoteStartDir(%q) = %q, want empty", p, got)
		}
	}
}
