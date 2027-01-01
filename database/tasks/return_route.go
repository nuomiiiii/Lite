package tasks

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nuomiiiii/lite/database/alertsilence"
	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/models"
	messageevent "github.com/nuomiiiii/lite/database/models/messageEvent"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
	"github.com/nuomiiiii/lite/utils"
	"github.com/nuomiiiii/lite/utils/messageSender"
	"gorm.io/gorm"
)

const returnRouteEventRetention = 90 * 24 * time.Hour

const errReturnRouteTaskSlotTaken = "该服务器已有相同的回程探测任务"

const (
	returnRouteLineCUGVIP       = "CUG VIP"
	returnRouteLineCUGOptimized = "CUG 优化"
	returnRouteLineCUGPending   = "CUG 待确认"
	returnRouteLineCN2Pending   = "CN2 待确认"
)

type ReturnRouteOverview struct {
	Tasks    []models.ReturnRouteTask   `json:"tasks"`
	Statuses []models.ReturnRouteStatus `json:"statuses"`
	Events   []models.ReturnRouteEvent  `json:"events"`
}

type ReturnRouteSummary struct {
	Tasks            int64 `json:"tasks"`
	Active           int64 `json:"active"`
	Healthy          int64 `json:"healthy"`
	Switched         int64 `json:"switched"`
	Abnormal         int64 `json:"abnormal"`
	SuspectedBlocked int64 `json:"suspected_blocked"`
	RecentEvents     int64 `json:"recent_events"`
}

type ReturnRouteTaskQuery struct {
	Page     int      `json:"page"`
	PageSize int      `json:"page_size"`
	TaskID   uint     `json:"task_id"`
	Keyword  string   `json:"keyword"`
	Carrier  string   `json:"carrier"`
	Carriers []string `json:"carriers"`
	State    string   `json:"state"`
	States   []string `json:"states"`
}

type ReturnRouteTaskPage struct {
	Tasks          []models.ReturnRouteTask      `json:"tasks"`
	Statuses       []models.ReturnRouteStatus    `json:"statuses"`
	Reachability   []ReturnRouteReachabilityView `json:"reachability"`
	ProbingTaskIDs []uint                        `json:"probing_task_ids"`
	Total          int64                         `json:"total"`
	Page           int                           `json:"page"`
	PageSize       int                           `json:"page_size"`
}

type ReturnRouteTaskBatchEdit struct {
	IDs                                []uint `json:"ids"`
	Carrier                            string `json:"carrier"`
	Region                             string `json:"region"`
	Target                             string `json:"target"`
	IPVersion                          int    `json:"ip_version"`
	ExpectedLine                       string `json:"expected_line"`
	Protocol                           string `json:"protocol"`
	Interval                           int    `json:"interval"`
	SwitchConfirm                      int    `json:"switch_confirm"`
	RecoveryConfirm                    int    `json:"recovery_confirm"`
	Cooldown                           int    `json:"cooldown"`
	Notify                             bool   `json:"notify"`
	NotifyRecovery                     bool   `json:"notify_recovery"`
	MainlandReachabilityEnabled        bool   `json:"mainland_reachability_enabled"`
	MainlandReachabilityNotify         bool   `json:"mainland_reachability_notify"`
	MainlandReachabilityRecoveryNotify bool   `json:"mainland_reachability_recovery_notify"`
	MainlandReachabilityPingTaskID     *uint  `json:"mainland_reachability_ping_task_id"`
	Enabled                            bool   `json:"enabled"`
}

type ReturnRouteEventQuery struct {
	Page          int        `json:"page"`
	PageSize      int        `json:"page_size"`
	Keyword       string     `json:"keyword"`
	Kind          string     `json:"kind"`
	Kinds         []string   `json:"kinds"`
	Carrier       string     `json:"carrier"`
	Carriers      []string   `json:"carriers"`
	Region        string     `json:"region"`
	Regions       []string   `json:"regions"`
	ExpectedLine  string     `json:"expected_line"`
	ExpectedLines []string   `json:"expected_lines"`
	ActualLine    string     `json:"actual_line"`
	ActualLines   []string   `json:"actual_lines"`
	Start         *time.Time `json:"start"`
	End           *time.Time `json:"end"`
}

type ReturnRouteEventItem struct {
	models.ReturnRouteEvent
	NodeName string `json:"node_name"`
}

type ReturnRouteEventPage struct {
	Events   []ReturnRouteEventItem `json:"events"`
	Total    int64                  `json:"total"`
	Page     int                    `json:"page"`
	PageSize int                    `json:"page_size"`
}

func normalizeReturnRouteTask(task *models.ReturnRouteTask) error {
	return normalizeReturnRouteTaskWithDB(dbcore.GetDBInstance(), task)
}

func normalizeReturnRouteTaskWithDB(db *gorm.DB, task *models.ReturnRouteTask) error {
	if err := normalizeReturnRouteTaskFields(task); err != nil {
		return err
	}
	if task.Client == "" {
		return fmt.Errorf("任务名称、客户端、探测目标和预期线路为必填项")
	}
	var count int64
	if err := db.Model(&models.Client{}).Where("uuid = ?", task.Client).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return fmt.Errorf("client not found")
	}
	return normalizeMainlandPingAssociation(db, task)
}

func normalizeReturnRouteTaskFields(task *models.ReturnRouteTask) error {
	task.Name = strings.TrimSpace(task.Name)
	task.Client = strings.TrimSpace(task.Client)
	task.Carrier = strings.ToLower(strings.TrimSpace(task.Carrier))
	task.Region = strings.TrimSpace(task.Region)
	task.Target = strings.TrimSpace(task.Target)
	task.ExpectedLine = normalizeReturnRouteLine(task.ExpectedLine)
	task.Protocol = strings.ToLower(strings.TrimSpace(task.Protocol))
	if task.Name == "" || task.Target == "" || task.ExpectedLine == "" {
		return fmt.Errorf("任务名称、探测目标和预期线路为必填项")
	}
	if task.Carrier != "mobile" && task.Carrier != "telecom" && task.Carrier != "unicom" {
		return fmt.Errorf("unsupported carrier %q", task.Carrier)
	}
	if task.IPVersion != 4 && task.IPVersion != 6 {
		return fmt.Errorf("ip_version must be 4 or 6")
	}
	if task.Protocol == "" {
		task.Protocol = "icmp"
	}
	if task.Protocol != "icmp" {
		return fmt.Errorf("snapshot currently supports the built-in ICMP route probe")
	}
	validLine := false
	for _, line := range returnRouteLines() {
		if task.ExpectedLine == line {
			validLine = true
			break
		}
	}
	if !validLine {
		return fmt.Errorf("unsupported expected_line %q", task.ExpectedLine)
	}
	if task.Interval < 60 || task.Interval > 86400 {
		return fmt.Errorf("interval must be between 60 and 86400 seconds")
	}
	if task.SwitchConfirm < 1 || task.SwitchConfirm > 20 || task.RecoveryConfirm < 1 || task.RecoveryConfirm > 20 {
		return fmt.Errorf("confirmation counts must be between 1 and 20")
	}
	if task.Cooldown < 0 || task.Cooldown > 604800 {
		return fmt.Errorf("cooldown must be between 0 and 604800 seconds")
	}
	return nil
}

func normalizeMainlandPingAssociation(db *gorm.DB, task *models.ReturnRouteTask) error {
	if task.MainlandReachabilityPingTaskID != nil && *task.MainlandReachabilityPingTaskID == 0 {
		task.MainlandReachabilityPingTaskID = nil
	}
	if task.MainlandReachabilityPingTaskID == nil {
		if task.MainlandReachabilityEnabled {
			return fmt.Errorf("开启疑似被墙判定时需选择辅助延迟监测任务")
		}
		return nil
	}
	var ping models.PingTask
	if err := db.Where("id = ?", *task.MainlandReachabilityPingTaskID).First(&ping).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return fmt.Errorf("辅助延迟监测任务不存在")
		}
		return err
	}
	if !ping.AppliesToClient(task.Client) {
		return fmt.Errorf("辅助延迟监测任务未分配给当前服务器")
	}
	return nil
}

func returnRouteLines() []string {
	return []string{"CMIN2", "CMI", "CMNET", "CN2 GIA", "CN2 GT", "163", returnRouteLineCUGVIP, returnRouteLineCUGOptimized, "9929", "4837"}
}

func normalizeReturnRouteLine(value string) string {
	line := strings.ToUpper(strings.TrimSpace(value))
	if line == "10099" {
		return returnRouteLineCUGVIP
	}
	return line
}

func AddReturnRouteTask(task *models.ReturnRouteTask) (uint, bool, error) {
	if err := normalizeReturnRouteTask(task); err != nil {
		return 0, false, err
	}
	db := dbcore.GetDBInstance()
	if err := ensureReturnRouteTaskSlotFree(db, *task, nil); err != nil {
		return 0, false, err
	}
	if err := db.Create(task).Error; err != nil {
		return 0, false, err
	}
	_ = evaluateMainlandReachability(dbcore.GetDBInstance(), task.Client, task.IPVersion, *task, time.Now().UTC())
	if err := ReloadReturnRouteSchedule(); err != nil {
		return task.Id, false, err
	}
	dispatched := task.Enabled && utils.DispatchReturnRouteTask(*task)
	return task.Id, dispatched, nil
}

func EditReturnRouteTask(task *models.ReturnRouteTask) error {
	if err := editReturnRouteTask(dbcore.GetDBInstance(), task); err != nil {
		return err
	}
	_ = ReloadReturnRouteSchedule()
	return nil
}

func editReturnRouteTask(db *gorm.DB, task *models.ReturnRouteTask) error {
	if task.Id == 0 {
		return fmt.Errorf("task id is required")
	}
	if err := normalizeReturnRouteTaskWithDB(db, task); err != nil {
		return err
	}
	if err := ensureReturnRouteTaskSlotFree(db, *task, []uint{task.Id}); err != nil {
		return err
	}
	var previous models.ReturnRouteTask
	if err := db.First(&previous, task.Id).Error; err != nil {
		return err
	}
	result := db.Model(&models.ReturnRouteTask{}).Where("id = ?", task.Id).Updates(returnRouteTaskColumnUpdates(*task))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	now := time.Now().UTC()
	_ = recomputeMainlandReachabilityKeys(db, mainlandKeysFromTasks([]models.ReturnRouteTask{previous, *task}), now)
	return nil
}

func returnRouteTaskColumnUpdates(task models.ReturnRouteTask) map[string]any {
	var pingID any
	if task.MainlandReachabilityPingTaskID != nil {
		pingID = *task.MainlandReachabilityPingTaskID
	}
	return map[string]any{
		"name": task.Name, "client": task.Client, "carrier": task.Carrier,
		"region": task.Region, "target": task.Target, "ip_version": task.IPVersion,
		"expected_line": task.ExpectedLine, "protocol": task.Protocol,
		"interval": task.Interval, "switch_confirm": task.SwitchConfirm,
		"recovery_confirm": task.RecoveryConfirm, "cooldown": task.Cooldown,
		"notify": task.Notify, "notify_recovery": task.NotifyRecovery, "enabled": task.Enabled,
		"mainland_reachability_enabled":         task.MainlandReachabilityEnabled,
		"mainland_reachability_notify":          task.MainlandReachabilityNotify,
		"mainland_reachability_recovery_notify": task.MainlandReachabilityRecoveryNotify,
		"mainland_reachability_ping_task_id":    pingID,
	}
}

func EditReturnRouteTasksBatch(params ReturnRouteTaskBatchEdit) error {
	if err := editReturnRouteTasksBatch(dbcore.GetDBInstance(), params); err != nil {
		return err
	}
	_ = ReloadReturnRouteSchedule()
	return nil
}

func editReturnRouteTasksBatch(db *gorm.DB, params ReturnRouteTaskBatchEdit) error {
	ids := uniqueReturnRouteTaskIDs(params.IDs)
	if len(ids) == 0 {
		return fmt.Errorf("task ids are required")
	}

	var existing []models.ReturnRouteTask
	if err := db.Where("id IN ?", ids).Order("id ASC").Find(&existing).Error; err != nil {
		return err
	}
	if len(existing) != len(ids) {
		return gorm.ErrRecordNotFound
	}

	for _, current := range existing {
		candidate := models.ReturnRouteTask{
			Id: current.Id, Name: current.Name, Client: current.Client,
			Carrier: params.Carrier, Region: params.Region, Target: params.Target,
			IPVersion: params.IPVersion, ExpectedLine: params.ExpectedLine,
			Protocol: params.Protocol, Interval: params.Interval,
			SwitchConfirm: params.SwitchConfirm, RecoveryConfirm: params.RecoveryConfirm,
			Cooldown: params.Cooldown, Notify: params.Notify,
			NotifyRecovery: params.NotifyRecovery, Enabled: params.Enabled,
			MainlandReachabilityEnabled:        params.MainlandReachabilityEnabled,
			MainlandReachabilityNotify:         params.MainlandReachabilityNotify,
			MainlandReachabilityRecoveryNotify: params.MainlandReachabilityRecoveryNotify,
			MainlandReachabilityPingTaskID:     params.MainlandReachabilityPingTaskID,
		}
		if err := normalizeReturnRouteTaskWithDB(db, &candidate); err != nil {
			return err
		}
		params.Carrier = candidate.Carrier
		params.Region = candidate.Region
		params.Target = candidate.Target
		params.ExpectedLine = candidate.ExpectedLine
		params.Protocol = candidate.Protocol
	}

	seenSlots := make(map[string]struct{}, len(existing))
	for _, current := range existing {
		candidate := models.ReturnRouteTask{
			Client:       current.Client,
			Carrier:      params.Carrier,
			Target:       params.Target,
			IPVersion:    params.IPVersion,
			ExpectedLine: params.ExpectedLine,
		}
		key := returnRouteTaskSlotKey(candidate)
		if _, ok := seenSlots[key]; ok {
			return fmt.Errorf("%s", errReturnRouteTaskSlotTaken)
		}
		seenSlots[key] = struct{}{}
		if err := ensureReturnRouteTaskSlotFree(db, candidate, ids); err != nil {
			return err
		}
	}

	var pingID any
	if params.MainlandReachabilityPingTaskID != nil {
		pingID = *params.MainlandReachabilityPingTaskID
	}
	updates := map[string]any{
		"carrier": params.Carrier, "region": params.Region, "target": params.Target,
		"ip_version": params.IPVersion, "expected_line": params.ExpectedLine,
		"protocol": params.Protocol, "interval": params.Interval,
		"switch_confirm": params.SwitchConfirm, "recovery_confirm": params.RecoveryConfirm,
		"cooldown": params.Cooldown, "notify": params.Notify,
		"notify_recovery": params.NotifyRecovery, "enabled": params.Enabled,
		"mainland_reachability_enabled":         params.MainlandReachabilityEnabled,
		"mainland_reachability_notify":          params.MainlandReachabilityNotify,
		"mainland_reachability_recovery_notify": params.MainlandReachabilityRecoveryNotify,
		"mainland_reachability_ping_task_id":    pingID,
	}
	if err := db.Model(&models.ReturnRouteTask{}).Where("id IN ?", ids).Updates(updates).Error; err != nil {
		return err
	}
	keys := mainlandKeysFromTasks(existing)
	if params.IPVersion == 4 || params.IPVersion == 6 {
		for _, task := range existing {
			keys = append(keys, [2]any{task.Client, params.IPVersion})
		}
	}
	return recomputeMainlandReachabilityKeys(db, keys, time.Now().UTC())
}

func returnRouteNormalizedIPVersion(ipVersion int) int {
	if ipVersion == 6 {
		return 6
	}
	return 4
}

func returnRouteTaskSlotKey(task models.ReturnRouteTask) string {
	return strings.ToLower(strings.TrimSpace(task.Client)) + "\x00" +
		strings.ToLower(strings.TrimSpace(task.Carrier)) + "\x00" +
		fmt.Sprintf("%d", returnRouteNormalizedIPVersion(task.IPVersion)) + "\x00" +
		normalizeReturnRouteLine(task.ExpectedLine) + "\x00" +
		strings.ToLower(strings.TrimSpace(task.Target))
}

func returnRouteTaskSlotTaken(db *gorm.DB, task models.ReturnRouteTask, exceptIDs []uint) (bool, error) {
	client := strings.ToLower(strings.TrimSpace(task.Client))
	carrier := strings.ToLower(strings.TrimSpace(task.Carrier))
	target := strings.ToLower(strings.TrimSpace(task.Target))
	line := normalizeReturnRouteLine(task.ExpectedLine)
	ipVersion := returnRouteNormalizedIPVersion(task.IPVersion)
	query := db.Model(&models.ReturnRouteTask{}).Where(
		"LOWER(client) = ? AND LOWER(carrier) = ? AND LOWER(target) = ? AND expected_line = ? AND (ip_version = ? OR (? = 4 AND (ip_version IS NULL OR ip_version NOT IN (4, 6))))",
		client,
		carrier,
		target,
		line,
		ipVersion,
		ipVersion,
	)
	exceptIDs = uniqueReturnRouteTaskIDs(exceptIDs)
	if len(exceptIDs) > 0 {
		query = query.Where("id NOT IN ?", exceptIDs)
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

func ensureReturnRouteTaskSlotFree(db *gorm.DB, task models.ReturnRouteTask, exceptIDs []uint) error {
	taken, err := returnRouteTaskSlotTaken(db, task, exceptIDs)
	if err != nil {
		return err
	}
	if taken {
		return fmt.Errorf("%s", errReturnRouteTaskSlotTaken)
	}
	return nil
}

func uniqueReturnRouteTaskIDs(ids []uint) []uint {
	seen := make(map[uint]struct{}, len(ids))
	result := make([]uint, 0, len(ids))
	for _, id := range ids {
		if id == 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		result = append(result, id)
	}
	return result
}

func DeleteReturnRouteTasks(ids []uint) error {
	if len(ids) == 0 {
		return fmt.Errorf("task id is required")
	}
	db := dbcore.GetDBInstance()
	var existing []models.ReturnRouteTask
	if err := db.Where("id IN ?", ids).Find(&existing).Error; err != nil {
		return err
	}
	keys := mainlandKeysFromTasks(existing)
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("task_id IN ?", ids).Delete(&models.ReturnRouteEvent{}).Error; err != nil {
			return err
		}
		if err := tx.Where("task_id IN ?", ids).Delete(&models.ReturnRouteStatus{}).Error; err != nil {
			return err
		}
		if err := tx.Where("task_id IN ?", ids).Delete(&models.ReturnRouteProbeSample{}).Error; err != nil {
			return err
		}
		result := tx.Where("id IN ?", ids).Delete(&models.ReturnRouteTask{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
	if err == nil {
		_ = recomputeMainlandReachabilityKeys(db, keys, time.Now().UTC())
		_ = ReloadReturnRouteSchedule()
	}
	return err
}

func GetReturnRouteOverview() (ReturnRouteOverview, error) {
	db := dbcore.GetReadDBInstance()
	result := ReturnRouteOverview{Tasks: []models.ReturnRouteTask{}, Statuses: []models.ReturnRouteStatus{}, Events: []models.ReturnRouteEvent{}}
	if err := db.Preload("ClientInfo").Order("id ASC").Find(&result.Tasks).Error; err != nil {
		return result, err
	}
	if err := db.Find(&result.Statuses).Error; err != nil {
		return result, err
	}
	if err := db.Order("occurred_at DESC").Limit(200).Find(&result.Events).Error; err != nil {
		return result, err
	}
	return result, nil
}

func GetReturnRouteSummary() (ReturnRouteSummary, error) {
	return getReturnRouteSummary(dbcore.GetReadDBInstance(), time.Now().UTC())
}

func getReturnRouteSummary(db *gorm.DB, now time.Time) (ReturnRouteSummary, error) {
	var result ReturnRouteSummary
	var counts struct {
		Tasks    int64
		Active   int64
		Healthy  int64
		Switched int64
		Abnormal int64
	}
	if err := db.Table("return_route_tasks AS t").
		Select(
			`COUNT(*) AS tasks,
			 COALESCE(SUM(CASE WHEN t.enabled = ? THEN 1 ELSE 0 END), 0) AS active,
			 COALESCE(SUM(CASE WHEN t.enabled = ? AND s.state = ? AND (s.last_error IS NULL OR s.last_error = ?) AND NOT (t.mainland_reachability_enabled = ? AND COALESCE(r.display, '') = ?) THEN 1 ELSE 0 END), 0) AS healthy,
			 COALESCE(SUM(CASE WHEN t.enabled = ? AND s.state = ? AND (s.last_error IS NULL OR s.last_error = ?) THEN 1 ELSE 0 END), 0) AS switched,
			 COALESCE(SUM(CASE WHEN t.enabled = ? AND (s.state = ? OR (s.last_error IS NOT NULL AND s.last_error <> ?)) THEN 1 ELSE 0 END), 0) AS abnormal`,
			true,
			true, "healthy", "", true, mainlandDisplaySuspectedBlocked,
			true, "switched", "",
			true, "unknown", "",
		).
		Joins("LEFT JOIN return_route_statuses AS s ON s.task_id = t.id").
		Joins("LEFT JOIN return_route_reachability_statuses AS r ON r.client = t.client AND r.ip_version = t.ip_version").
		Scan(&counts).Error; err != nil {
		return result, err
	}
	result.Tasks = counts.Tasks
	result.Active = counts.Active
	result.Healthy = counts.Healthy
	result.Switched = counts.Switched
	result.Abnormal = counts.Abnormal
	if err := db.Model(&models.ReturnRouteReachabilityStatus{}).
		Where("display = ?", mainlandDisplaySuspectedBlocked).
		Count(&result.SuspectedBlocked).Error; err != nil {
		return result, err
	}
	if err := db.Model(&models.ReturnRouteEvent{}).Where("occurred_at >= ?", now.Add(-24*time.Hour)).Count(&result.RecentEvents).Error; err != nil {
		return result, err
	}
	return result, nil
}

func QueryReturnRouteTasks(params ReturnRouteTaskQuery) (ReturnRouteTaskPage, error) {
	return queryReturnRouteTasks(dbcore.GetReadDBInstance(), params)
}

func queryReturnRouteTasks(db *gorm.DB, params ReturnRouteTaskQuery) (ReturnRouteTaskPage, error) {
	page, pageSize := normalizeReturnRoutePagination(params.Page, params.PageSize)
	query, err := filterReturnRouteTasks(db.Model(&models.ReturnRouteTask{}), params, db)
	result := ReturnRouteTaskPage{Tasks: []models.ReturnRouteTask{}, Statuses: []models.ReturnRouteStatus{}, Reachability: []ReturnRouteReachabilityView{}, ProbingTaskIDs: []uint{}, Page: page, PageSize: pageSize}
	if err != nil {
		return result, err
	}
	if err := query.Count(&result.Total).Error; err != nil {
		return result, err
	}
	if err := query.Preload("ClientInfo").Order("id ASC").Limit(pageSize).Offset((page - 1) * pageSize).Find(&result.Tasks).Error; err != nil {
		return result, err
	}
	if err := hideInvalidMainlandPingAssociations(db, result.Tasks); err != nil {
		return result, err
	}
	ids := make([]uint, 0, len(result.Tasks))
	for _, task := range result.Tasks {
		ids = append(ids, task.Id)
	}
	if len(ids) > 0 {
		if err := db.Where("task_id IN ?", ids).Find(&result.Statuses).Error; err != nil {
			return result, err
		}
		pageTasks := make(map[uint]bool, len(ids))
		for _, id := range ids {
			pageTasks[id] = true
		}
		for _, id := range utils.ProbingReturnRouteTaskIDs() {
			if pageTasks[id] {
				result.ProbingTaskIDs = append(result.ProbingTaskIDs, id)
			}
		}
	}
	views, err := reachabilityViewsForTasks(db, result.Tasks)
	if err != nil {
		return result, err
	}
	result.Reachability = views
	return result, nil
}

func filterReturnRouteTasks(query *gorm.DB, params ReturnRouteTaskQuery, db *gorm.DB) (*gorm.DB, error) {
	if params.TaskID > 0 {
		query = query.Where("id = ?", params.TaskID)
	}
	if keyword := strings.ToLower(strings.TrimSpace(params.Keyword)); keyword != "" {
		pattern := "%" + keyword + "%"
		clients := db.Model(&models.Client{}).Select("uuid").Where("LOWER(name) LIKE ?", pattern)
		query = query.Where("LOWER(name) LIKE ? OR LOWER(target) LIKE ? OR LOWER(region) LIKE ? OR LOWER(client) LIKE ? OR client IN (?)",
			pattern, pattern, pattern, pattern, clients)
	}
	carriers := normalizeReturnRouteQueryValues(params.Carrier, params.Carriers, normalizeLowerTrimmed)
	for _, carrier := range carriers {
		if carrier != "mobile" && carrier != "telecom" && carrier != "unicom" {
			return query, fmt.Errorf("unsupported carrier %q", carrier)
		}
	}
	if len(carriers) > 0 {
		query = query.Where("carrier IN ?", carriers)
	}

	states := normalizeReturnRouteQueryValues(params.State, params.States, normalizeLowerTrimmed)
	if len(states) == 0 {
		return query, nil
	}
	validStates := map[string]bool{
		"disabled":          true,
		"pending":           true,
		"probing":           true,
		"observing":         true,
		"healthy":           true,
		"switched":          true,
		"unknown":           true,
		"suspected_blocked": true,
		"single_carrier":    true,
		"insufficient":      true,
	}
	for _, state := range states {
		if !validStates[state] {
			return query, fmt.Errorf("unsupported state %q", state)
		}
	}

	clauses := make([]string, 0, len(states))
	args := make([]any, 0, len(states)*3)
	containsState := func(target string) bool {
		for _, state := range states {
			if state == target {
				return true
			}
		}
		return false
	}
	probingIDs := utils.ProbingReturnRouteTaskIDs()
	if containsState("disabled") {
		clauses = append(clauses, "(enabled = ?)")
		args = append(args, false)
	}
	if containsState("pending") {
		allStatuses := db.Model(&models.ReturnRouteStatus{}).Select("task_id")
		pendingStatuses := db.Model(&models.ReturnRouteStatus{}).Select("task_id").Where("state = ?", "pending")
		clause := "(enabled = ? AND (id NOT IN (?) OR id IN (?))"
		args = append(args, true, allStatuses, pendingStatuses)
		if len(probingIDs) > 0 {
			clause += " AND id NOT IN ?"
			args = append(args, probingIDs)
		}
		clauses = append(clauses, clause+")")
	}
	if containsState("probing") {
		if len(probingIDs) == 0 {
			clauses = append(clauses, "(1 = 0)")
		} else {
			clauses = append(clauses, "(enabled = ? AND id IN ?)")
			args = append(args, true, probingIDs)
		}
	}
	statusStates := make([]string, 0, len(states))
	for _, state := range states {
		if state == "observing" || state == "healthy" || state == "switched" || state == "unknown" {
			statusStates = append(statusStates, state)
		}
	}
	if len(statusStates) > 0 {
		statuses := db.Model(&models.ReturnRouteStatus{}).Select("task_id").Where("state IN ?", statusStates)
		clause := "(enabled = ? AND id IN (?)"
		args = append(args, true, statuses)
		if len(probingIDs) > 0 {
			clause += " AND id NOT IN ?"
			args = append(args, probingIDs)
		}
		clauses = append(clauses, clause+")")
	}
	if containsState("suspected_blocked") {
		clauses = append(clauses, "(enabled = ? AND id IN (?))")
		args = append(args, true, returnRouteReachabilityTaskIDs(db, []string{mainlandDisplaySuspectedBlocked}))
	}
	if containsState("single_carrier") {
		clauses = append(clauses, "(enabled = ? AND id IN (?))")
		args = append(args, true, returnRouteReachabilityTaskIDs(db, []string{mainlandDisplaySingleCarrier}))
	}
	if containsState("insufficient") {
		clauses = append(clauses, "(enabled = ? AND id IN (?))")
		args = append(args, true, returnRouteReachabilityTaskIDs(db, []string{mainlandDisplayInsufficient}))
	}
	query = query.Where(strings.Join(clauses, " OR "), args...)
	return query, nil
}

func QueryReturnRouteEvents(params ReturnRouteEventQuery) (ReturnRouteEventPage, error) {
	return queryReturnRouteEvents(dbcore.GetReadDBInstance(), params)
}

func queryReturnRouteEvents(db *gorm.DB, params ReturnRouteEventQuery) (ReturnRouteEventPage, error) {
	page, pageSize := normalizeReturnRoutePagination(params.Page, params.PageSize)
	result := ReturnRouteEventPage{Events: []ReturnRouteEventItem{}, Page: page, PageSize: pageSize}
	query, err := filterReturnRouteEvents(db.Model(&models.ReturnRouteEvent{}), params, db)
	if err != nil {
		return result, err
	}
	if err := query.Count(&result.Total).Error; err != nil {
		return result, err
	}
	var events []models.ReturnRouteEvent
	if err := query.Order("occurred_at DESC, id DESC").Limit(pageSize).Offset((page - 1) * pageSize).Find(&events).Error; err != nil {
		return result, err
	}

	taskIDs := make([]uint, 0, len(events))
	seenTasks := map[uint]bool{}
	for _, event := range events {
		if !seenTasks[event.TaskId] {
			taskIDs = append(taskIDs, event.TaskId)
			seenTasks[event.TaskId] = true
		}
	}
	var tasks []models.ReturnRouteTask
	if len(taskIDs) > 0 {
		if err := db.Preload("ClientInfo").Where("id IN ?", taskIDs).Find(&tasks).Error; err != nil {
			return result, err
		}
	}
	taskByID := make(map[uint]models.ReturnRouteTask, len(tasks))
	for _, task := range tasks {
		taskByID[task.Id] = task
	}
	for _, event := range events {
		task := taskByID[event.TaskId]
		if event.TaskName == "" {
			event.TaskName = task.Name
		}
		if event.Carrier == "" {
			event.Carrier = task.Carrier
		}
		if event.Region == "" {
			event.Region = task.Region
		}
		if event.Target == "" {
			event.Target = task.Target
		}
		if event.IPVersion == 0 {
			event.IPVersion = task.IPVersion
		}
		if event.ExpectedLine == "" {
			event.ExpectedLine = task.ExpectedLine
		}
		result.Events = append(result.Events, ReturnRouteEventItem{ReturnRouteEvent: event, NodeName: task.ClientInfo.Name})
	}
	return result, nil
}

func filterReturnRouteEvents(query *gorm.DB, params ReturnRouteEventQuery, db *gorm.DB) (*gorm.DB, error) {
	if params.Start != nil {
		query = query.Where("occurred_at >= ?", params.Start.UTC())
	}
	if params.End != nil {
		query = query.Where("occurred_at < ?", params.End.UTC())
	}
	if params.Start != nil && params.End != nil && !params.End.After(*params.Start) {
		return query, fmt.Errorf("end must be after start")
	}
	kinds := normalizeReturnRouteQueryValues(params.Kind, params.Kinds, normalizeLowerTrimmed)
	for _, kind := range kinds {
		if kind != "switch" && kind != "recovery" && kind != mainlandEventBlocked && kind != mainlandEventRepeat && kind != mainlandEventRecovery {
			return query, fmt.Errorf("unsupported event kind %q", kind)
		}
	}
	if len(kinds) > 0 {
		query = query.Where("kind IN ?", kinds)
	}
	actualLines := normalizeReturnRouteQueryValues(params.ActualLine, params.ActualLines, normalizeReturnRouteLine)
	for _, line := range actualLines {
		if !isReturnRouteLine(line) {
			return query, fmt.Errorf("unsupported actual_line %q", line)
		}
	}
	if len(actualLines) > 0 {
		query = query.Where("to_line IN ?", actualLines)
	}

	if keyword := strings.ToLower(strings.TrimSpace(params.Keyword)); keyword != "" {
		pattern := "%" + keyword + "%"
		clients := db.Model(&models.Client{}).Select("uuid").Where("LOWER(name) LIKE ?", pattern)
		tasks := db.Model(&models.ReturnRouteTask{}).Select("id").Where(
			"LOWER(name) LIKE ? OR LOWER(target) LIKE ? OR LOWER(client) LIKE ? OR client IN (?)", pattern, pattern, pattern, clients,
		)
		query = query.Where("LOWER(task_name) LIKE ? OR LOWER(target) LIKE ? OR LOWER(asn_path) LIKE ? OR LOWER(route_path) LIKE ? OR task_id IN (?)",
			pattern, pattern, pattern, pattern, tasks)
	}
	carriers := normalizeReturnRouteQueryValues(params.Carrier, params.Carriers, normalizeLowerTrimmed)
	for _, carrier := range carriers {
		if carrier != "mobile" && carrier != "telecom" && carrier != "unicom" {
			return query, fmt.Errorf("unsupported carrier %q", carrier)
		}
	}
	if len(carriers) > 0 {
		tasks := db.Model(&models.ReturnRouteTask{}).Select("id").Where("carrier IN ?", carriers)
		query = query.Where("(carrier IN ? OR ((carrier = '' OR carrier IS NULL) AND task_id IN (?)))", carriers, tasks)
	}
	regions := normalizeReturnRouteQueryValues(params.Region, params.Regions, strings.TrimSpace)
	if len(regions) > 0 {
		tasks := db.Model(&models.ReturnRouteTask{}).Select("id").Where("region IN ?", regions)
		query = query.Where("(region IN ? OR ((region = '' OR region IS NULL) AND task_id IN (?)))", regions, tasks)
	}
	expectedLines := normalizeReturnRouteQueryValues(params.ExpectedLine, params.ExpectedLines, normalizeReturnRouteLine)
	for _, line := range expectedLines {
		if !isReturnRouteLine(line) {
			return query, fmt.Errorf("unsupported expected_line %q", line)
		}
	}
	if len(expectedLines) > 0 {
		tasks := db.Model(&models.ReturnRouteTask{}).Select("id").Where("expected_line IN ?", expectedLines)
		query = query.Where("(expected_line IN ? OR ((expected_line = '' OR expected_line IS NULL) AND task_id IN (?)))", expectedLines, tasks)
	}
	return query, nil
}

func normalizeLowerTrimmed(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func normalizeReturnRouteQueryValues(single string, multiple []string, normalize func(string) string) []string {
	values := make([]string, 0, len(multiple)+1)
	seen := make(map[string]bool, len(multiple)+1)
	for _, raw := range append([]string{single}, multiple...) {
		value := normalize(raw)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		values = append(values, value)
	}
	return values
}

func normalizeReturnRoutePagination(page, pageSize int) (int, int) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	return page, pageSize
}

func isReturnRouteLine(value string) bool {
	value = normalizeReturnRouteLine(value)
	for _, line := range returnRouteLines() {
		if value == line {
			return true
		}
	}
	return false
}

func GetEnabledReturnRouteTasks() ([]models.ReturnRouteTask, error) {
	var list []models.ReturnRouteTask
	err := dbcore.GetReadDBInstance().Where("enabled = ?", true).Find(&list).Error
	return list, err
}

func SaveReturnRouteResult(client string, result v2.RouteResultParams) error {
	db := dbcore.GetDBInstance()
	var task models.ReturnRouteTask
	if err := db.Preload("ClientInfo").First(&task, result.TaskID).Error; err != nil {
		return err
	}
	if !task.Enabled || task.Client != client {
		return fmt.Errorf("return route task is not assigned to this client")
	}
	defer utils.FinishReturnRouteProbe(task.Id)
	now := result.FinishedAt.UTC()
	if now.IsZero() || now.After(time.Now().UTC().Add(time.Minute)) {
		now = time.Now().UTC()
	}
	const maxReturnRouteHops = 64
	const maxReturnRouteErrorBytes = 1024
	if len(result.Hops) > maxReturnRouteHops {
		result.Hops = result.Hops[:maxReturnRouteHops]
	}
	routePath := make(models.StringArray, 0, len(result.Hops))
	publicIPs := make([]string, 0, len(result.Hops))
	for _, hop := range result.Hops {
		ip := strings.TrimSpace(hop.IP)
		if hop.Timeout || ip == "" || len(ip) > 64 || net.ParseIP(ip) == nil {
			routePath = append(routePath, fmt.Sprintf("%d *", hop.TTL))
			continue
		}
		routePath = append(routePath, fmt.Sprintf("%d %s %.1fms", hop.TTL, ip, hop.LatencyMS))
		if isPublicReturnRouteIP(ip) {
			publicIPs = append(publicIPs, ip)
		}
	}
	rules := currentReturnRouteRules()
	asns := lookupASNsWithRules(publicIPs, rules)
	asnPath := make(models.StringArray, 0, len(publicIPs))
	seen := map[int]bool{}
	for _, ip := range publicIPs {
		asn := asns[ip]
		if asn > 0 && !seen[asn] {
			asnPath = append(asnPath, fmt.Sprintf("AS%d", asn))
			seen[asn] = true
		}
	}
	hops := make([]returnRouteSignature, 0, len(result.Hops))
	for _, hop := range result.Hops {
		ip := strings.TrimSpace(hop.IP)
		if hop.Timeout || ip == "" || len(ip) > 64 || net.ParseIP(ip) == nil {
			hops = append(hops, returnRouteSignature{hidden: true})
			continue
		}
		if isPublicReturnRouteIP(ip) {
			hops = append(hops, returnRouteSignature{ip: ip, asn: asns[ip]})
		}
	}
	line, confidence := classifyReturnRouteSignaturesWithRules(hops, rules)
	agentError := truncateUTF8Bytes(strings.TrimSpace(result.Error), maxReturnRouteErrorBytes)
	probeError := agentError
	if probeError == "" && len(publicIPs) == 0 {
		probeError = "no route hops were returned"
	}
	if probeError == "" && line == "UNKNOWN" {
		probeError = "route collected, but no carrier ASN was identified"
	}
	resolvedTarget, targetReached := inferReturnRouteTargetReached(task, result)
	pathHops := buildMainlandPathHops(result.Hops, asns)

	var event *models.ReturnRouteEvent
	var statusSnapshot models.ReturnRouteStatus
	err := db.Transaction(func(tx *gorm.DB) error {
		var status models.ReturnRouteStatus
		find := tx.First(&status, "task_id = ?", task.Id)
		if find.Error != nil && find.Error != gorm.ErrRecordNotFound {
			return find.Error
		}
		status.TaskId = task.Id
		status.LastCheckedAt = &now
		status.RoutePath = routePath
		status.ASNPath = asnPath
		status.Confidence = confidence
		status.LastError = probeError
		if probeError == "" && line != "UNKNOWN" {
			event = applyReturnRouteObservation(&status, task, line, now)
		} else if status.CurrentLine == "" {
			status.State = "unknown"
		}
		if find.Error == gorm.ErrRecordNotFound {
			if err := tx.Create(&status).Error; err != nil {
				return err
			}
		} else if err := tx.Save(&status).Error; err != nil {
			return err
		}
		if event != nil {
			if err := tx.Create(event).Error; err != nil {
				return err
			}
		}
		statusSnapshot = status
		if task.MainlandReachabilityEnabled {
			class := classifyMainlandReachability(agentError, pathHops, line, task.ExpectedLine, status, targetReached, resolvedTarget)
			if class.LineState != mainlandLineStateSwitching {
				updateMainlandBaseline(&status, class, status.CurrentLine, now)
				if status.BaselineReady && status.BaselineLine == strings.TrimSpace(status.CurrentLine) {
					if class.LineState == mainlandLineStateRebasing {
						class.LineState = mainlandLineStateStable
					}
					if class.TargetReached || (class.Comparable && class.TerminalAnchor != "" && status.BaselineTerminalAnchor == class.TerminalAnchor) {
						class.Outcome = mainlandOutcomeReachable
					}
				}
				class.BaselineVersion = status.BaselineVersion
				if err := tx.Save(&status).Error; err != nil {
					return err
				}
				statusSnapshot = status
			}
			if err := writeMainlandProbeSample(tx, task, class, now); err != nil {
				return err
			}
		}
		return tx.Where("occurred_at < ?", now.Add(-returnRouteEventRetention)).Delete(&models.ReturnRouteEvent{}).Error
	})
	if err != nil {
		return err
	}
	if task.MainlandReachabilityEnabled {
		_ = evaluateMainlandReachability(db, task.Client, task.IPVersion, task, now)
	}
	if event != nil {
		if shouldSendReturnRouteEventNotification(task, *event) {
			go sendReturnRouteNotification(task, *event, false)
		}
	} else if shouldSendReturnRouteRepeatNotificationAfterObservation(task, statusSnapshot, line, now) {
		if reminder := buildReturnRouteRepeatNotification(task, statusSnapshot, now); reminder != nil {
			go sendReturnRouteNotification(task, *reminder, true)
		}
	}
	return nil
}

func shouldSendReturnRouteEventNotification(task models.ReturnRouteTask, event models.ReturnRouteEvent) bool {
	switch event.Kind {
	case "switch":
		return task.Notify
	case "recovery":
		return task.NotifyRecovery
	default:
		return false
	}
}

func returnRouteSilenceBlocksSend(silenced, repeated bool, kind string) bool {
	if !silenced {
		return false
	}
	return repeated || kind != "recovery"
}

func shouldSendReturnRouteRepeatNotification(task models.ReturnRouteTask, status models.ReturnRouteStatus, now time.Time) bool {
	if !task.Notify || status.State != "switched" || strings.TrimSpace(status.CurrentLine) == "" {
		return false
	}
	return returnRouteRepeatNotificationDue(status.LastNotifiedAt, task.Cooldown, now)
}

func shouldSendReturnRouteRepeatNotificationAfterObservation(task models.ReturnRouteTask, status models.ReturnRouteStatus, line string, now time.Time) bool {
	return !isPendingReturnRouteLine(line) && shouldSendReturnRouteRepeatNotification(task, status, now)
}

func returnRouteRepeatNotificationDue(lastNotifiedAt *time.Time, cooldown int, now time.Time) bool {
	return lastNotifiedAt == nil || cooldown <= 0 || !now.Before(lastNotifiedAt.Add(time.Duration(cooldown)*time.Second))
}

func advanceReturnRouteState(status *models.ReturnRouteStatus, task models.ReturnRouteTask, line string, now time.Time) *models.ReturnRouteEvent {
	expected := normalizeReturnRouteLine(task.ExpectedLine)
	if status.CurrentLine == "" && line == expected {
		status.CurrentLine, status.State = line, "healthy"
		status.CandidateLine, status.CandidateCount = "", 0
		status.LastChangedAt = &now
		return nil
	}
	targetState := "switched"
	required := task.SwitchConfirm
	kind := "switch"
	from := status.CurrentLine
	if from == "" {
		from = expected
	}
	if line == expected {
		targetState = "healthy"
		required = task.RecoveryConfirm
		kind = "recovery"
		if status.State != "switched" {
			status.CurrentLine, status.State = line, "healthy"
			status.CandidateLine, status.CandidateCount = "", 0
			return nil
		}
	} else if status.State == "switched" && line == status.CurrentLine {
		status.CandidateLine, status.CandidateCount = "", 0
		return nil
	}
	if status.CandidateLine == line {
		status.CandidateCount++
	} else {
		status.CandidateLine, status.CandidateCount = line, 1
	}
	if status.CandidateCount < required {
		if status.CurrentLine == "" {
			status.State = "observing"
		}
		return nil
	}
	status.CurrentLine, status.State = line, targetState
	status.CandidateLine, status.CandidateCount = "", 0
	status.LastChangedAt = &now
	return &models.ReturnRouteEvent{
		TaskId: task.Id, Client: task.Client, TaskName: task.Name, Carrier: task.Carrier,
		Region: task.Region, Target: task.Target, IPVersion: task.IPVersion, ExpectedLine: expected,
		Kind: kind, FromLine: from, ToLine: line, Confidence: status.Confidence,
		ASNPath: append(models.StringArray{}, status.ASNPath...), RoutePath: append(models.StringArray{}, status.RoutePath...), OccurredAt: now,
	}
}

func applyReturnRouteObservation(status *models.ReturnRouteStatus, task models.ReturnRouteTask, line string, now time.Time) *models.ReturnRouteEvent {
	if !isPendingReturnRouteLine(line) {
		return advanceReturnRouteState(status, task, line, now)
	}
	status.CandidateLine = line
	status.CandidateCount = 0
	if status.CurrentLine == "" {
		status.State = "unknown"
	}
	return nil
}

func buildReturnRouteRepeatNotification(task models.ReturnRouteTask, status models.ReturnRouteStatus, now time.Time) *models.ReturnRouteEvent {
	if status.State != "switched" || strings.TrimSpace(status.CurrentLine) == "" {
		return nil
	}
	return &models.ReturnRouteEvent{
		TaskId: task.Id, Client: task.Client, TaskName: task.Name, Carrier: task.Carrier,
		Region: task.Region, Target: task.Target, IPVersion: task.IPVersion,
		ExpectedLine: normalizeReturnRouteLine(task.ExpectedLine), Kind: "switch",
		FromLine: normalizeReturnRouteLine(task.ExpectedLine), ToLine: status.CurrentLine,
		Confidence: status.Confidence, ASNPath: append(models.StringArray{}, status.ASNPath...),
		RoutePath: append(models.StringArray{}, status.RoutePath...), OccurredAt: now,
	}
}

func sendReturnRouteNotification(task models.ReturnRouteTask, event models.ReturnRouteEvent, repeated bool) {
	db := dbcore.GetDBInstance()
	var currentTask models.ReturnRouteTask
	if err := db.Select("notify", "notify_recovery", "cooldown").First(&currentTask, task.Id).Error; err != nil {
		return
	}
	if repeated {
		if !currentTask.Notify {
			return
		}
	} else if !shouldSendReturnRouteEventNotification(currentTask, event) {
		return
	}
	now := time.Now().UTC()
	silenced := alertsilence.IsSilencedWithDB(db, alertsilence.KindReturnRoute, strconv.FormatUint(uint64(task.Id), 10), now)
	if returnRouteSilenceBlocksSend(silenced, repeated, event.Kind) {
		return
	}
	if repeated {
		var status models.ReturnRouteStatus
		if err := db.First(&status, "task_id = ?", task.Id).Error; err != nil || !returnRouteRepeatNotificationDue(status.LastNotifiedAt, currentTask.Cooldown, now) {
			return
		}
	}
	title := "回程线路已切换"
	if repeated {
		title = "回程线路仍处于切线状态"
	} else if event.Kind == "recovery" {
		title = "回程线路已恢复"
	}
	client := task.ClientInfo
	if client.UUID == "" {
		client.UUID = task.Client
	}
	message := formatReturnRouteNotification(task, event)
	if err := messageSender.SendEvent(models.EventMessage{Kind: messageSender.KindReturnRoute, Event: messageevent.ReturnRoute, Clients: []models.Client{client}, Time: event.OccurredAt, Message: title + "\n" + message}); err == nil {
		_ = db.Model(&models.ReturnRouteStatus{}).Where("task_id = ?", task.Id).Update("last_notified_at", now).Error
	}
}

func formatReturnRouteNotification(task models.ReturnRouteTask, event models.ReturnRouteEvent) string {
	carrier := returnRouteCarrierName(task.Carrier)
	expectedLine := strings.TrimSpace(event.ExpectedLine)
	if expectedLine == "" {
		expectedLine = strings.TrimSpace(task.ExpectedLine)
	}
	return fmt.Sprintf("任务：%s\n运营商/地区：%s / %s\n探测目标：%s\n预期线路：%s\n线路变化：%s -> %s\n识别置信度：%.0f%%\n关键 ASN：%s",
		task.Name, carrier, task.Region, task.Target, expectedLine, event.FromLine, event.ToLine, event.Confidence*100, strings.Join(event.ASNPath, " -> "))
}

func returnRouteCarrierName(carrier string) string {
	switch strings.ToLower(strings.TrimSpace(carrier)) {
	case "mobile":
		return "中国移动"
	case "telecom":
		return "中国电信"
	case "unicom":
		return "中国联通"
	default:
		return carrier
	}
}

type returnRouteSignature struct {
	ip     string
	asn    int
	hidden bool
}

func classifyReturnRouteSignaturesWithRules(hops []returnRouteSignature, rules *compiledReturnRouteRules) (string, float64) {
	hops, hiddenHops := prepareReturnRouteSignatures(hops)
	hasCUGAccess := hasUnicomReturnRouteGroup(hops, rules, "unicom_10099")
	has9929 := hasUnicomReturnRouteGroup(hops, rules, "unicom_9929")
	has4837 := hasUnicomReturnRouteGroup(hops, rules, "unicom_4837")

	// Prefer the first premium ingress visible in the ordered path. The target
	// carrier's ordinary backbone usually appears later and must not mask an
	// injected route through another carrier.
	for _, hop := range hops {
		switch unicomReturnRouteGroup(hop, rules) {
		case "unicom_10099":
			if has9929 {
				return returnRouteLineCUGVIP, lowerReturnRouteConfidence(
					rules.document.Confidence["unicom_10099"],
					rules.document.Confidence["unicom_9929"],
				)
			}
			if has4837 {
				return returnRouteLineCUGOptimized, lowerReturnRouteConfidence(
					rules.document.Confidence["unicom_10099"],
					rules.document.Confidence["unicom_4837"],
				)
			}
			return returnRouteLineCUGPending, pendingReturnRouteConfidence(hiddenHops)
		case "unicom_9929":
			if hasCUGAccess {
				return returnRouteLineCUGVIP, lowerReturnRouteConfidence(
					rules.document.Confidence["unicom_10099"],
					rules.document.Confidence["unicom_9929"],
				)
			}
			return "9929", rules.document.Confidence["unicom_9929"]
		}
		switch {
		case rules.hasSignature("cmin2", hop):
			return "CMIN2", rules.document.Confidence["cmin2"]
		case rules.hasSignature("cmi", hop):
			return "CMI", rules.document.Confidence["cmi"]
		}
	}
	if line, confidence, ok := classifyCN2ReturnRoute(hops, hiddenHops, rules); ok {
		return line, confidence
	}

	for _, hop := range hops {
		switch {
		case rules.hasSignature("telecom_163", hop):
			return "163", rules.document.Confidence["telecom_163"]
		case unicomReturnRouteGroup(hop, rules) == "unicom_4837":
			return "4837", rules.document.Confidence["unicom_4837"]
		case rules.hasSignature("cmnet", hop):
			return "CMNET", rules.document.Confidence["cmnet"]
		}
		if rules.hasPrefix("telecom_163", hop.ip) {
			return "163", rules.document.Confidence["telecom_163_prefix"]
		}
	}
	return "UNKNOWN", 0
}

func prepareReturnRouteSignatures(hops []returnRouteSignature) ([]returnRouteSignature, int) {
	prepared := make([]returnRouteSignature, 0, len(hops))
	hidden := 0
	for _, hop := range hops {
		hop.ip = strings.TrimSpace(hop.ip)
		if hop.hidden || hop.ip == "*" {
			hidden++
			continue
		}
		if hop.ip != "" && !isPublicReturnRouteIP(hop.ip) {
			continue
		}
		if hop.ip == "" && hop.asn <= 0 {
			continue
		}
		prepared = append(prepared, hop)
	}
	return prepared, hidden
}

func isPublicReturnRouteIP(value string) bool {
	ip := net.ParseIP(strings.TrimSpace(value))
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	if v4 := ip.To4(); v4 != nil && v4[0] == 100 && v4[1]&0xc0 == 0x40 {
		return false
	}
	return true
}

func classifyCN2ReturnRoute(hops []returnRouteSignature, hiddenHops int, rules *compiledReturnRouteRules) (string, float64, bool) {
	pendingConfidence := pendingReturnRouteConfidence(hiddenHops)

	firstCN2 := -1
	for index, hop := range hops {
		if rules.hasSignature("cn2_backbone", hop) {
			firstCN2 = index
			break
		}
	}
	if firstCN2 < 0 {
		if hiddenHops > 0 && hasAmbiguousCN2ForeignHandoff(hops, rules) {
			return returnRouteLineCN2Pending, pendingConfidence, true
		}
		return "", 0, false
	}

	for index := 0; index < firstCN2; index++ {
		if rules.hasSignature("cn2_global", hops[index]) {
			return "CN2 GIA", rules.document.Confidence["cn2_gia"], true
		}
	}
	cn2Count := 0
	firstTelecomAfterCN2 := -1
	first163BackboneAfterCN2 := -1
	telecom163BackboneCount := 0
	telecom163BackboneTransitCount := 0
	for index := firstCN2; index < len(hops); index++ {
		hop := hops[index]
		if rules.hasSignature("cn2_backbone", hop) {
			cn2Count++
		}
		if index > firstCN2 && rules.hasSignature("telecom_163", hop) {
			if firstTelecomAfterCN2 < 0 {
				firstTelecomAfterCN2 = index
			}
			if isTelecom163BackboneCandidate(hop, rules) {
				if first163BackboneAfterCN2 < 0 {
					first163BackboneAfterCN2 = index
				}
				telecom163BackboneCount++
				if index < len(hops)-1 {
					telecom163BackboneTransitCount++
				}
			}
		}
	}

	if telecom163BackboneTransitCount >= 2 && !hasCN2BackboneAfter(hops, first163BackboneAfterCN2, rules) {
		return "CN2 GT", rules.document.Confidence["cn2_gt_strong"], true
	}
	if firstTelecomAfterCN2 >= 0 {
		// Sustained CN2 followed only by Telecom access addresses is local
		// delivery when no 202.97 backbone candidate is visible. AS4134 alone is
		// not enough to turn provincial access hops into domestic 163 transit.
		if cn2Count >= 2 && telecom163BackboneCount == 0 {
			if firstTelecomAfterCN2 == len(hops)-1 ||
				allTelecomHopsFrom(hops, firstTelecomAfterCN2, rules) {
				return "CN2 GIA", rules.document.Confidence["cn2_gia"], true
			}
		}
		return returnRouteLineCN2Pending, pendingConfidence, true
	}
	if cn2Count >= 2 {
		return "CN2 GIA", rules.document.Confidence["cn2_gia"], true
	}
	return returnRouteLineCN2Pending, pendingConfidence, true
}

func pendingReturnRouteConfidence(hiddenHops int) float64 {
	if hiddenHops >= 3 {
		return 0.4
	}
	return 0.5
}

func isPendingReturnRouteLine(line string) bool {
	return line == returnRouteLineCN2Pending || line == returnRouteLineCUGPending
}

func isTelecom163BackboneCandidate(hop returnRouteSignature, rules *compiledReturnRouteRules) bool {
	ip := net.ParseIP(strings.TrimSpace(hop.ip)).To4()
	if ip == nil || ip[0] != 202 || ip[1] != 97 {
		return false
	}
	for _, group := range requiredReturnRouteASNGroups {
		if rules.hasPrefix(group, hop.ip) {
			return group == "telecom_163"
		}
	}
	return rules.hasASN("telecom_163", hop.asn)
}

func allTelecomHopsFrom(hops []returnRouteSignature, index int, rules *compiledReturnRouteRules) bool {
	if index < 0 || index >= len(hops) {
		return false
	}
	for i := index; i < len(hops); i++ {
		if !rules.hasSignature("telecom_163", hops[i]) {
			return false
		}
	}
	return true
}

func hasAmbiguousCN2ForeignHandoff(hops []returnRouteSignature, rules *compiledReturnRouteRules) bool {
	hasHandoff := false
	for index, hop := range hops {
		ip := net.ParseIP(strings.TrimSpace(hop.ip)).To4()
		if ip != nil && ip[0] == 218 && ip[1] == 30 && ip[2] == 48 && index < len(hops)-1 {
			hasHandoff = true
		}
		if isTelecom163BackboneCandidate(hop, rules) {
			return false
		}
	}
	return hasHandoff
}

func hasUnicomReturnRouteGroup(hops []returnRouteSignature, rules *compiledReturnRouteRules, group string) bool {
	for _, hop := range hops {
		if unicomReturnRouteGroup(hop, rules) == group {
			return true
		}
	}
	return false
}

func unicomReturnRouteGroup(hop returnRouteSignature, rules *compiledReturnRouteRules) string {
	groups := [...]string{"unicom_10099", "unicom_9929", "unicom_4837"}
	// A maintained CIDR is more reliable than a conflicting external ASN answer.
	for _, group := range groups {
		if rules.hasPrefix(group, hop.ip) {
			return group
		}
	}
	for _, group := range groups {
		if rules.hasASN(group, hop.asn) {
			return group
		}
	}
	return ""
}

func lowerReturnRouteConfidence(left, right float64) float64 {
	if left < right {
		return left
	}
	return right
}

func hasCN2BackboneAfter(hops []returnRouteSignature, index int, rules *compiledReturnRouteRules) bool {
	for i := index + 1; i < len(hops); i++ {
		if rules.hasSignature("cn2_backbone", hops[i]) {
			return true
		}
	}
	return false
}

func ReloadReturnRouteSchedule() error {
	list, err := GetEnabledReturnRouteTasks()
	if err != nil {
		return err
	}
	return utils.ReloadReturnRouteSchedule(list)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := 0
	for end < len(s) {
		_, size := utf8.DecodeRuneInString(s[end:])
		if end+size > maxBytes {
			break
		}
		end += size
	}
	return s[:end]
}
