package requestscheme

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestIsHTTPS(t *testing.T) {
	tests := []struct {
		name       string
		url        string
		remoteAddr string
		headers    http.Header
		want       bool
	}{
		{name: "direct TLS", url: "https://example.test/admin", remoteAddr: "203.0.113.10:42000", want: true},
		{name: "trusted local proxy", url: "http://example.test/admin", remoteAddr: "127.0.0.1:42000", headers: http.Header{"X-Forwarded-Proto": []string{"https"}}, want: true},
		{name: "trusted docker proxy uses closest value", url: "http://example.test/admin", remoteAddr: "172.18.0.3:42000", headers: http.Header{"X-Forwarded-Proto": []string{"http, https"}}, want: true},
		{name: "trusted IPv6 proxy", url: "http://example.test/admin", remoteAddr: "[fd00::2]:42000", headers: http.Header{"Forwarded": []string{`for=203.0.113.10; proto="https"`}}, want: true},
		{name: "public client cannot spoof proxy header", url: "http://example.test/admin", remoteAddr: "203.0.113.10:42000", headers: http.Header{"X-Forwarded-Proto": []string{"https"}}, want: false},
		{name: "plain HTTP", url: "http://example.test/admin", remoteAddr: "203.0.113.10:42000", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, tt.url, nil)
			request.RemoteAddr = tt.remoteAddr
			request.Header = tt.headers
			if got := IsHTTPS(request); got != tt.want {
				t.Fatalf("IsHTTPS() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestIsHTTPSMultiLineProxyHeaders(t *testing.T) {
	// Proxy appends second X-Forwarded-Proto: http after client spoofed https.
	reqDowngrade := httptest.NewRequest(http.MethodGet, "http://example.test/admin", nil)
	reqDowngrade.RemoteAddr = "127.0.0.1:42000"
	reqDowngrade.Header.Add("X-Forwarded-Proto", "https")
	reqDowngrade.Header.Add("X-Forwarded-Proto", "http")
	if IsHTTPS(reqDowngrade) {
		t.Fatal("client-supplied first X-Forwarded-Proto line overrode proxy-appended http line")
	}

	// Proxy appends second X-Forwarded-Proto: https after client sent http.
	reqUpgrade := httptest.NewRequest(http.MethodGet, "http://example.test/admin", nil)
	reqUpgrade.RemoteAddr = "127.0.0.1:42000"
	reqUpgrade.Header.Add("X-Forwarded-Proto", "http")
	reqUpgrade.Header.Add("X-Forwarded-Proto", "https")
	if !IsHTTPS(reqUpgrade) {
		t.Fatal("proxy-appended final X-Forwarded-Proto https line was ignored")
	}

	// Multi-line Forwarded header.
	reqRFC := httptest.NewRequest(http.MethodGet, "http://example.test/admin", nil)
	reqRFC.RemoteAddr = "127.0.0.1:42000"
	reqRFC.Header.Add("Forwarded", `for=198.51.100.1;proto=https`)
	reqRFC.Header.Add("Forwarded", `for=192.0.2.10;proto=http`)
	if IsHTTPS(reqRFC) {
		t.Fatal("client-supplied first Forwarded line overrode proxy-appended proto=http")
	}
}

func TestIsHTTPSAuthoritativeXForwardedProtoDoesNotFallThrough(t *testing.T) {
	cases := []struct {
		name       string
		extraName  string
		extraValue string
	}{
		{name: "spoofed X-Forwarded-Ssl", extraName: "X-Forwarded-Ssl", extraValue: "on"},
		{name: "spoofed X-Url-Scheme", extraName: "X-Url-Scheme", extraValue: "https"},
		{name: "spoofed X-Forwarded-Protocol", extraName: "X-Forwarded-Protocol", extraValue: "https"},
		{name: "spoofed Forwarded", extraName: "Forwarded", extraValue: `for=203.0.113.10;proto=https`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.test/admin", nil)
			req.RemoteAddr = "127.0.0.1:42000"
			req.Header.Set("X-Forwarded-Proto", "http")
			req.Header.Set(tc.extraName, tc.extraValue)
			if IsHTTPS(req) {
				t.Fatalf("X-Forwarded-Proto: http fell through to %s: %s", tc.extraName, tc.extraValue)
			}
		})
	}
}

func TestTrustedProxiesBracketedIPv6AndInvalidFallbackStatus(t *testing.T) {
	t.Setenv("LITE_TRUSTED_PROXIES", "[fc00::1], 10.0.0.2")
	proxies, invalid := ConfiguredGinTrustedProxiesWithStatus()
	if invalid {
		t.Fatal("valid bracketed IPv6 entry was marked invalid")
	}
	want := []string{"fc00::1", "10.0.0.2"}
	if !reflect.DeepEqual(proxies, want) {
		t.Fatalf("ConfiguredGinTrustedProxiesWithStatus() = %v, want %v", proxies, want)
	}
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	if err := engine.SetTrustedProxies(proxies); err != nil {
		t.Fatalf("Gin rejected normalized trusted proxies %v: %v", proxies, err)
	}
	if !IsTrustedProxyAddr("[fc00::1]:42000", false) {
		t.Fatal("fc00::1 was not recognized as trusted proxy")
	}

	t.Setenv("LITE_TRUSTED_PROXIES", "10.0.0.1,bogus")
	fallback, invalid := ConfiguredGinTrustedProxiesWithStatus()
	if !invalid {
		t.Fatal("invalid LITE_TRUSTED_PROXIES did not report invalidFallback=true")
	}
	if !reflect.DeepEqual(fallback, DefaultGinTrustedProxies()) {
		t.Fatalf("fallback proxies = %v, want %v", fallback, DefaultGinTrustedProxies())
	}
}
