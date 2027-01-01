package jsonrpc

import (
	"bytes"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/pkg/metric"
	"github.com/nuomiiiii/lite/pkg/rpc"
	"github.com/nuomiiiii/lite/web/api"
)

func TestServePostEnforcesTieredSizeLimits(t *testing.T) {
	gin.SetMode(gin.TestMode)

	makePayload := func(padBytes int) []byte {
		return []byte(`{"jsonrpc":"2.0","id":1,"method":"rpc.ping","params":{"pad":"` + strings.Repeat("a", padBytes) + `"}}`)
	}

	t.Run("anonymous rejects body above 64 KiB", func(t *testing.T) {
		r := gin.New()
		r.POST("/api/rpc2", OnRpcRequest)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/rpc2", bytes.NewReader(makePayload(int(rpcAnonymousBodyLimit)+1024)))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("anonymous oversized status = %d, want %d: %s", rec.Code, http.StatusRequestEntityTooLarge, rec.Body.String())
		}
	})

	t.Run("anonymous allows body within 64 KiB", func(t *testing.T) {
		r := gin.New()
		r.POST("/api/rpc2", OnRpcRequest)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/rpc2", bytes.NewReader(makePayload(4096)))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("anonymous normal status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
		}
	})

	t.Run("authenticated allows body above 64 KiB within 8 MiB", func(t *testing.T) {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			api.SetPrincipal(c, rpc.NewUserPrincipal("admin-1"))
			c.Next()
		})
		r.POST("/api/rpc2", OnRpcRequest)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/rpc2", bytes.NewReader(makePayload(int(rpcAnonymousBodyLimit)+8192)))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("authenticated medium body status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
		}
	})

	t.Run("authenticated rejects body above 8 MiB", func(t *testing.T) {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			api.SetPrincipal(c, rpc.NewUserPrincipal("admin-1"))
			c.Next()
		})
		r.POST("/api/rpc2", OnRpcRequest)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/rpc2", bytes.NewReader(makePayload(int(rpcAuthenticatedBodyLimit)+1024)))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("authenticated oversized status = %d, want %d: %s", rec.Code, http.StatusRequestEntityTooLarge, rec.Body.String())
		}
	})
}

func TestPingVolatilityHandlesZeroMedianSpikes(t *testing.T) {
	if got := pingVolatility(0, 25); math.Abs(got-2.5) > 1e-9 {
		t.Fatalf("zero-median spike volatility = %v, want 2.5", got)
	}
	if got := pingVolatility(0, 0); got != 0 {
		t.Fatalf("all-zero latency volatility = %v, want 0", got)
	}
	if got := pingVolatility(30, 80); math.Abs(got-(50.0/30.0)) > 1e-9 {
		t.Fatalf("positive median volatility = %v, want %v", got, 50.0/30.0)
	}
	if got := pingVolatility(100, 150); math.Abs(got-1.0) > 1e-9 {
		t.Fatalf("high median clamped volatility = %v, want 1.0", got)
	}
}

func TestPublicPingStatsZeroMedianSpikeAndZeroMin(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	taskMap := map[string]models.PingTask{
		"1": {Id: 1, Name: "local", Type: "icmp", Interval: 60, Clients: models.StringArray{"node-1"}},
	}
	groups := publicPingMetricAggregateGroups{
		Avg: map[string][]metric.AggregatePoint{
			"1": {{Bucket: now, Value: 2.5, Count: 10, Tags: map[string]string{"task_id": "1"}}},
		},
		Min: map[string][]metric.AggregatePoint{
			"1": {{Bucket: now, Value: 0, Count: 10, Tags: map[string]string{"task_id": "1"}}},
		},
		Max: map[string][]metric.AggregatePoint{
			"1": {{Bucket: now, Value: 25, Count: 10, Tags: map[string]string{"task_id": "1"}}},
		},
		Last: map[string][]metric.AggregatePoint{
			"1": {{Bucket: now, Value: 0, Count: 10, Tags: map[string]string{"task_id": "1"}}},
		},
		Loss: map[string][]metric.AggregatePoint{
			"1": {{Bucket: now, Value: 0, Count: 10, Tags: map[string]string{"task_id": "1"}}},
		},
		LossAvailable: true,
		Window: map[string]metric.PingDistribution{
			"1": {OK: true, P50: 0, P99: 25, StdDev: 7.5},
		},
	}

	stats := publicPingStatsFromAggregateGroups("node-1", groups, taskMap, nil)
	if len(stats) != 1 {
		t.Fatalf("stats count = %d, want 1", len(stats))
	}
	got := stats[0]
	if got.Min == nil || *got.Min != 0 {
		t.Fatalf("zero min not preserved: %#v", got.Min)
	}
	if math.Abs(got.P99P50Ratio-2.5) > 1e-6 {
		t.Fatalf("zero-median spike P99P50Ratio = %v, want 2.5", got.P99P50Ratio)
	}
}
