package jsonrpc

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/nuomiiiii/lite/database/clients"
	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/database/tasks"
	"github.com/nuomiiiii/lite/database/trafficledger"
	"github.com/nuomiiiii/lite/pkg/config"
	"github.com/nuomiiiii/lite/pkg/rpc"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
)

type dashboardAlertLatest struct {
	Title      string     `json:"title"`
	NodeName   string     `json:"node_name,omitempty"`
	NodeUUID   string     `json:"node_uuid,omitempty"`
	TaskID     uint       `json:"task_id,omitempty"`
	TaskName   string     `json:"task_name,omitempty"`
	OccurredAt *time.Time `json:"occurred_at,omitempty"`
	DueAt      *time.Time `json:"due_at,omitempty"`
}

type dashboardAlertAffectedItem struct {
	Kind       string     `json:"kind"`
	Title      string     `json:"title"`
	NodeUUID   string     `json:"node_uuid,omitempty"`
	NodeName   string     `json:"node_name,omitempty"`
	TaskID     uint       `json:"task_id,omitempty"`
	TaskName   string     `json:"task_name,omitempty"`
	OccurredAt *time.Time `json:"occurred_at,omitempty"`
	DueAt      *time.Time `json:"due_at,omitempty"`
}

type dashboardAlertSummary struct {
	Current        int                          `json:"current"`
	AffectedNodes  int                          `json:"affected_nodes"`
	RecoveredToday int                          `json:"recovered_today"`
	LatestAlert    *dashboardAlertLatest        `json:"latest_alert,omitempty"`
	Error          string                       `json:"error,omitempty"`
	Items          []dashboardAlertAffectedItem `json:"-"`
}

type dashboardAlertSummaries struct {
	Resource    dashboardAlertSummary `json:"resource"`
	Offline     dashboardAlertSummary `json:"offline"`
	LatencyLoss dashboardAlertSummary `json:"latency_loss"`
	Traffic     dashboardAlertSummary `json:"traffic"`
	ReturnRoute dashboardAlertSummary `json:"return_route"`
	Billing     dashboardAlertSummary `json:"billing"`
}

type dashboardAlertItemsResponse struct {
	Kind        string                       `json:"kind"`
	Items       []dashboardAlertAffectedItem `json:"items"`
	GeneratedAt time.Time                    `json:"generated_at"`
}

var dashboardAlertKinds = map[string]struct{}{
	"offline": {}, "resource": {}, "latency_loss": {}, "traffic": {}, "return_route": {}, "billing": {},
}

func adminGetDashboardAlertItems(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	rawKind, _ := rpc.GetParamAs[string](req, "kind")
	kind := strings.ToLower(strings.TrimSpace(rawKind))
	if _, ok := dashboardAlertKinds[kind]; !ok {
		return nil, rpc.MakeError(rpc.InvalidParams, "unsupported dashboard alert kind", nil)
	}
	clientList, err := clients.GetAllClientBasicInfo()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	now := time.Now().UTC()
	loc := dashboardClock()
	clientByID := make(map[string]models.Client, len(clientList))
	for _, client := range clientList {
		clientByID[client.UUID] = client
	}
	reports := agent_runtime.GetLatestReport()
	var summary dashboardAlertSummary
	switch kind {
	case "offline":
		summary = buildDashboardOfflineAlerts(clientByID, now, loc)
	case "resource":
		summary = buildDashboardResourceAlerts(clientByID, reports)
	case "latency_loss":
		summary = buildDashboardLatencyAlerts(clientByID, now, loc)
	case "traffic":
		summary = buildDashboardTrafficAlerts(clientList, reports, now)
	case "return_route":
		summary = buildDashboardReturnRouteAlerts(clientByID, now, loc)
	case "billing":
		summary = buildDashboardBillingAlerts(clientList, now)
	}
	if summary.Error != "" {
		return nil, rpc.MakeError(rpc.InternalError, summary.Error, nil)
	}
	if summary.Items == nil {
		summary.Items = []dashboardAlertAffectedItem{}
	}
	return dashboardAlertItemsResponse{Kind: kind, Items: summary.Items, GeneratedAt: now}, nil
}

func buildDashboardAlerts(clientList []models.Client, now time.Time, loc *time.Location) dashboardAlertSummaries {
	clientByID := make(map[string]models.Client, len(clientList))
	for _, client := range clientList {
		clientByID[client.UUID] = client
	}
	reports := agent_runtime.GetLatestReport()
	return dashboardAlertSummaries{
		Resource:    buildDashboardResourceAlerts(clientByID, reports),
		Offline:     buildDashboardOfflineAlerts(clientByID, now, loc),
		LatencyLoss: buildDashboardLatencyAlerts(clientByID, now, loc),
		Traffic:     buildDashboardTrafficAlerts(clientList, reports, now),
		ReturnRoute: buildDashboardReturnRouteAlerts(clientByID, now, loc),
		Billing:     buildDashboardBillingAlerts(clientList, now),
	}
}

func buildDashboardResourceAlerts(clientByID map[string]models.Client, reports map[string]*v2.Report) dashboardAlertSummary {
	var rules []models.LoadNotification
	if err := dbcore.GetReadDBInstance().Find(&rules).Error; err != nil {
		return dashboardAlertSummary{Error: err.Error()}
	}
	result := dashboardAlertSummary{}
	affected := make(map[string]struct{})
	for _, rule := range rules {
		for _, clientID := range rule.Clients {
			report := reports[clientID]
			client, exists := clientByID[clientID]
			if report == nil || !exists {
				continue
			}
			value, ok := dashboardResourceValue(report, client, rule.Metric)
			if !ok || value < float64(rule.Threshold) {
				continue
			}
			title := strings.TrimSpace(rule.Name)
			if title == "" {
				title = strings.ToUpper(strings.TrimSpace(rule.Metric))
			}
			if _, seen := affected[clientID]; !seen {
				affected[clientID] = struct{}{}
				result.Items = append(result.Items, dashboardAlertAffectedItem{
					Kind: "resource", Title: title, NodeUUID: clientID, NodeName: client.Name,
				})
			}
			setDashboardLatest(&result, title, client.Name, clientID, 0, "", report.UpdatedAt)
		}
	}
	result.Current = len(result.Items)
	result.AffectedNodes = len(affected)
	return result
}

func dashboardResourceValue(report *v2.Report, client models.Client, metricName string) (float64, bool) {
	percentage := func(used, total int64) (float64, bool) {
		if total <= 0 {
			return 0, false
		}
		return float64(used) / float64(total) * 100, true
	}
	switch strings.ToLower(strings.TrimSpace(metricName)) {
	case "cpu":
		return report.CPU.Usage, true
	case "gpu":
		if report.GPU == nil {
			return 0, false
		}
		return report.GPU.AverageUsage, true
	case "ram":
		total := report.Ram.Total
		if total <= 0 {
			total = client.MemTotal
		}
		return percentage(report.Ram.Used, total)
	case "swap":
		total := report.Swap.Total
		if total <= 0 {
			total = client.SwapTotal
		}
		return percentage(report.Swap.Used, total)
	case "disk":
		total := report.Disk.Total
		if total <= 0 {
			total = client.DiskTotal
		}
		return percentage(report.Disk.Used, total)
	case "load":
		return report.Load.Load1, true
	case "net_in", "netin":
		return float64(report.Network.Down) * 8 / 1_000_000, true
	case "net_out", "netout":
		return float64(report.Network.Up) * 8 / 1_000_000, true
	default:
		return 0, false
	}
}

func buildDashboardOfflineAlerts(clientByID map[string]models.Client, now time.Time, loc *time.Location) dashboardAlertSummary {
	var notifications []models.OfflineNotification
	if err := dbcore.GetReadDBInstance().Where("enable = ?", true).Find(&notifications).Error; err != nil {
		return dashboardAlertSummary{Error: err.Error()}
	}
	online := make(map[string]struct{})
	for _, clientID := range agent_runtime.GetAllOnlineUUIDs() {
		online[clientID] = struct{}{}
	}
	result := dashboardAlertSummary{}
	for _, notification := range notifications {
		client, exists := clientByID[notification.Client]
		if !exists {
			continue
		}
		if _, isOnline := online[notification.Client]; isOnline {
			if notification.LastNotified != nil && sameDashboardDay(*notification.LastNotified, now, loc) {
				result.RecoveredToday++
			}
			continue
		}
		result.Current++
		result.AffectedNodes++
		result.Items = append(result.Items, dashboardAlertAffectedItem{
			Kind: "offline", Title: "offline", NodeUUID: notification.Client, NodeName: client.Name,
		})
		if notification.LastNotified != nil {
			setDashboardLatest(&result, "offline", client.Name, notification.Client, 0, "", *notification.LastNotified)
		}
	}
	return result
}

func buildDashboardLatencyAlerts(clientByID map[string]models.Client, now time.Time, loc *time.Location) dashboardAlertSummary {
	var notifications []models.PingLossNotification
	if err := dbcore.GetReadDBInstance().Preload("Task").Where("enable = ?", true).Find(&notifications).Error; err != nil {
		return dashboardAlertSummary{Error: err.Error()}
	}
	result := dashboardAlertSummary{}
	affected := make(map[string]struct{})
	for _, notification := range notifications {
		nodeName := clientByID[notification.Client].Name
		if notification.LossEnabled && notification.AlertActive {
			result.Current++
			affected[notification.Client] = struct{}{}
			result.Items = append(result.Items, dashboardAlertAffectedItem{
				Kind: "latency_loss", Title: "丢包异常", NodeUUID: notification.Client,
				NodeName: nodeName, TaskID: notification.TaskId, TaskName: notification.Task.Name,
			})
			if notification.LastNotified != nil {
				setDashboardLatest(&result, "丢包异常", nodeName, notification.Client,
					notification.TaskId, notification.Task.Name, *notification.LastNotified)
			}
		} else if notification.LossEnabled && notification.LastNotified != nil && sameDashboardDay(*notification.LastNotified, now, loc) {
			result.RecoveredToday++
		}

		if notification.LatencyAlerting() {
			title := "延迟过高"
			if notification.NormalizedLatencyAlertState() == models.LatencyAlertLow {
				title = "延迟过低"
			}
			result.Current++
			affected[notification.Client] = struct{}{}
			result.Items = append(result.Items, dashboardAlertAffectedItem{
				Kind: "latency_loss", Title: title, NodeUUID: notification.Client,
				NodeName: nodeName, TaskID: notification.TaskId, TaskName: notification.Task.Name,
			})
			if notification.LatencyLastNotified != nil {
				setDashboardLatest(&result, title, nodeName, notification.Client,
					notification.TaskId, notification.Task.Name, *notification.LatencyLastNotified)
			}
		} else if notification.LatencyEnabled && notification.LatencyLastNotified != nil && sameDashboardDay(*notification.LatencyLastNotified, now, loc) {
			result.RecoveredToday++
		}
	}
	result.AffectedNodes = len(affected)
	return result
}

func buildDashboardTrafficAlerts(clientList []models.Client, reports map[string]*v2.Report, now time.Time) dashboardAlertSummary {
	enabled, err := config.GetAs[bool](config.NotificationEnabledKey, true)
	if err != nil {
		return dashboardAlertSummary{Error: err.Error()}
	}
	threshold, err := config.GetAs[float64](config.TrafficLimitPercentageKey, 80.0)
	if err != nil {
		return dashboardAlertSummary{Error: err.Error()}
	}
	if !enabled || threshold <= 0 {
		return dashboardAlertSummary{}
	}
	calibrated, unavailable, calibrationErr := trafficledger.CurrentCalibratedCycleState(
		context.Background(), dbcore.GetDBInstance(), now,
	)
	if calibrationErr != nil {
		return dashboardAlertSummary{Error: calibrationErr.Error()}
	}
	result := dashboardAlertSummary{}
	for _, client := range clientList {
		if _, skip := unavailable[client.UUID]; skip {
			continue
		}
		report := reports[client.UUID]
		calUsage, hasCalibrated := calibrated[client.UUID]
		if report == nil && !hasCalibrated {
			continue
		}
		limit, limitType := clients.EffectiveTrafficLimit(client, now)
		if limit <= 0 {
			continue
		}
		var usage trafficledger.Usage
		if hasCalibrated {
			usage = calUsage
		} else {
			usage = trafficledger.Usage{Up: report.Network.TotalUp, Down: report.Network.TotalDown}
		}
		used := trafficledger.BillableUsage(limitType, usage.Up, usage.Down)
		percent := float64(used) / float64(limit) * 100
		if percent < threshold {
			continue
		}
		result.Current++
		result.AffectedNodes++
		title := fmt.Sprintf("%.0f%%", percent)
		result.Items = append(result.Items, dashboardAlertAffectedItem{
			Kind: "traffic", Title: title, NodeUUID: client.UUID, NodeName: client.Name,
		})
		if report != nil {
			setDashboardLatest(&result, title, client.Name, client.UUID, 0, "", report.UpdatedAt)
		}
	}
	return result
}

func buildDashboardReturnRouteAlerts(clientByID map[string]models.Client, now time.Time, loc *time.Location) dashboardAlertSummary {
	result := dashboardAlertSummary{}
	db := dbcore.GetReadDBInstance()
	var switchedTasks []models.ReturnRouteTask
	switchedTaskIDs := db.Model(&models.ReturnRouteStatus{}).Select("task_id").Where("state = ?", "switched")
	if err := db.Where("enabled = ? AND id IN (?)", true, switchedTaskIDs).Order("id ASC").Find(&switchedTasks).Error; err != nil {
		result.Error = err.Error()
	} else {
		affected := make(map[string]struct{}, len(switchedTasks))
		for _, task := range switchedTasks {
			affected[task.Client] = struct{}{}
			result.Items = append(result.Items, dashboardAlertAffectedItem{
				Kind: "return_route", Title: task.Name, NodeUUID: task.Client,
				NodeName: clientByID[task.Client].Name, TaskID: task.Id, TaskName: task.Name,
			})
		}
		result.Current = len(result.Items)
		result.AffectedNodes = len(affected)
	}
	dayStart := dashboardDay(now, loc).UTC()
	dayEnd := dashboardDay(now, loc).AddDate(0, 0, 1).UTC()
	recoveries, err := tasks.QueryReturnRouteEvents(tasks.ReturnRouteEventQuery{
		Page: 1, PageSize: 1, Kind: "recovery", Start: &dayStart, End: &dayEnd,
	})
	if err == nil {
		result.RecoveredToday = int(recoveries.Total)
	} else if result.Error == "" {
		result.Error = err.Error()
	}
	latest, err := tasks.QueryReturnRouteEvents(tasks.ReturnRouteEventQuery{Page: 1, PageSize: 1, Kind: "switch"})
	if err == nil && len(latest.Events) > 0 {
		event := latest.Events[0]
		occurredAt := event.OccurredAt.UTC()
		result.LatestAlert = &dashboardAlertLatest{
			Title:      strings.TrimSpace(event.FromLine + " -> " + event.ToLine),
			NodeName:   event.NodeName,
			NodeUUID:   event.Client,
			TaskID:     event.TaskId,
			TaskName:   event.TaskName,
			OccurredAt: &occurredAt,
		}
	} else if err != nil && result.Error == "" {
		result.Error = err.Error()
	}
	return result
}

func buildDashboardBillingAlerts(clientList []models.Client, now time.Time) dashboardAlertSummary {
	enabled, err := config.GetAs[bool](config.ExpireNotificationEnabledKey, true)
	if err != nil {
		return dashboardAlertSummary{Error: err.Error()}
	}
	leadDays, err := config.GetAs[int](config.ExpireNotificationLeadDaysKey, 7)
	if err != nil {
		return dashboardAlertSummary{Error: err.Error()}
	}
	if !enabled || leadDays < 0 {
		return dashboardAlertSummary{}
	}
	deadline := now.AddDate(0, 0, leadDays)
	result := dashboardAlertSummary{}
	var nearest *models.Client
	for index := range clientList {
		client := &clientList[index]
		if client.ExpiredAt == nil || client.ExpiredAt.After(deadline) {
			continue
		}
		result.Current++
		result.AffectedNodes++
		dueAt := client.ExpiredAt.UTC()
		title := dashboardBillingAlertTitle(dueAt, now)
		result.Items = append(result.Items, dashboardAlertAffectedItem{
			Kind: "billing", Title: title, NodeUUID: client.UUID, NodeName: client.Name, DueAt: &dueAt,
		})
		if nearest == nil || client.ExpiredAt.Before(*nearest.ExpiredAt) {
			nearest = client
		}
	}
	sort.SliceStable(result.Items, func(left, right int) bool {
		return result.Items[left].DueAt.Before(*result.Items[right].DueAt)
	})
	if nearest != nil {
		dueAt := nearest.ExpiredAt.UTC()
		result.LatestAlert = &dashboardAlertLatest{
			Title:    dashboardBillingAlertTitle(dueAt, now),
			NodeName: nearest.Name,
			NodeUUID: nearest.UUID,
			DueAt:    &dueAt,
		}
	}
	return result
}

func dashboardBillingAlertTitle(expiry, now time.Time) string {
	hours := expiry.Sub(now).Hours()
	if hours < 0 {
		return fmt.Sprintf("expired %d days", int(math.Ceil(-hours/24)))
	}
	return fmt.Sprintf("%d days left", int(math.Ceil(hours/24)))
}

func setDashboardLatest(summary *dashboardAlertSummary, title, nodeName, nodeUUID string, taskID uint, taskName string, occurredAt time.Time) {
	if occurredAt.IsZero() {
		return
	}
	when := occurredAt.UTC()
	if summary.LatestAlert != nil && summary.LatestAlert.OccurredAt != nil && !when.After(*summary.LatestAlert.OccurredAt) {
		return
	}
	summary.LatestAlert = &dashboardAlertLatest{
		Title: title, NodeName: nodeName, NodeUUID: nodeUUID, TaskID: taskID, TaskName: taskName, OccurredAt: &when,
	}
}

func sameDashboardDay(left, right time.Time, loc *time.Location) bool {
	return dashboardDay(left, loc).Equal(dashboardDay(right, loc))
}
