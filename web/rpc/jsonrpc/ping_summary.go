package jsonrpc

import (
	"math"
	"sort"
	"time"

	"github.com/nuomiiiii/lite/database/metricstore"
	"github.com/nuomiiiii/lite/database/models"
)

type pingRecordSummary struct {
	Total  int
	Valid  int
	Loss   float64
	Min    float64
	Max    float64
	Avg    float64
	Latest float64
	P50    float64
	P99    float64
	Tail   float64
}

func summarizePingRecords(records []models.PingRecord, taskID uint, clientUUID string, includePercentiles bool) pingRecordSummary {
	var (
		total     int
		lossCount int
		valid     int
		hasValid  bool
		minLat    float64
		maxLat    float64
		sum       float64
		latest    = -1.0
		latestTs  time.Time
		values    []float64
	)
	if includePercentiles {
		values = make([]float64, 0, len(records))
	}
	for _, r := range records {
		if r.TaskId != taskID {
			continue
		}
		if clientUUID != "" && r.Client != clientUUID {
			continue
		}
		total++
		if r.Value < 0 {
			lossCount++
			continue
		}
		valid++
		sum += r.Value
		if includePercentiles {
			values = append(values, r.Value)
		}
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

	out := pingRecordSummary{
		Total:  total,
		Valid:  valid,
		Min:    metricstore.RoundLatencyMS(minLat),
		Max:    metricstore.RoundLatencyMS(maxLat),
		Latest: metricstore.RoundLatencyMS(latest),
	}
	if total > 0 {
		out.Loss = float64(lossCount) / float64(total) * 100
	}
	if valid > 0 {
		out.Avg = metricstore.RoundLatencyMS(sum / float64(valid))
	}
	if includePercentiles && len(values) > 0 {
		sort.Float64s(values)
		out.P50 = metricstore.RoundLatencyMS(linearPercentile(values, 0.50))
		out.P99 = metricstore.RoundLatencyMS(linearPercentile(values, 0.99))
		if valid > 0 {
			out.Tail = pingVolatility(out.P50, out.P99)
		}
	}
	return out
}

func linearPercentile(sorted []float64, pct float64) float64 {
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
	frac := pos - float64(lo)
	return sorted[lo] + (sorted[hi]-sorted[lo])*frac
}
