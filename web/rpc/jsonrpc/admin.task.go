package jsonrpc

import (
	"context"
	"strings"

	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/database/tasks"
	"github.com/nuomiiiii/lite/pkg/rpc"
)

// admin.task.go
// 任务查询 RPC2 方法（admin 命名空间）。

func init() {
	reg("getTasks", adminGetTasks, "List all exec tasks with results")
	reg("getTaskById", adminGetTaskById, "Get an exec task by task_id")
	reg("getTasksByClientId", adminGetTasksByClientId, "List tasks assigned to a client")
	reg("getSpecificTaskResult", adminGetSpecificTaskResult, "Get a task result for a client")
	reg("getTaskResultsByTaskId", adminGetTaskResultsByTaskId, "List results of a task")
}

// projectTaskResults 投影任务结果，保持与原 REST 输出字段一致。
func projectTaskResults(results []models.TaskResult) []map[string]any {
	out := []map[string]any{}
	for _, r := range results {
		out = append(out, map[string]any{
			"client":      r.Client,
			"result":      r.Result,
			"exit_code":   r.ExitCode,
			"finished_at": r.FinishedAt,
			"created_at":  r.CreatedAt,
		})
	}
	return out
}

func adminGetTasks(ctx context.Context, _ *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	if err := denyAPIKey(ctx); err != nil {
		return nil, err
	}
	dbTasks, err := tasks.GetAllTasks()
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to retrieve tasks: "+err.Error(), nil)
	}
	taskIDs := make([]string, 0, len(dbTasks))
	for _, t := range dbTasks {
		taskIDs = append(taskIDs, t.TaskId)
	}
	resultsByTask, err := tasks.GetTaskResultsByTaskIDs(taskIDs)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to retrieve task results: "+err.Error(), nil)
	}
	responseTasks := make([]map[string]any, 0, len(dbTasks))
	for _, t := range dbTasks {
		responseTasks = append(responseTasks, map[string]any{
			"task_id": t.TaskId,
			"clients": t.Clients,
			"command": t.Command,
			"results": projectTaskResults(resultsByTask[t.TaskId]),
		})
	}
	return responseTasks, nil
}

func adminGetTaskById(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	if err := denyAPIKey(ctx); err != nil {
		return nil, err
	}
	var params struct {
		TaskID string `json:"task_id"`
	}
	req.BindParams(&params)
	if params.TaskID == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "Task ID is required", nil)
	}
	task, err := tasks.GetTaskByTaskId(params.TaskID)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to retrieve task: "+err.Error(), nil)
	}
	if task == nil {
		return nil, rpc.MakeError(rpc.NotFound, "Task not found", nil)
	}
	results, err := tasks.GetTaskResultsByTaskId(params.TaskID)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to retrieve task results: "+err.Error(), nil)
	}
	return map[string]any{
		"task_id": task.TaskId,
		"clients": task.Clients,
		"command": task.Command,
		"results": projectTaskResults(results),
	}, nil
}

func adminGetTasksByClientId(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	if err := denyAPIKey(ctx); err != nil {
		return nil, err
	}
	var params struct {
		UUID string `json:"uuid"`
	}
	req.BindParams(&params)
	if params.UUID == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "Client ID is required", nil)
	}
	list, err := tasks.GetTasksByClientId(params.UUID)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to retrieve tasks: "+err.Error(), nil)
	}
	if len(list) == 0 {
		return nil, rpc.MakeError(rpc.NotFound, "No tasks found for this client", nil)
	}
	return list, nil
}

func adminGetSpecificTaskResult(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	if err := denyAPIKey(ctx); err != nil {
		return nil, err
	}
	var params struct {
		TaskID string `json:"task_id"`
		UUID   string `json:"uuid"`
	}
	req.BindParams(&params)
	if params.TaskID == "" || params.UUID == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "Task ID and Client ID are required", nil)
	}
	result, err := tasks.GetSpecificTaskResult(params.TaskID, params.UUID)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to retrieve task result: "+err.Error(), nil)
	}
	if result == nil {
		return nil, rpc.MakeError(rpc.NotFound, "No result found for this task and client", nil)
	}
	return result, nil
}

func adminGetTaskResultsByTaskId(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	if err := denyAPIKey(ctx); err != nil {
		return nil, err
	}
	var params struct {
		TaskID  string `json:"task_id"`
		Clients string `json:"clients"`
	}
	req.BindParams(&params)
	if params.TaskID == "" {
		return nil, rpc.MakeError(rpc.InvalidParams, "Task ID is required", nil)
	}
	var filterClients []string
	if raw := strings.TrimSpace(params.Clients); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if id := strings.TrimSpace(part); id != "" {
				filterClients = append(filterClients, id)
			}
		}
	}
	var (
		results []models.TaskResult
		err     error
	)
	if len(filterClients) > 0 {
		results, err = tasks.GetTaskResultsByTaskIdAndClients(params.TaskID, filterClients)
	} else {
		results, err = tasks.GetTaskResultsByTaskId(params.TaskID)
	}
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to retrieve task results: "+err.Error(), nil)
	}
	if len(results) == 0 && len(filterClients) == 0 {
		return nil, rpc.MakeError(rpc.NotFound, "No results found for this task", nil)
	}
	return results, nil
}
