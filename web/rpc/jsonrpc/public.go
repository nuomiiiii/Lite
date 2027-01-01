package jsonrpc

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/nuomiiiii/lite/database"
	"github.com/nuomiiiii/lite/database/clients"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/database/records"
	"github.com/nuomiiiii/lite/database/tasks"
	"github.com/nuomiiiii/lite/database/trafficledger"
	"github.com/nuomiiiii/lite/pkg/rpc"
	"github.com/nuomiiiii/lite/pkg/selfupdate"
	"github.com/nuomiiiii/lite/utils"
	agent_runtime "github.com/nuomiiiii/lite/web/agent"
)

// public.go
// 公开（guest 可访问）的只读 RPC2 方法。命名空间 public:* 对 guest 开放。
// 这些方法保持与原 REST 接口完全一致的响应形状。

func init() {
	rpc.Allow("public:*", rpc.RoleGuest)
	regPublic("getMe", publicGetMe, "Get current user info (guest-aware)")
	regPublic("getNodesInformation", publicGetNodesInformation, "List visible nodes (basic info)")
	regPublic("getPublicSettings", publicGetPublicSettings, "Get public site settings")
	regPublic("getVersion", publicGetVersion, "Get server version")
	regPublic("getClientRecentRecords", publicGetClientRecentRecords, "Get a client's recent records")
	regPublic("getRecordsByUUID", publicGetRecordsByUUID, "Get load records for a client")
	regPublic("getPingRecords", publicGetPingRecords, "Get ping records")
	regPublic("getPublicPingTasks", publicGetPublicPingTasks, "List public ping tasks")
	regPublic("getPublicReturnRoutes", publicGetPublicReturnRoutes, "List public return-route lines")
}

func regPublic(name string, h rpc.Handler, summary string) {
	RegisterWithGroupAndMeta(name, "public", h, &rpc.MethodMeta{Name: "public:" + name, Summary: summary})
}

// isLoginFromCtx 依据 meta 判断是否为已登录管理员。
func isLoginFromCtx(ctx context.Context) bool {
	if meta := rpc.MetaFromContext(ctx); meta != nil {
		return meta.Principal != nil && meta.Principal.HasRole(rpc.RoleAdmin)
	}
	return false
}

func publicGetNodesInformation(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	clientList, err := clients.GetAllClientBasicInfo()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to retrieve client information: "+err.Error(), nil)
	}
	applyThemeTrafficCompatibility(clientList)
	isLogin := isLoginFromCtx(ctx)
	j := 0
	for i := 0; i < len(clientList); i++ {
		if clientList[i].Hidden && !isLogin {
			continue
		}
		clientList[i].IPv4 = ""
		clientList[i].IPv6 = ""
		clientList[i].Remark = ""
		clientList[i].Version = ""
		clientList[i].Token = ""
		clientList[j] = clientList[i]
		j++
	}
	clientList = clientList[:j]
	return rpcClientsWithoutMCP(clientList), nil
}

func publicGetPublicSettings(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	p, e := database.GetPublicInfo()
	if e != nil {
		return nil, rpc.MakeError(rpc.InternalError, e.Error(), nil)
	}
	// 临时访问许可由 transport 层在 meta 标注；此处沿用原逻辑判断 temp_key。
	if meta := rpc.MetaFromContext(ctx); meta != nil && meta.TempShareValid {
		p["private_site"] = false
	}
	return p, nil
}

func publicGetVersion(_ context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	return map[string]any{
		"version":    utils.CurrentVersion,
		"hash":       utils.VersionHash,
		"deployment": selfupdate.DeploymentType(),
	}, nil
}

// publicGetMe 返回当前用户信息；未登录时返回 Guest 占位，保持原 /api/me 的扁平形状。
func publicGetMe(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	guest := map[string]any{"username": "Guest", "logged_in": false}
	meta := rpc.MetaFromContext(ctx)
	if meta == nil || meta.User == nil {
		return guest, nil
	}
	u := meta.User
	return map[string]any{
		"username":     u.Username,
		"logged_in":    true,
		"uuid":         u.UUID,
		"sso_type":     u.SSOType,
		"sso_id":       u.SSOID,
		"2fa_enabled":  u.TwoFactor != "",
		"has_password": u.Passwd != "",
		"language":     u.Language,
		"color":        u.Color,
		"avatar_url":   accountAvatarURL(u.AvatarVersion),
	}, nil
}

func accountAvatarURL(version string) string {
	if strings.TrimSpace(version) == "" {
		return ""
	}
	return "/api/admin/account/avatar/" + version
}

func publicGetClientRecentRecords(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID string `json:"uuid"`
	}
	req.BindParams(&params)
	if params.UUID == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "UUID is required", nil)
	}
	if !isLoginFromCtx(ctx) {
		hiddenMap, err := loadHiddenClientSet()
		if err != nil {
			return nil, rpc.MakeError(rpc.InternalError, "Failed to verify client visibility", nil)
		}
		if hiddenMap[params.UUID] {
			return nil, rpc.MakeError(rpc.InvalidParams, "UUID is required", nil) // 防止未登录获取隐藏客户端
		}
	}
	reports := agent_runtime.GetRecentReports(params.UUID)
	if usage, ok := calibratedUsageForClient(ctx, params.UUID); ok && len(reports) > 0 {
		newestUp := reports[len(reports)-1].Network.TotalUp
		newestDown := reports[len(reports)-1].Network.TotalDown
		for index := range reports {
			reports[index].Network.TotalUp = trafficledger.ShiftCumulativeCounter(reports[index].Network.TotalUp, newestUp, usage.Up)
			reports[index].Network.TotalDown = trafficledger.ShiftCumulativeCounter(reports[index].Network.TotalDown, newestDown, usage.Down)
		}
	}
	return reports, nil
}

// loadHiddenClientSet 查询所有隐藏节点 UUID 集合，DB 错误向上透传以便 fail-closed。
func loadHiddenClientSet() (map[string]bool, error) {
	cinfo, err := clients.GetAllClientBasicInfo()
	if err != nil {
		return nil, err
	}
	hiddenMap := make(map[string]bool)
	for _, cli := range cinfo {
		if cli.Hidden {
			hiddenMap[cli.UUID] = true
		}
	}
	return hiddenMap, nil
}

func filterVisibleClientUUIDs(uuids []string, hiddenMap map[string]bool) []string {
	if len(uuids) == 0 || len(hiddenMap) == 0 {
		return uuids
	}
	filtered := make([]string, 0, len(uuids))
	for _, id := range uuids {
		if !hiddenMap[id] {
			filtered = append(filtered, id)
		}
	}
	return filtered
}

func publicGetRecordsByUUID(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID     string `json:"uuid"`
		LoadType string `json:"load_type"`
		Hours    string `json:"hours"`
	}
	req.BindParams(&params)
	isLogin := isLoginFromCtx(ctx)
	if !isLogin && params.UUID != "" {
		hiddenMap, err := loadHiddenClientSet()
		if err != nil {
			return nil, rpc.MakeError(rpc.InternalError, "Failed to verify client visibility", nil)
		}
		if hiddenMap[params.UUID] {
			return nil, rpc.MakeError(rpc.InvalidParams, "UUID is required", nil)
		}
	}
	if params.UUID == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "UUID is required", nil)
	}
	hours := params.Hours
	if hours == "" {
		hours = "4"
	}
	hoursInt, err := strconv.Atoi(hours)
	if err != nil || hoursInt <= 0 {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid hours parameter", nil)
	}
	if !isLogin && hoursInt > 90*24 {
		hoursInt = 90 * 24
	}
	validLoadTypes := map[string]bool{
		"cpu": true, "gpu": true, "ram": true, "swap": true,
		"load": true, "temp": true, "disk": true, "network": true,
		"process": true, "connections": true, "all": true, "": true,
	}
	if !validLoadTypes[params.LoadType] {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid load_type parameter", nil)
	}
	now := time.Now().UTC()
	clientRecords, err := records.GetRecordsByClientAndTimeForLoadType(params.UUID, now.Add(-time.Duration(hoursInt)*time.Hour), now, params.LoadType)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to fetch records: "+err.Error(), nil)
	}
	if usage, ok := calibratedUsageForClient(ctx, params.UUID); ok && len(clientRecords) > 0 {
		newestUp := clientRecords[len(clientRecords)-1].NetTotalUp
		newestDown := clientRecords[len(clientRecords)-1].NetTotalDown
		for index := range clientRecords {
			clientRecords[index].NetTotalUp = trafficledger.ShiftCumulativeCounter(clientRecords[index].NetTotalUp, newestUp, usage.Up)
			clientRecords[index].NetTotalDown = trafficledger.ShiftCumulativeCounter(clientRecords[index].NetTotalDown, newestDown, usage.Down)
		}
	}
	response := map[string]any{
		"records": clientRecords,
		"count":   len(clientRecords),
	}
	if params.LoadType != "" && params.LoadType != "all" {
		filtered := filterPublicRecordsByLoadType(clientRecords, params.LoadType)
		response = map[string]any{
			"records":   filtered,
			"count":     len(filtered),
			"load_type": params.LoadType,
		}
	}
	if params.LoadType == "" || params.LoadType == "all" || params.LoadType == "gpu" {
		gpuRecords, err := records.GetGPURecordsByClientAndTime(params.UUID, now.Add(-time.Duration(hoursInt)*time.Hour), now)
		if err == nil && len(gpuRecords) > 0 {
			gpuDevices := make(map[string]any)
			for _, record := range gpuRecords {
				deviceKey := strconv.Itoa(record.DeviceIndex)
				if gpuDevices[deviceKey] == nil {
					gpuDevices[deviceKey] = map[string]any{
						"device_index": record.DeviceIndex,
						"device_name":  record.DeviceName,
						"records":      []models.GPURecord{},
					}
				}
				device := gpuDevices[deviceKey].(map[string]any)
				recs := device["records"].([]models.GPURecord)
				device["records"] = append(recs, record)
				gpuDevices[deviceKey] = device
			}
			response["gpu_devices"] = gpuDevices
			response["has_gpu_data"] = true
		} else {
			response["has_gpu_data"] = false
		}
	}
	return response, nil
}

func publicGetPublicPingTasks(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	isLogin := isLoginFromCtx(ctx)
	var hiddenMap map[string]bool
	if !isLogin {
		var err error
		hiddenMap, err = loadHiddenClientSet()
		if err != nil {
			return nil, rpc.MakeError(rpc.InternalError, "Failed to verify client visibility", nil)
		}
	}
	pingTasks, err := tasks.GetAllPingTasks()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	type publicPingTask struct {
		Id        uint     `json:"id"`
		Name      string   `json:"name"`
		Clients   []string `json:"clients"`
		DefaultOn bool     `json:"default_on"`
		Type      string   `json:"type"`
		Interval  int      `json:"interval"`
		Weight    int      `json:"weight"`
	}
	out := make([]publicPingTask, len(pingTasks))
	for i, task := range pingTasks {
		clientsList := task.Clients
		if !isLogin {
			clientsList = filterVisibleClientUUIDs(clientsList, hiddenMap)
		}
		out[i] = publicPingTask{
			Id:        task.Id,
			Name:      task.Name,
			Clients:   clientsList,
			DefaultOn: task.DefaultOn,
			Type:      task.Type,
			Interval:  task.Interval,
			Weight:    task.Weight,
		}
	}
	return out, nil
}

func publicGetPublicReturnRoutes(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	out, err := tasks.ListPublicReturnRoutes(isLoginFromCtx(ctx))
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, err.Error(), nil)
	}
	if out == nil {
		out = []tasks.PublicReturnRoute{}
	}
	return out, nil
}

// filterPublicRecordsByLoadType 复刻原 public 接口的字段投影逻辑。
func filterPublicRecordsByLoadType(recs []models.Record, loadType string) []map[string]any {
	out := make([]map[string]any, 0, len(recs))
	for _, r := range recs {
		record := map[string]any{"client": r.Client, "time": r.Time}
		switch loadType {
		case "cpu":
			record["cpu"] = r.Cpu
		case "gpu":
			record["gpu"] = r.Gpu
		case "ram":
			record["ram"] = r.Ram
			record["ram_total"] = r.RamTotal
			if r.RamTotal > 0 {
				record["ram_percent"] = float32(r.Ram) / float32(r.RamTotal) * 100
			}
		case "swap":
			record["swap"] = r.Swap
			record["swap_total"] = r.SwapTotal
			if r.SwapTotal > 0 {
				record["swap_percent"] = float32(r.Swap) / float32(r.SwapTotal) * 100
			}
		case "load":
			record["load"] = r.Load
		case "temp":
			record["temp"] = r.Temp
		case "disk":
			record["disk"] = r.Disk
			record["disk_total"] = r.DiskTotal
			if r.DiskTotal > 0 {
				record["disk_percent"] = float32(r.Disk) / float32(r.DiskTotal) * 100
			}
		case "network":
			record["net_in"] = r.NetIn
			record["net_out"] = r.NetOut
			record["net_total_up"] = r.NetTotalUp
			record["net_total_down"] = r.NetTotalDown
		case "process":
			record["process"] = r.Process
		case "connections":
			record["connections"] = r.Connections
			record["connections_udp"] = r.ConnectionsUdp
			record["connections_tcp"] = r.Connections - r.ConnectionsUdp
		}
		out = append(out, record)
	}
	return out
}

func publicGetPingRecords(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		UUID   string `json:"uuid"`
		TaskID string `json:"task_id"`
		Hours  string `json:"hours"`
	}
	req.BindParams(&params)
	if params.UUID == "" && params.TaskID == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "UUID or task_id is required", nil)
	}
	isLogin := isLoginFromCtx(ctx)

	type recordsResp struct {
		TaskId uint      `json:"task_id,omitempty"`
		Time   time.Time `json:"time"`
		Value  float64   `json:"value"`
		Client string    `json:"client,omitempty"`
	}
	type clientBasicInfo struct {
		Client string  `json:"client"`
		Loss   float64 `json:"loss"`
		Min    float64 `json:"min"`
		Max    float64 `json:"max"`
	}
	type resp struct {
		Count     int               `json:"count"`
		BasicInfo []clientBasicInfo `json:"basic_info,omitempty"`
		Records   []recordsResp     `json:"records"`
		Tasks     []map[string]any  `json:"tasks,omitempty"`
	}

	hiddenMap := map[string]bool{}
	response := &resp{Count: 0, Records: []recordsResp{}}

	if !isLogin {
		var err error
		hiddenMap, err = loadHiddenClientSet()
		if err != nil {
			return nil, rpc.MakeError(rpc.InternalError, "Failed to verify client visibility", nil)
		}
		if params.UUID != "" && hiddenMap[params.UUID] {
			return response, nil // 对尝试获取隐藏 uuid 返回空
		}
	}

	hours := params.Hours
	if hours == "" {
		hours = "4"
	}
	hoursInt, err := strconv.Atoi(hours)
	if err != nil || hoursInt <= 0 {
		hoursInt = 4
	}
	if !isLogin && hoursInt > 90*24 {
		hoursInt = 90 * 24
	}
	endTime := time.Now().UTC()
	startTime := endTime.Add(-time.Duration(hoursInt) * time.Hour)

	taskId := -1
	if params.TaskID != "" {
		taskId, err = strconv.Atoi(params.TaskID)
		if err != nil {
			return nil, rpc.MakeError(rpc.InvalidParams, "Invalid task_id parameter", nil)
		}
	}

	recs, err := tasks.GetPingRecords(params.UUID, taskId, startTime, endTime)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to fetch ping records: "+err.Error(), nil)
	}
	pingTasks, err := tasks.GetAllPingTasks()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to fetch ping tasks: "+err.Error(), nil)
	}
	recs = filterPingRecordsByCurrentAssignments(recs, pingTasksByStringID(pingTasks))
	if !isLogin && len(hiddenMap) > 0 {
		visibleRecs := make([]models.PingRecord, 0, len(recs))
		for _, r := range recs {
			if r.Client != "" && hiddenMap[r.Client] {
				continue
			}
			visibleRecs = append(visibleRecs, r)
		}
		recs = visibleRecs
	}

	clientStats := make(map[string]struct {
		total, loss int
		hasValid    bool
		min, max    float64
	})
	for _, r := range recs {
		if r.Client != "" && !isLogin && hiddenMap[r.Client] {
			continue
		}
		rec := recordsResp{Time: r.Time.UTC(), Value: r.Value, Client: r.Client, TaskId: r.TaskId}
		stats := clientStats[r.Client]
		stats.total++
		if r.Value < 0 {
			stats.loss++
		} else {
			if !stats.hasValid || r.Value < stats.min {
				stats.min = r.Value
				stats.hasValid = true
			}
			if r.Value > stats.max {
				stats.max = r.Value
			}
		}
		clientStats[r.Client] = stats
		response.Records = append(response.Records, rec)
	}

	if len(clientStats) > 0 {
		response.BasicInfo = make([]clientBasicInfo, 0, len(clientStats))
		for client, stats := range clientStats {
			if client != "" && !isLogin && hiddenMap[client] {
				continue
			}
			loss := float64(0)
			if stats.total > 0 {
				loss = float64(stats.loss) / float64(stats.total) * 100
			}
			response.BasicInfo = append(response.BasicInfo, clientBasicInfo{Client: client, Loss: loss, Min: stats.min, Max: stats.max})
		}
	}

	if params.UUID != "" || taskId != -1 {
		tasksList := make([]map[string]any, 0, len(pingTasks))
		for _, t := range pingTasks {
			if taskId != -1 && t.Id != uint(taskId) {
				continue
			}
			if params.UUID != "" && !t.AppliesToClient(params.UUID) {
				continue
			}
			summary := summarizePingRecords(recs, t.Id, params.UUID, false)
			taskInfo := map[string]any{
				"id": t.Id, "name": t.Name, "type": t.Type, "interval": t.Interval,
				"default_on": t.DefaultOn, "loss": summary.Loss, "min": summary.Min,
				"max": summary.Max, "avg": summary.Avg, "total": summary.Total,
			}
			if params.UUID == "" && taskId != -1 {
				if !isLogin {
					taskInfo["clients"] = filterVisibleClientUUIDs(t.Clients, hiddenMap)
				} else {
					taskInfo["clients"] = t.Clients
				}
			}
			tasksList = append(tasksList, taskInfo)
		}
		response.Tasks = tasksList
	}

	response.Count = len(response.Records)
	return response, nil
}
