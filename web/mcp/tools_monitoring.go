package mcp

import (
	"context"
	"math"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nuomiiiii/lite/database/clients"
	"github.com/nuomiiiii/lite/database/metricstore"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/database/tasks"
	"github.com/nuomiiiii/lite/database/trafficledger"
	"github.com/nuomiiiii/lite/pkg/trafficreset"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
)

func getNodeMetricsTool(lease models.MCPLease, uuid string) (any, error) {
	node, err := lookupAuthorizedNode(lease, uuid)
	if err != nil {
		return nil, err
	}
	online := agent_runtime.IsAgentOnline(node.UUID)
	reports := agent_runtime.GetLatestReport()
	report := reports[node.UUID]
	out := gin.H{
		"uuid":   node.UUID,
		"name":   node.Name,
		"online": online,
	}
	if report != nil {
		out["report"] = report
	}
	return out, nil
}

func getNodeTrafficTool(reqCtx context.Context, lease models.MCPLease, uuid string, now time.Time) (any, error) {
	if reqCtx == nil {
		reqCtx = context.Background()
	}
	node, err := lookupAuthorizedNode(lease, uuid)
	if err != nil {
		return nil, err
	}
	limit, limitType := clients.EffectiveTrafficLimit(node, now)
	var up, down int64
	hasReport := false
	if report := agent_runtime.GetLatestReport()[node.UUID]; report != nil {
		hasReport = true
		up, down = report.Network.TotalUp, report.Network.TotalDown
	}
	calibratedApplied := false
	calibrationUnavailable := false
	if db := database(); db != nil {
		ctx, cancel := context.WithTimeout(reqCtx, 5*time.Second)
		calibrated, unavailable, calErr := trafficledger.CurrentCalibratedCycleState(ctx, db, now)
		cancel()
		if calErr != nil {
			return nil, errTool("failed to load calibrated traffic usage")
		}
		if _, skip := unavailable[node.UUID]; skip {
			calibrationUnavailable = true
		} else if value, ok := calibrated[node.UUID]; ok {
			up, down = value.Up, value.Down
			calibratedApplied = true
		}
	}
	used := trafficledger.BillableUsage(limitType, up, down)
	usagePct := 0.0
	if limit > 0 {
		usagePct = math.Round(float64(used)/float64(limit)*10000) / 100
	}
	schedule := trafficreset.FromFields(node.TrafficResetDay, node.TrafficResetTime, node.TrafficResetTimezone)
	return gin.H{
		"uuid":                    node.UUID,
		"name":                    node.Name,
		"has_report":              hasReport,
		"calibrated":              calibratedApplied,
		"calibration_unavailable": calibrationUnavailable,
		"up_bytes":                up,
		"down_bytes":              down,
		"billable_bytes":          used,
		"limit_bytes":             limit,
		"limit_type":              limitType,
		"usage_percent":           usagePct,
		"cycle_key":               schedule.CycleKey(now),
		"next_reset_at":           schedule.FormatNext(now),
		"traffic_reset_day":       node.TrafficResetDay,
		"traffic_reset_time":      node.TrafficResetTime,
		"traffic_reset_tz":        node.TrafficResetTimezone,
	}, nil
}

func getPingStatsTool(reqCtx context.Context, lease models.MCPLease, args map[string]any, now time.Time) (any, error) {
	if reqCtx == nil {
		reqCtx = context.Background()
	}
	node, err := lookupAuthorizedNode(lease, stringArg(args, "agent_uuid"))
	if err != nil {
		return nil, err
	}
	hours := intArg(args, "hours")
	if hours < 1 {
		hours = 1
	}
	if hours > 168 {
		hours = 168
	}
	end := now.UTC()
	start := end.Add(-time.Duration(hours) * time.Hour)
	queryCtx, cancel := context.WithTimeout(reqCtx, 10*time.Second)
	defer cancel()
	recs, err := metricstore.GetPingRecords(queryCtx, node.UUID, -1, start, end)
	if err != nil {
		return nil, err
	}
	allTasks, err := tasks.GetAllPingTasks()
	if err != nil {
		return nil, err
	}
	recsByTask := make(map[uint][]models.PingRecord, len(allTasks))
	for _, r := range recs {
		if r.Client == node.UUID {
			recsByTask[r.TaskId] = append(recsByTask[r.TaskId], r)
		}
	}
	outTasks := make([]gin.H, 0, len(allTasks))
	for _, task := range allTasks {
		if !task.AppliesToClient(node.UUID) {
			continue
		}
		var (
			total, lossCount, valid int
			hasValid                bool
			minLat, maxLat, sum     float64
			latest                  = -1.0
			latestTs                time.Time
			latencies               []float64
		)
		for _, r := range recsByTask[task.Id] {
			total++
			if r.Value < 0 {
				lossCount++
				continue
			}
			valid++
			sum += r.Value
			latencies = append(latencies, r.Value)
			if !hasValid || r.Value < minLat {
				minLat = r.Value
				hasValid = true
			}
			if r.Value > maxLat {
				maxLat = r.Value
			}
			if latestTs.IsZero() || r.Time.After(latestTs) {
				latestTs = r.Time
				latest = r.Value
			}
		}
		lossRate := 0.0
		if total > 0 {
			lossRate = math.Round(float64(lossCount)/float64(total)*10000) / 100
		}
		entry := gin.H{
			"task_id":  task.Id,
			"name":     task.Name,
			"type":     task.Type,
			"interval": task.Interval,
			"total":    total,
			"valid":    valid,
			"loss":     lossRate,
		}
		if valid > 0 {
			sort.Float64s(latencies)
			p50 := metricstore.RoundLatencyMS(mcpPercentile(latencies, 0.50))
			p99 := metricstore.RoundLatencyMS(mcpPercentile(latencies, 0.99))
			ratio := 0.0
			if p50 >= 0 && p99 >= p50 {
				ratio = (p99 - p50) / math.Max(math.Min(p50, 50.0), 10.0)
			}
			entry["min"] = metricstore.RoundLatencyMS(minLat)
			entry["max"] = metricstore.RoundLatencyMS(maxLat)
			entry["avg"] = metricstore.RoundLatencyMS(sum / float64(valid))
			entry["latest"] = metricstore.RoundLatencyMS(latest)
			entry["p50"] = p50
			entry["p99"] = p99
			entry["p99_p50_ratio"] = math.Round(ratio*10000) / 10000
		}
		outTasks = append(outTasks, entry)
	}
	return gin.H{
		"uuid":  node.UUID,
		"name":  node.Name,
		"start": start.Format(time.RFC3339),
		"end":   end.Format(time.RFC3339),
		"hours": hours,
		"tasks": outTasks,
	}, nil
}

func mcpPercentile(sorted []float64, pct float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if pct <= 0 {
		return sorted[0]
	}
	if pct >= 1 {
		return sorted[len(sorted)-1]
	}
	pos := float64(len(sorted)-1) * pct
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	return sorted[lo] + (sorted[hi]-sorted[lo])*(pos-float64(lo))
}
