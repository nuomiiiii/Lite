package security

import (
	"crypto/subtle"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/nuomiiiii/lite/pkg/config"
	"github.com/nuomiiiii/lite/utils/requestscheme"
)

func SplitAllowlist(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r'
	})
	entries := make([]string, 0, len(parts))
	for _, part := range parts {
		entry := strings.TrimSpace(part)
		if entry != "" {
			entries = append(entries, entry)
		}
	}
	return entries
}

func OriginMatchesHost(origin, host string) bool {
	_, originHost, ok := normalizeOrigin(origin)
	return ok && strings.EqualFold(originHost, host)
}

// OriginMatchesRequest accepts the direct Host and, only behind a local or
// private reverse proxy, the original host forwarded by that proxy.
func OriginMatchesRequest(origin string, r *http.Request) bool {
	if OriginMatchesHost(origin, r.Host) {
		return true
	}
	if !requestscheme.IsTrustedProxyAddr(r.RemoteAddr, true) {
		return false
	}
	for _, host := range forwardedHosts(r) {
		if OriginMatchesHost(origin, host) {
			return true
		}
	}
	return false
}

// RemoteOriginAllowed rejects opaque and cross-site Origins.
// Same-origin GET/HEAD from a browser often omit Origin; those are allowed.
// State-changing methods must present a matching Origin (or a trusted
// reverse-proxy forwarded host). Loopback Vite (5273) talking to a loopback
// Lite process is an explicit local-development exception and does not trust
// forwarded Host headers.
func RemoteOriginAllowed(r *http.Request) bool {
	if r == nil {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if strings.EqualFold(origin, "null") {
		return false
	}
	if origin == "" {
		return remoteOriginOptionalMethod(r.Method)
	}
	if OriginMatchesRequest(origin, r) {
		return true
	}
	return loopbackDevOrigin(origin, r)
}

func remoteOriginOptionalMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

func loopbackDevOrigin(origin string, r *http.Request) bool {
	if !RequestIsLoopback(r) || !isLoopbackHost(r.Host) || hasProxyForwardingHeaders(r) {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" {
		return false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	return isLoopbackHost(parsed.Hostname())
}

func isLoopbackHost(rawHost string) bool {
	host := strings.TrimSpace(rawHost)
	if host == "" {
		return false
	}
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		host = parsedHost
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func hasProxyForwardingHeaders(r *http.Request) bool {
	if r == nil {
		return false
	}
	for _, name := range []string{
		"X-Forwarded-Host",
		"X-Forwarded-For",
		"X-Forwarded-Proto",
		"X-Real-IP",
		"CF-Connecting-IP",
		"Via",
		"Forwarded",
	} {
		for _, val := range r.Header.Values(name) {
			if strings.TrimSpace(val) != "" {
				return true
			}
		}
	}
	return false
}

func RequestIsLoopback(r *http.Request) bool {
	if r == nil {
		return false
	}
	host := strings.TrimSpace(r.RemoteAddr)
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		host = parsedHost
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func OriginInAllowlist(origin, rawAllowlist string) bool {
	explicit, wildcard := matchOriginAllowlist(origin, rawAllowlist)
	return explicit || wildcard
}

func matchOriginAllowlist(origin, rawAllowlist string) (explicit bool, wildcard bool) {
	normalizedOrigin, originHost, ok := normalizeOrigin(origin)
	if !ok {
		return false, false
	}
	for _, entry := range SplitAllowlist(rawAllowlist) {
		if entry == "*" {
			wildcard = true
			continue
		}
		if strings.Contains(entry, "://") {
			normalizedEntry, _, ok := normalizeOrigin(entry)
			if ok && strings.EqualFold(normalizedEntry, normalizedOrigin) {
				return true, wildcard
			}
			continue
		}
		if strings.EqualFold(entry, originHost) {
			return true, wildcard
		}
	}
	return false, wildcard
}

func IsAPIKeyRequest(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return false
	}
	apiKeyConfig, err := config.GetAs[string](config.ApiKeyKey, "")
	if err != nil || apiKeyConfig == "" || len(apiKeyConfig) < 12 {
		return false
	}
	token := auth[len("Bearer "):]
	return subtle.ConstantTimeCompare([]byte(token), []byte(apiKeyConfig)) == 1
}

func IsAuthorizationPreflight(r *http.Request) bool {
	if r.Method != http.MethodOptions {
		return false
	}
	for _, header := range strings.Split(r.Header.Get("Access-Control-Request-Headers"), ",") {
		if strings.EqualFold(strings.TrimSpace(header), "authorization") {
			return true
		}
	}
	return false
}

func normalizeOrigin(raw string) (string, string, bool) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", "", false
	}
	host := strings.ToLower(parsed.Host)
	return strings.ToLower(parsed.Scheme) + "://" + host, host, true
}

func hasNonEmptyHeaderValue(values []string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

func forwardedHosts(r *http.Request) []string {
	if values := r.Header.Values("X-Forwarded-Host"); hasNonEmptyHeaderValue(values) {
		if host := lastForwardedHost(strings.Join(values, ",")); host != "" {
			return []string{host}
		}
		return nil
	}
	if values := r.Header.Values("Forwarded"); len(values) > 0 {
		if host := lastRFCForwardedHost(strings.Join(values, ",")); host != "" {
			return []string{host}
		}
	}
	return nil
}

func lastForwardedHost(raw string) string {
	parts := strings.Split(raw, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		if strings.TrimSpace(parts[i]) == "" {
			continue
		}
		return cleanForwardedHost(parts[i])
	}
	return ""
}

func lastRFCForwardedHost(raw string) string {
	parts := strings.Split(raw, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		if strings.TrimSpace(parts[i]) == "" {
			continue
		}
		for _, parameter := range strings.Split(parts[i], ";") {
			key, value, ok := strings.Cut(parameter, "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(key), "host") {
				continue
			}
			if host := cleanForwardedHost(value); host != "" {
				return host
			}
		}
		return ""
	}
	return ""
}

func cleanForwardedHost(value string) string {
	host := strings.Trim(strings.TrimSpace(value), `"`)
	if host == "" || strings.ContainsAny(host, "/\\@") {
		return ""
	}
	return host
}
