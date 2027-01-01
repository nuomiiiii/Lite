package requestscheme

import (
	"net"
	"os"
	"strings"
	"sync"
)

type trustedProxyConfig struct {
	raw        string
	configured bool
	disabled   bool
	invalid    bool
	entries    []string
	nets       []*net.IPNet
	ips        []net.IP
}

var (
	trustedProxyMu    sync.RWMutex
	trustedProxyCache trustedProxyConfig
)

// DefaultGinTrustedProxies returns Gin's default trusted proxy list when
// LITE_TRUSTED_PROXIES is unset: loopback only, preventing LAN X-Forwarded-For spoofing.
func DefaultGinTrustedProxies() []string {
	return []string{"127.0.0.1", "::1"}
}

// ConfiguredGinTrustedProxiesWithStatus parses LITE_TRUSTED_PROXIES for Gin's
// Engine.SetTrustedProxies and reports whether invalid entries forced a fallback
// to loopback-only proxies.
func ConfiguredGinTrustedProxiesWithStatus() (proxies []string, invalidFallback bool) {
	cfg := currentTrustedProxyConfig()
	if !cfg.configured {
		return DefaultGinTrustedProxies(), false
	}
	if cfg.disabled {
		return nil, false
	}
	out := make([]string, len(cfg.entries))
	copy(out, cfg.entries)
	return out, cfg.invalid
}

// ConfiguredGinTrustedProxies parses LITE_TRUSTED_PROXIES for Gin's
// Engine.SetTrustedProxies. Empty uses loopback only; "none"/"false"/"off" trusts none.
func ConfiguredGinTrustedProxies() []string {
	proxies, _ := ConfiguredGinTrustedProxiesWithStatus()
	return proxies
}

// IsTrustedProxyAddr reports whether remoteAddr belongs to a trusted reverse proxy.
// When LITE_TRUSTED_PROXIES is explicitly configured, only those IPs/CIDRs are trusted
// (or none if set to "none"/"false"/"off"). When unset, loopback proxies are trusted,
// and RFC1918/ULA private peers are trusted only when allowPrivateDefault is true.
func IsTrustedProxyAddr(remoteAddr string, allowPrivateDefault bool) bool {
	ip := parseRemoteIP(remoteAddr)
	if ip == nil {
		return false
	}
	cfg := currentTrustedProxyConfig()
	if cfg.configured {
		if cfg.disabled {
			return false
		}
		for _, allowedIP := range cfg.ips {
			if allowedIP.Equal(ip) {
				return true
			}
		}
		for _, allowedNet := range cfg.nets {
			if allowedNet.Contains(ip) {
				return true
			}
		}
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	return allowPrivateDefault && ip.IsPrivate()
}

func parseRemoteIP(remoteAddr string) net.IP {
	host := strings.TrimSpace(remoteAddr)
	if host == "" {
		return nil
	}
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		host = parsedHost
	}
	return net.ParseIP(strings.Trim(host, "[]"))
}

func currentTrustedProxyConfig() trustedProxyConfig {
	raw := strings.TrimSpace(os.Getenv("LITE_TRUSTED_PROXIES"))
	trustedProxyMu.RLock()
	cached := trustedProxyCache
	trustedProxyMu.RUnlock()
	if cached.raw == raw && (raw != "" || !cached.configured) {
		return cached
	}

	next := parseTrustedProxyConfig(raw)
	trustedProxyMu.Lock()
	trustedProxyCache = next
	trustedProxyMu.Unlock()
	return next
}

func parseTrustedProxyConfig(raw string) trustedProxyConfig {
	cfg := trustedProxyConfig{raw: raw}
	if raw == "" {
		return cfg
	}
	cfg.configured = true
	switch strings.ToLower(raw) {
	case "none", "false", "off":
		cfg.disabled = true
		return cfg
	}
	for _, item := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		if _, cidr, err := net.ParseCIDR(trimmed); err == nil {
			cfg.entries = append(cfg.entries, trimmed)
			cfg.nets = append(cfg.nets, cidr)
			continue
		}
		if ip := net.ParseIP(strings.Trim(trimmed, "[]")); ip != nil {
			cfg.entries = append(cfg.entries, ip.String())
			cfg.ips = append(cfg.ips, ip)
			continue
		}
		// Mirror Gin's fallback: any invalid entry falls back to loopback-only proxies.
		return fallbackLoopbackTrustedProxyConfig(raw)
	}
	if len(cfg.entries) == 0 {
		return fallbackLoopbackTrustedProxyConfig(raw)
	}
	return cfg
}

func fallbackLoopbackTrustedProxyConfig(raw string) trustedProxyConfig {
	defaults := DefaultGinTrustedProxies()
	ips := make([]net.IP, 0, len(defaults))
	for _, entry := range defaults {
		if ip := net.ParseIP(entry); ip != nil {
			ips = append(ips, ip)
		}
	}
	return trustedProxyConfig{
		raw:        raw,
		configured: true,
		invalid:    true,
		entries:    defaults,
		ips:        ips,
	}
}
