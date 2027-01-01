package jsonrpc

import (
	"context"
	"time"

	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/database/notification"
	"github.com/nuomiiiii/lite/database/notificationdefaults"
	"github.com/nuomiiiii/lite/pkg/rpc"
	"github.com/nuomiiiii/lite/utils/notifier"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
	"gorm.io/gorm/clause"
)

// admin.notification.go
// 通知相关 RPC2 方法（admin 命名空间）：负载告警、离线通知、流量报告、丢包告警。

func init() {
	// load notifications
	reg("addLoadNotification", adminAddLoadNotification, "Create a load notification")
	reg("deleteLoadNotification", adminDeleteLoadNotification, "Delete load notifications by ids")
	reg("editLoadNotification", adminEditLoadNotification, "Edit load notifications")
	reg("getAllLoadNotifications", adminGetAllLoadNotifications, "List all load notifications")
	reg("listCurrentLoadAlerts", adminListCurrentLoadAlerts, "List active load alerts")
	reg("setLoadAlertSilence", adminSetLoadAlertSilence, "Silence or unsilence an active load alert")
	reg("listAlertCenter", adminListAlertCenter, "List current alerts and active silences")
	reg("setAlertCenterSilence", adminSetAlertCenterSilence, "Silence or unsilence an alert from the alert center")
	// offline notifications
	reg("listOfflineNotifications", adminListOfflineNotifications, "List offline notifications")
	reg("editOfflineNotification", adminEditOfflineNotification, "Edit offline notifications")
	reg("enableOfflineNotification", adminEnableOfflineNotification, "Enable offline notifications for clients")
	reg("disableOfflineNotification", adminDisableOfflineNotification, "Disable offline notifications for clients")
	reg("getOfflineNotificationDefault", adminGetOfflineNotificationDefault, "Get the default offline notification for new clients")
	reg("setOfflineNotificationDefault", adminSetOfflineNotificationDefault, "Set the default offline notification for new clients")
	// traffic report notifications
	reg("listTrafficReportNotifications", adminListTrafficReport, "List traffic report notifications")
	reg("editTrafficReportNotifications", adminEditTrafficReport, "Edit traffic report notifications")
	reg("enableTrafficReportNotifications", adminEnableTrafficReport, "Enable traffic report notifications")
	reg("disableTrafficReportNotifications", adminDisableTrafficReport, "Disable traffic report notifications")
	reg("getTrafficReportDefault", adminGetTrafficReportDefault, "Get the default traffic report for new clients")
	reg("setTrafficReportDefault", adminSetTrafficReportDefault, "Set the default traffic report for new clients")
	reg("sendDailyTrafficReport", adminSendDailyTrafficReport, "Send the daily traffic report immediately")
	// ping loss notifications
	reg("listPingLossNotifications", adminListPingLossNotifications, "List ping loss notifications")
	reg("addPingLossNotification", adminAddPingLossNotification, "Create a ping loss notification")
	reg("editPingLossNotifications", adminEditPingLossNotifications, "Edit ping loss notifications")
	reg("upsertPingLossNotifications", adminUpsertPingLossNotifications, "Create or edit ping loss notifications in a batch")
	reg("deletePingLossNotifications", adminDeletePingLossNotifications, "Delete ping loss notifications")
	reg("getPingLossNotificationDefault", adminGetPingLossNotificationDefault, "Get the default ping loss notification for new clients")
	reg("setPingLossNotificationDefault", adminSetPingLossNotificationDefault, "Set the default ping loss notification for new clients")
	reg("getLatencyAnomalyNotificationDefault", adminGetLatencyAnomalyNotificationDefault, "Get the default latency anomaly notification for new clients")
	reg("setLatencyAnomalyNotificationDefault", adminSetLatencyAnomalyNotificationDefault, "Set the default latency anomaly notification for new clients")
}

// reg 是 admin 命名空间方法的注册便捷封装。
func reg(name string, h rpc.Handler, summary string) {
	RegisterWithGroupAndMeta(name, rpc.RoleAdmin, h, &rpc.MethodMeta{Name: "admin:" + name, Summary: summary})
}

func adminAddLoadNotification(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		Clients   []string `json:"clients"`
		DefaultOn bool     `json:"default_on"`
		Name      string   `json:"name"`
		Metric    string   `json:"metric"`
		Threshold float32  `json:"threshold"`
		Ratio     float32  `json:"ratio"`
		Interval  int      `json:"interval"`
	}
	req.BindParams(&params)
	if params.Metric == "" || params.Threshold == 0 || params.Ratio == 0 || params.Interval == 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "metric, threshold, ratio and interval are required", nil)
	}
	if !params.DefaultOn && len(params.Clients) == 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "clients is required when default_on is false", nil)
	}
	if params.Interval > 4*60 || params.Interval <= 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "Interval must be between 1 and 240 minutes", nil)
	}
	if params.Ratio <= 0 || params.Ratio > 1 {
		return nil, rpc.MakeError(rpc.InvalidParams, "Ratio must be between 0 and 1", nil)
	}
	taskID, err := notification.AddLoadNotification(params.Clients, params.DefaultOn, params.Name, params.Metric, params.Threshold, params.Ratio, params.Interval)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	return map[string]any{"task_id": taskID}, nil
}

func adminDeleteLoadNotification(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		ID []uint `json:"id"`
	}
	req.BindParams(&params)
	if len(params.ID) == 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "id is required", nil)
	}
	if err := notification.DeleteLoadNotification(params.ID); err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	return nil, nil
}

func adminEditLoadNotification(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		Notifications []*models.LoadNotification `json:"notifications"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request data", nil)
	}
	if err := notification.EditLoadNotification(params.Notifications); err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	return nil, nil
}

func adminGetAllLoadNotifications(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	list, err := notification.GetAllLoadNotifications()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	return list, nil
}

func adminListCurrentLoadAlerts(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	list, err := notification.ListCurrentLoadAlerts(time.Now().UTC())
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	return list, nil
}

func adminListAlertCenter(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	online := make(map[string]struct{})
	for _, clientID := range agent_runtime.GetAllOnlineUUIDs() {
		online[clientID] = struct{}{}
	}
	list, err := notification.ListAlertCenter(time.Now().UTC(), online)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	if list == nil {
		list = []notification.AlertCenterItem{}
	}
	return list, nil
}

func adminSetAlertCenterSilence(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		Kind   string `json:"kind"`
		ID     string `json:"id"`
		Target string `json:"target"`
		Label  string `json:"label"`
		Mode   string `json:"mode"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request data", nil)
	}
	target := params.Target
	if target == "" {
		target = params.ID
	}
	if err := notification.SetAlertCenterSilence(params.Kind, target, params.Label, params.Mode, time.Now().UTC()); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
	}
	return nil, nil
}

func adminSetLoadAlertSilence(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		NotificationID uint   `json:"notification_id"`
		Client         string `json:"client"`
		Mode           string `json:"mode"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request data", nil)
	}
	if err := notification.SetLoadAlertSilence(params.NotificationID, params.Client, params.Mode, time.Now().UTC()); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
	}
	return nil, nil
}

func adminListOfflineNotifications(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var notifications []models.OfflineNotification
	if err := dbcore.GetReadDBInstance().Model(&models.OfflineNotification{}).Find(&notifications).Error; err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to list offline notifications: "+err.Error(), nil)
	}
	return notifications, nil
}

func adminEditOfflineNotification(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var notifications []models.OfflineNotification
	if err := req.BindParams(&notifications); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	if len(notifications) == 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "At least one notification is required", nil)
	}
	for _, noti := range notifications {
		if noti.Client == "" {
			return nil, rpc.MakeError(rpc.InvalidParams, "Client UUID cannot be empty", nil)
		}
		if noti.GracePeriod <= 0 {
			return nil, rpc.MakeError(rpc.InvalidParams, "GracePeriod must be a positive integer", nil)
		}
	}
	err := dbcore.GetDBInstance().Model(&models.OfflineNotification{}).
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "client"}},
			DoUpdates: clause.AssignmentColumns([]string{"enable", "grace_period"}),
		}).
		Select("*").Create(notifications).Error
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to edit offline notifications: "+err.Error(), nil)
	}
	return nil, nil
}

// setOfflineNotificationEnable 是 enable/disable 的共享实现。
func setOfflineNotificationEnable(req *rpc.JsonRpcRequest, enable bool) *rpc.JsonRpcError {
	var uuids []string
	if err := req.BindParams(&uuids); err != nil {
		return rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	notifications := make([]models.OfflineNotification, 0, len(uuids))
	for _, uuid := range uuids {
		notifications = append(notifications, models.OfflineNotification{Client: uuid, Enable: enable})
	}
	err := dbcore.GetDBInstance().Model(&models.OfflineNotification{}).
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "client"}},
			DoUpdates: clause.AssignmentColumns([]string{"enable"}),
		}).
		Select("client", "enable").Create(notifications).Error
	if err != nil {
		return rpc.MakeError(rpc.InternalError, "Failed to update offline notifications: "+err.Error(), nil)
	}
	return nil
}

func adminEnableOfflineNotification(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	if e := setOfflineNotificationEnable(req, true); e != nil {
		return nil, e
	}
	return nil, nil
}

func adminDisableOfflineNotification(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	if e := setOfflineNotificationEnable(req, false); e != nil {
		return nil, e
	}
	return nil, nil
}

func adminGetOfflineNotificationDefault(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	value, err := notificationdefaults.GetOfflineNotificationDefaultConfig()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	return value, nil
}

func adminSetOfflineNotificationDefault(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var value notificationdefaults.OfflineNotificationDefaultConfig
	if err := req.BindParams(&value); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	if err := notificationdefaults.SetOfflineNotificationDefaultConfig(value); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
	}
	return value, nil
}

func adminListTrafficReport(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	list, err := notification.ListTrafficReportNotifications()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to list traffic report notifications: "+err.Error(), nil)
	}
	return list, nil
}

func adminEditTrafficReport(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var notifications []models.TrafficReportNotification
	if err := req.BindParams(&notifications); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	if len(notifications) == 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "At least one notification is required", nil)
	}
	if err := notification.ValidateTrafficReportNotifications(notifications); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
	}
	if err := notification.EditTrafficReportNotifications(notifications); err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to edit traffic report notifications: "+err.Error(), nil)
	}
	return nil, nil
}

func adminEnableTrafficReport(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var uuids []string
	if err := req.BindParams(&uuids); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	if err := notification.EnableTrafficReportNotifications(uuids); err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to enable traffic report notifications: "+err.Error(), nil)
	}
	return nil, nil
}

func adminDisableTrafficReport(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var uuids []string
	if err := req.BindParams(&uuids); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	if err := notification.DisableTrafficReportNotifications(uuids); err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to disable traffic report notifications: "+err.Error(), nil)
	}
	return nil, nil
}

func adminGetTrafficReportDefault(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	value, err := notificationdefaults.GetTrafficReportDefaultConfig()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	return value, nil
}

func adminSetTrafficReportDefault(_ context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var value notificationdefaults.TrafficReportDefaultConfig
	if err := req.BindParams(&value); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	if err := notificationdefaults.SetTrafficReportDefaultConfig(value); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
	}
	return value, nil
}

func adminSendDailyTrafficReport(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	result, err := notifier.SendDailyTrafficReportNow()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to send daily traffic report: "+err.Error(), nil)
	}
	return result, nil
}

func adminListPingLossNotifications(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	list, err := notification.ListPingLossNotifications()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to list ping loss notifications: "+err.Error(), nil)
	}
	return list, nil
}

func adminAddPingLossNotification(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params models.PingLossNotification
	if err := req.BindParams(&params); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	id, err := notification.AddPingLossNotification(params)
	if err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
	}
	params.Id = 0
	recordPingLossSaves(ctx, []*models.PingLossNotification{&params})
	return map[string]any{"id": id}, nil
}

func adminEditPingLossNotifications(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		Notifications []*models.PingLossNotification `json:"notifications"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	if err := notification.EditPingLossNotifications(params.Notifications); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
	}
	recordPingLossSaves(ctx, params.Notifications)
	return nil, nil
}

func adminUpsertPingLossNotifications(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		Notifications []*models.PingLossNotification `json:"notifications"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	if err := notification.UpsertPingLossNotifications(params.Notifications); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
	}
	recordPingLossSaves(ctx, params.Notifications)
	return nil, nil
}

func adminDeletePingLossNotifications(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		ID []uint `json:"id"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	subjects := loadPingLossAuditSubjects(params.ID)
	if err := notification.DeletePingLossNotifications(params.ID); err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	level, key, auditParams := pingLossDeleteAudit(subjects)
	writePingLossAudit(ctx, level, key, auditParams)
	return nil, nil
}

func adminGetPingLossNotificationDefault(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	value, err := notificationdefaults.GetPingLossNotificationDefaultConfig()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	return value, nil
}

func adminSetPingLossNotificationDefault(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var value notificationdefaults.PingLossNotificationDefaultConfig
	if err := req.BindParams(&value); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	if err := notificationdefaults.SetPingLossNotificationDefaultConfig(value); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
	}
	recordPingLossDefault(ctx, "audit.ping_loss_default")
	return value, nil
}

func adminGetLatencyAnomalyNotificationDefault(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	value, err := notificationdefaults.GetLatencyAnomalyNotificationDefaultConfig()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	return value, nil
}

func adminSetLatencyAnomalyNotificationDefault(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var value notificationdefaults.LatencyAnomalyNotificationDefaultConfig
	if err := req.BindParams(&value); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid request body: "+err.Error(), nil)
	}
	if err := notificationdefaults.SetLatencyAnomalyNotificationDefaultConfig(value); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, err.Error(), nil)
	}
	recordPingLossDefault(ctx, "audit.ping_latency_default")
	return value, nil
}
