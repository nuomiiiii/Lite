package requestscheme

import (
	"net/http"
	"strings"
)

// IsHTTPS reports whether the request arrived over TLS or through a trusted
// local reverse proxy that explicitly identified the original request as HTTPS.
func IsHTTPS(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	return IsForwardedHTTPS(r)
}

// IsForwardedHTTPS reports whether a trusted local proxy marked the original
// request as HTTPS, independently of the proxy-to-Lite transport.
func IsForwardedHTTPS(r *http.Request) bool {
	return r != nil && IsTrustedProxyAddr(r.RemoteAddr, true) && forwardedHTTPS(r.Header)
}

func forwardedHTTPS(header http.Header) bool {
	if proto := lastForwardedValues(header.Values("X-Forwarded-Proto")); proto != "" {
		return strings.EqualFold(proto, "https")
	}
	if proto := lastForwardedValues(header.Values("X-Forwarded-Protocol")); proto != "" {
		return strings.EqualFold(proto, "https")
	}
	if scheme := lastForwardedValues(header.Values("X-Url-Scheme")); scheme != "" {
		return strings.EqualFold(scheme, "https")
	}
	if ssl := lastForwardedValues(header.Values("X-Forwarded-Ssl")); ssl != "" {
		return strings.EqualFold(ssl, "on")
	}
	if last := lastForwardedValues(header.Values("Forwarded")); last != "" {
		for _, part := range strings.Split(last, ";") {
			key, value, ok := strings.Cut(part, "=")
			if ok && strings.EqualFold(strings.TrimSpace(key), "proto") {
				return strings.EqualFold(strings.Trim(strings.TrimSpace(value), `"`), "https")
			}
		}
	}
	return false
}

func lastForwardedValues(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return lastForwardedValue(strings.Join(values, ","))
}

func lastForwardedValue(value string) string {
	parts := strings.Split(value, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		if candidate := strings.TrimSpace(parts[i]); candidate != "" {
			return candidate
		}
	}
	return ""
}
