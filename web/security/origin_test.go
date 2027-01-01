package security

import (
	"net/http/httptest"
	"testing"
)

func TestOriginMatchesRequestThroughPrivateReverseProxy(t *testing.T) {
	request := httptest.NewRequest("GET", "http://lite:27777/api/clients", nil)
	request.Host = "lite:27777"
	request.RemoteAddr = "172.17.0.1:41234"
	request.Header.Set("X-Forwarded-Host", "monitor.example.com")

	if !OriginMatchesRequest("https://monitor.example.com", request) {
		t.Fatal("forwarded public host was not accepted from a private reverse proxy")
	}
}

func TestOriginMatchesRequestSupportsStandardForwardedHost(t *testing.T) {
	request := httptest.NewRequest("GET", "http://127.0.0.1:27777/api/clients", nil)
	request.Host = "127.0.0.1:27777"
	request.RemoteAddr = "127.0.0.1:41234"
	request.Header.Set("Forwarded", `for=192.0.2.10;proto=https;host="monitor.example.com"`)

	if !OriginMatchesRequest("https://monitor.example.com", request) {
		t.Fatal("standard forwarded host was not accepted from a loopback proxy")
	}
}

func TestOriginMatchesRequestRejectsSpoofedForwardedHost(t *testing.T) {
	request := httptest.NewRequest("GET", "http://monitor.internal/api/clients", nil)
	request.Host = "monitor.internal"
	request.RemoteAddr = "203.0.113.10:41234"
	request.Header.Set("X-Forwarded-Host", "evil.example")

	if OriginMatchesRequest("https://evil.example", request) {
		t.Fatal("forwarded host from a public client bypassed origin validation")
	}
}

func TestRemoteOriginAllowedRejectsEmptyNullAndCrossOrigin(t *testing.T) {
	request := httptest.NewRequest("GET", "https://monitor.example/api/admin/mcp/settings", nil)
	request.Host = "monitor.example"
	request.RemoteAddr = "203.0.113.10:443"

	if !RemoteOriginAllowed(request) {
		t.Fatal("same-origin GET without Origin was rejected")
	}
	request.Header.Set("Origin", "null")
	if RemoteOriginAllowed(request) {
		t.Fatal("opaque origin was accepted")
	}
	request.Header.Set("Origin", "https://attacker.example")
	if RemoteOriginAllowed(request) {
		t.Fatal("cross-origin remote request was accepted")
	}
	request.Header.Set("Origin", "https://monitor.example")
	if !RemoteOriginAllowed(request) {
		t.Fatal("same-origin remote request was rejected")
	}
}

func TestRemoteOriginAllowedAllowsEmptyOriginOnSafeMethodsOnly(t *testing.T) {
	get := httptest.NewRequest("GET", "https://monitor.example/api/admin/mcp/settings", nil)
	get.Host = "monitor.example"
	get.RemoteAddr = "203.0.113.10:443"
	if !RemoteOriginAllowed(get) {
		t.Fatal("GET without Origin was rejected")
	}

	head := httptest.NewRequest("HEAD", "https://monitor.example/api/admin/client/remote", nil)
	head.Host = "monitor.example"
	head.RemoteAddr = "203.0.113.10:443"
	if !RemoteOriginAllowed(head) {
		t.Fatal("HEAD without Origin was rejected")
	}

	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		write := httptest.NewRequest(method, "https://monitor.example/api/admin/mcp/settings", nil)
		write.Host = "monitor.example"
		write.RemoteAddr = "203.0.113.10:443"
		if RemoteOriginAllowed(write) {
			t.Fatalf("%s without Origin was accepted", method)
		}
		write.Header.Set("Origin", "https://attacker.example")
		if RemoteOriginAllowed(write) {
			t.Fatalf("cross-origin %s was accepted", method)
		}
		write.Header.Set("Origin", "https://monitor.example")
		if !RemoteOriginAllowed(write) {
			t.Fatalf("same-origin %s was rejected", method)
		}
	}
}

func TestRemoteOriginAllowedRejectsCrossOriginGet(t *testing.T) {
	request := httptest.NewRequest("GET", "https://monitor.example/api/admin/mcp/leases", nil)
	request.Host = "monitor.example"
	request.RemoteAddr = "203.0.113.10:443"
	request.Header.Set("Origin", "https://attacker.example")
	if RemoteOriginAllowed(request) {
		t.Fatal("cross-origin GET was accepted")
	}
}

func TestRemoteOriginAllowedAllowsLoopbackViteAndRejectsSpoofedVite(t *testing.T) {
	loopback := httptest.NewRequest("GET", "http://127.0.0.1:27777/api/admin/client/remote", nil)
	loopback.Host = "127.0.0.1:27777"
	loopback.RemoteAddr = "127.0.0.1:41234"
	loopback.Header.Set("Origin", "http://127.0.0.1:5273")
	if !RemoteOriginAllowed(loopback) {
		t.Fatal("loopback Vite origin was rejected")
	}

	public := httptest.NewRequest("GET", "http://127.0.0.1:27777/api/admin/client/remote", nil)
	public.Host = "127.0.0.1:27777"
	public.RemoteAddr = "203.0.113.10:41234"
	public.Header.Set("Origin", "http://127.0.0.1:5273")
	if RemoteOriginAllowed(public) {
		t.Fatal("non-loopback client used a spoofed Vite origin")
	}
}

func TestRemoteOriginAllowedKeepsForwardedHostRulesOnWrites(t *testing.T) {
	private := httptest.NewRequest("POST", "http://lite:27777/api/admin/mcp/settings", nil)
	private.Host = "lite:27777"
	private.RemoteAddr = "172.17.0.1:41234"
	private.Header.Set("X-Forwarded-Host", "monitor.example.com")
	if RemoteOriginAllowed(private) {
		t.Fatal("POST without Origin was accepted behind a private reverse proxy")
	}
	private.Header.Set("Origin", "https://monitor.example.com")
	if !RemoteOriginAllowed(private) {
		t.Fatal("POST matching X-Forwarded-Host from a private reverse proxy was rejected")
	}

	forwarded := httptest.NewRequest("POST", "http://127.0.0.1:27777/api/admin/mcp/settings", nil)
	forwarded.Host = "127.0.0.1:27777"
	forwarded.RemoteAddr = "127.0.0.1:41234"
	forwarded.Header.Set("Forwarded", `for=192.0.2.10;proto=https;host="monitor.example.com"`)
	forwarded.Header.Set("Origin", "https://monitor.example.com")
	if !RemoteOriginAllowed(forwarded) {
		t.Fatal("POST matching standard Forwarded host from a loopback proxy was rejected")
	}

	public := httptest.NewRequest("POST", "http://monitor.internal/api/admin/mcp/settings", nil)
	public.Host = "monitor.internal"
	public.RemoteAddr = "203.0.113.10:41234"
	public.Header.Set("X-Forwarded-Host", "evil.example")
	public.Header.Set("Origin", "https://evil.example")
	if RemoteOriginAllowed(public) {
		t.Fatal("POST used a spoofed public X-Forwarded-Host")
	}

	get := httptest.NewRequest("GET", "http://lite:27777/api/admin/mcp/settings", nil)
	get.Host = "lite:27777"
	get.RemoteAddr = "172.17.0.1:41234"
	get.Header.Set("X-Forwarded-Host", "monitor.example.com")
	if !RemoteOriginAllowed(get) {
		t.Fatal("GET without Origin behind a private reverse proxy was rejected")
	}
}

func TestOriginMatchesRequestKeepsDirectSameHostSupport(t *testing.T) {
	request := httptest.NewRequest("GET", "https://monitor.example.com/api/clients", nil)
	request.Host = "monitor.example.com"
	request.RemoteAddr = "203.0.113.10:41234"

	if !OriginMatchesRequest("https://monitor.example.com", request) {
		t.Fatal("direct same-host origin was rejected")
	}
}

func TestRemoteOriginAllowedRejectsLoopbackDevOriginBehindLocalReverseProxy(t *testing.T) {
	// Production behind a local reverse proxy: RemoteAddr is loopback, Host is public.
	proxiedPublicHost := httptest.NewRequest("GET", "http://monitor.example.com/api/admin/client/remote", nil)
	proxiedPublicHost.Host = "monitor.example.com"
	proxiedPublicHost.RemoteAddr = "127.0.0.1:41234"
	proxiedPublicHost.Header.Set("Origin", "http://localhost:5273")
	if RemoteOriginAllowed(proxiedPublicHost) {
		t.Fatal("loopback dev origin was accepted for a non-loopback Host behind local proxy")
	}

	// Local proxy forwarding loopback Host with proxy forwarding headers.
	for _, header := range []struct {
		name  string
		value string
	}{
		{"X-Forwarded-For", "203.0.113.10"},
		{"X-Forwarded-Host", "monitor.example.com"},
		{"X-Forwarded-Proto", "https"},
		{"X-Real-IP", "203.0.113.10"},
		{"CF-Connecting-IP", "203.0.113.10"},
		{"Via", "1.1 varnish"},
		{"Forwarded", `for=203.0.113.10;proto=https;host="monitor.example.com"`},
	} {
		req := httptest.NewRequest("GET", "http://127.0.0.1:27777/api/admin/client/remote", nil)
		req.Host = "127.0.0.1:27777"
		req.RemoteAddr = "127.0.0.1:41234"
		req.Header.Set(header.name, header.value)
		req.Header.Set("Origin", "http://127.0.0.1:5273")
		if RemoteOriginAllowed(req) {
			t.Fatalf("loopback dev origin was accepted when %s header was present", header.name)
		}
	}

	// Non-http/https schemes must be rejected even for loopback origins.
	for _, badOrigin := range []string{
		"ftp://localhost:5273",
		"file://localhost",
		"javascript://127.0.0.1",
		"ws://127.0.0.1:5273",
		"chrome-extension://localhost",
	} {
		req := httptest.NewRequest("GET", "http://127.0.0.1:27777/api/admin/client/remote", nil)
		req.Host = "127.0.0.1:27777"
		req.RemoteAddr = "127.0.0.1:41234"
		req.Header.Set("Origin", badOrigin)
		if RemoteOriginAllowed(req) {
			t.Fatalf("non-http/https loopback dev origin %q was accepted", badOrigin)
		}
	}

	// Direct IPv6 and localhost dev requests without proxy headers still work.
	directIPv6 := httptest.NewRequest("GET", "http://[::1]:27777/api/admin/client/remote", nil)
	directIPv6.Host = "[::1]:27777"
	directIPv6.RemoteAddr = "[::1]:41234"
	directIPv6.Header.Set("Origin", "http://localhost:5273")
	if !RemoteOriginAllowed(directIPv6) {
		t.Fatal("direct loopback IPv6 dev origin was rejected")
	}
}

func TestOriginMatchesRequestMultiLineProxyHeadersAndTrailingInvalidEntry(t *testing.T) {
	// Multiple X-Forwarded-Host header lines: proxy-appended final line overrides client first line.
	req := httptest.NewRequest("GET", "http://127.0.0.1:27777/api/clients", nil)
	req.Host = "127.0.0.1:27777"
	req.RemoteAddr = "127.0.0.1:41234"
	req.Header.Add("X-Forwarded-Host", "evil.example")
	req.Header.Add("X-Forwarded-Host", "monitor.example.com")
	if OriginMatchesRequest("https://evil.example", req) {
		t.Fatal("client-supplied first X-Forwarded-Host line overrode proxy-appended line")
	}
	if !OriginMatchesRequest("https://monitor.example.com", req) {
		t.Fatal("proxy-appended final X-Forwarded-Host line was not accepted")
	}

	// Multiple Forwarded header lines.
	rfcReq := httptest.NewRequest("GET", "http://127.0.0.1:27777/api/clients", nil)
	rfcReq.Host = "127.0.0.1:27777"
	rfcReq.RemoteAddr = "127.0.0.1:41234"
	rfcReq.Header.Add("Forwarded", `for=198.51.100.1;host="evil.example"`)
	rfcReq.Header.Add("Forwarded", `for=192.0.2.10;proto=https;host="monitor.example.com"`)
	if OriginMatchesRequest("https://evil.example", rfcReq) {
		t.Fatal("client-supplied first Forwarded header line overrode proxy-appended line")
	}
	if !OriginMatchesRequest("https://monitor.example.com", rfcReq) {
		t.Fatal("proxy-appended final Forwarded header line was not accepted")
	}

	// Trailing invalid entry must stop and reject rather than falling back to earlier entry.
	if got := lastForwardedHost("evil.example, bad/host"); got != "" {
		t.Fatalf("lastForwardedHost returned %q for invalid trailing entry, want empty", got)
	}
}

func TestOriginMatchesRequestXForwardedHostPrecedenceOverForwarded(t *testing.T) {
	req := httptest.NewRequest("GET", "http://127.0.0.1:27777/api/clients", nil)
	req.Host = "127.0.0.1:27777"
	req.RemoteAddr = "127.0.0.1:41234"
	req.Header.Set("X-Forwarded-Host", "good.example")
	req.Header.Set("Forwarded", `for=192.0.2.10;proto=https;host="evil.example"`)

	if !OriginMatchesRequest("https://good.example", req) {
		t.Fatal("authoritative X-Forwarded-Host was rejected")
	}
	if OriginMatchesRequest("https://evil.example", req) {
		t.Fatal("spoofed Forwarded host bypassed authoritative X-Forwarded-Host")
	}

	// Non-empty invalid X-Forwarded-Host must fail closed without falling through to Forwarded.
	invalidReq := httptest.NewRequest("GET", "http://127.0.0.1:27777/api/clients", nil)
	invalidReq.Host = "127.0.0.1:27777"
	invalidReq.RemoteAddr = "127.0.0.1:41234"
	invalidReq.Header.Set("X-Forwarded-Host", "bad/host")
	invalidReq.Header.Set("Forwarded", `host="evil.example"`)
	if OriginMatchesRequest("https://evil.example", invalidReq) {
		t.Fatal("invalid X-Forwarded-Host fell through to Forwarded header")
	}

	// Whitespace-only X-Forwarded-Host falls back cleanly to Forwarded.
	blankReq := httptest.NewRequest("GET", "http://127.0.0.1:27777/api/clients", nil)
	blankReq.Host = "127.0.0.1:27777"
	blankReq.RemoteAddr = "127.0.0.1:41234"
	blankReq.Header.Set("X-Forwarded-Host", "   ")
	blankReq.Header.Set("Forwarded", `host="good.example"`)
	if !OriginMatchesRequest("https://good.example", blankReq) {
		t.Fatal("whitespace-only X-Forwarded-Host blocked valid Forwarded host")
	}
}
