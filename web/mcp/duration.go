package mcp

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nuomiiiii/lite/pkg/config"
)

const (
	MinDurationMinutes        = 1
	DefaultMaxDurationMinutes = 24 * 60
	HardMaxDurationMinutes    = 72 * 60
	DefaultDurationMinutes    = 30
	DefaultMaxConcurrency     = 4
	MaxConcurrencyCap         = 16
	AccessTokenTTL            = 5 * time.Minute
	AuthCodeTTL               = 180 * time.Second
	DefaultExecTimeout        = 5 * time.Minute
	MaxOutputCache            = 1 << 20
	AdminOutputPreviewMax     = 800
	DefaultReadBytes          = 64 << 10
	MaxReadBytes              = 256 << 10
	PolicyVersion             = 1
	MaxActiveLeases           = 32
	MaxActiveLeasesPerUser    = 8
)

var (
	ErrDurationInvalid = errors.New("authorization duration must be an integer between 1 and 4320 minutes")
	ErrDurationOverMax = errors.New("authorization duration exceeds the site maximum")
	ErrSettingsInvalid = errors.New("MCP duration settings are invalid")
)

type DurationSettings struct {
	DefaultMinutes int
	MaxMinutes     int
	MaxConcurrency int
}

func siteDurationSettings() DurationSettings {
	defaults := DurationSettings{
		DefaultMinutes: DefaultDurationMinutes,
		MaxMinutes:     DefaultMaxDurationMinutes,
		MaxConcurrency: DefaultMaxConcurrency,
	}
	if v, err := config.GetAs[int](config.MCPDefaultDurationMinKey, DefaultDurationMinutes); err == nil {
		defaults.DefaultMinutes = v
	}
	if v, err := config.GetAs[int](config.MCPMaxDurationMinKey, DefaultMaxDurationMinutes); err == nil {
		defaults.MaxMinutes = v
	}
	if v, err := config.GetAs[int](config.MCPMaxConcurrencyKey, DefaultMaxConcurrency); err == nil {
		defaults.MaxConcurrency = v
	}
	normalized, err := NormalizeSettings(defaults.DefaultMinutes, defaults.MaxMinutes, defaults.MaxConcurrency)
	if err != nil {
		return DurationSettings{
			DefaultMinutes: DefaultDurationMinutes,
			MaxMinutes:     DefaultMaxDurationMinutes,
			MaxConcurrency: DefaultMaxConcurrency,
		}
	}
	return normalized
}

func NormalizeSettings(defaultMinutes, maxMinutes, concurrency int) (DurationSettings, error) {
	if maxMinutes < MinDurationMinutes || maxMinutes > HardMaxDurationMinutes {
		return DurationSettings{}, ErrSettingsInvalid
	}
	if defaultMinutes < MinDurationMinutes || defaultMinutes > maxMinutes {
		return DurationSettings{}, ErrSettingsInvalid
	}
	if concurrency < 1 || concurrency > MaxConcurrencyCap {
		return DurationSettings{}, ErrSettingsInvalid
	}
	return DurationSettings{
		DefaultMinutes: defaultMinutes,
		MaxMinutes:     maxMinutes,
		MaxConcurrency: concurrency,
	}, nil
}

func ParseDurationMinutes(raw any) (int, error) {
	switch value := raw.(type) {
	case nil:
		return 0, ErrDurationInvalid
	case int:
		return normalizeDurationMinutes(value)
	case int32:
		return normalizeDurationMinutes(int(value))
	case int64:
		return normalizeDurationMinutes(int(value))
	case float64:
		if value != float64(int(value)) {
			return 0, ErrDurationInvalid
		}
		return normalizeDurationMinutes(int(value))
	case string:
		trimmed := strings.TrimSpace(value)
		if trimmed == "" || strings.ContainsAny(trimmed, ".eE") {
			return 0, ErrDurationInvalid
		}
		parsed, err := strconv.Atoi(trimmed)
		if err != nil {
			return 0, ErrDurationInvalid
		}
		return normalizeDurationMinutes(parsed)
	default:
		return 0, ErrDurationInvalid
	}
}

func normalizeDurationMinutes(value int) (int, error) {
	if value < MinDurationMinutes || value > HardMaxDurationMinutes {
		return 0, ErrDurationInvalid
	}
	return value, nil
}

func ValidateLeaseDuration(minutes, siteMax int) (int, error) {
	normalized, err := normalizeDurationMinutes(minutes)
	if err != nil {
		return 0, err
	}
	if siteMax < MinDurationMinutes || siteMax > HardMaxDurationMinutes {
		siteMax = HardMaxDurationMinutes
	}
	if normalized > siteMax {
		return 0, fmt.Errorf("%w (%d)", ErrDurationOverMax, siteMax)
	}
	return normalized, nil
}

func leaseExpiresAt(issuedAt time.Time, minutes int) time.Time {
	return issuedAt.UTC().Add(time.Duration(minutes) * time.Minute)
}

func truncateTTL(now, expiresAt time.Time, ttl time.Duration) time.Duration {
	if !expiresAt.After(now) {
		return 0
	}
	remain := expiresAt.Sub(now)
	if remain < ttl {
		return remain
	}
	return ttl
}

func mcpEnabled() bool {
	enabled, err := config.GetAs[bool](config.AllowMCPKey, false)
	return err == nil && enabled
}

var isMCPEnabled = mcpEnabled
