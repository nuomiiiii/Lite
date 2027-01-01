package tasks

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nuomiiiii/lite/database/dbcore"
	"github.com/nuomiiiii/lite/database/metricstore"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/database/notificationdefaults"
	"github.com/nuomiiiii/lite/utils"
	logger "github.com/nuomiiiii/lite/utils/log"
	"gorm.io/gorm"
)

// AddPingTask 创建延迟监测任务。defaultOn 表示新加入的服务器是否自动开启此监测。
func AddPingTask(clients []string, defaultOn bool, name string, target, task_type string, interval int) (uint, error) {
	taskID, err := addPingTask(dbcore.GetDBInstance(), clients, defaultOn, name, target, task_type, interval)
	if err != nil {
		return 0, err
	}
	ReloadPingSchedule()
	return taskID, nil
}

func addPingTask(db *gorm.DB, clients []string, defaultOn bool, name string, target, task_type string, interval int) (uint, error) {
	normalizedClients := normalizePingClients(models.StringArray(clients))
	task := models.PingTask{
		Clients:   normalizedClients,
		DefaultOn: defaultOn,
		Name:      name,
		Type:      task_type,
		Target:    target,
		Interval:  interval,
	}
	pingLossDefault, err := notificationdefaults.GetPingLossNotificationDefaultConfig()
	if err != nil {
		return 0, err
	}
	latencyDefault, err := notificationdefaults.GetLatencyAnomalyNotificationDefaultConfig()
	if err != nil {
		return 0, err
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&task).Error; err != nil {
			return err
		}

		// Append by id to avoid races between concurrent create requests.
		result := tx.Model(&models.PingTask{}).Where("id = ?", task.Id).Update("weight", int(task.Id))
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return notificationdefaults.ApplyLoadedPingHealthDefaultsToTaskClients(tx, pingLossDefault, latencyDefault, task.Id, normalizedClients)
	})
	if err != nil {
		return 0, err
	}
	return task.Id, nil
}

func DeletePingTask(id []uint) error {
	if len(id) == 0 {
		return fmt.Errorf("ping task id is required")
	}
	metricstore.BlockPingTaskWrites(id)
	deleted := false
	defer func() {
		if !deleted {
			metricstore.UnblockPingTaskWrites(id)
		}
	}()
	db := dbcore.GetDBInstance()
	if err := deletePingTaskRows(db, id); err != nil {
		return err
	}
	deleted = true
	if err := metricstore.ProcessPendingCleanupJobs(context.Background(), db); err != nil {
		logger.Errorf("metricstore", "Ping tasks were deleted; metric cleanup remains queued: %v", err)
	}
	return ReloadPingSchedule()
}

func deletePingTaskRows(db *gorm.DB, ids []uint) error {
	var detached []models.ReturnRouteTask
	err := db.Transaction(func(tx *gorm.DB) error {
		for _, id := range ids {
			if err := metricstore.EnqueuePingTaskCleanup(tx, id); err != nil {
				return fmt.Errorf("queue ping task %d metric cleanup: %w", id, err)
			}
		}
		if tx.Migrator().HasTable("ping_records") {
			if err := tx.Exec("DELETE FROM ping_records WHERE task_id IN ?", ids).Error; err != nil {
				return fmt.Errorf("delete legacy ping records: %w", err)
			}
		}
		if err := tx.Where("task_id IN ?", ids).Delete(&models.PingLossNotification{}).Error; err != nil {
			return err
		}
		cleared, err := detachReturnRouteMainlandPing(tx, ids, nil)
		if err != nil {
			return fmt.Errorf("clear return-route mainland ping association: %w", err)
		}
		detached = cleared

		result := tx.Where("id IN ?", ids).Delete(&models.PingTask{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(detached) > 0 {
		_ = recomputeMainlandReachabilityKeys(db, mainlandKeysFromTasks(detached), time.Now().UTC())
	}
	return nil
}

// EditPingTask 批量更新延迟监测任务配置。
// 仅对被移除的 (client, taskID) 分配加写保护，避免误丢保留节点队列中的正常 Ping。
func EditPingTask(tasks []*models.PingTask) error {
	_, committed, err := editPingTasksCore(dbcore.GetDBInstance(), tasks)
	if !committed {
		return err
	}
	reloadErr := ReloadPingSchedule()
	if cleanupErr := metricstore.ProcessPendingCleanupJobs(context.Background(), dbcore.GetDBInstance()); cleanupErr != nil {
		logger.Errorf("metricstore", "Ping assignments were removed; metric cleanup remains queued: %v", cleanupErr)
	}
	return errors.Join(err, reloadErr)
}

func editPingTasks(db *gorm.DB, tasks []*models.PingTask) ([]metricstore.PingAssignment, error) {
	removed, _, err := editPingTasksCore(db, tasks)
	return removed, err
}

func editPingTasksCore(db *gorm.DB, tasks []*models.PingTask) ([]metricstore.PingAssignment, bool, error) {
	if len(tasks) == 0 {
		return nil, false, fmt.Errorf("at least one ping task is required")
	}
	removedAssignments := make([]metricstore.PingAssignment, 0)
	type pendingPingLossDefault struct {
		taskID  uint
		clients []string
	}
	pendingDefaults := make([]pendingPingLossDefault, 0)
	var blockedAssignments []metricstore.PingAssignment
	err := db.Transaction(func(tx *gorm.DB) error {
		hasLegacyPingRecords := tx.Migrator().HasTable("ping_records")
		for _, task := range tasks {
			if task == nil || task.Id == 0 {
				return fmt.Errorf("ping task ID is required")
			}
			var existing models.PingTask
			if err := tx.Select("id", "clients", "type", "target").Where("id = ?", task.Id).First(&existing).Error; err != nil {
				return err
			}
			task.Clients = normalizePingClients(task.Clients)
			// 使用 map 显式更新，避免 GORM struct Updates 跳过 false/0/空切片等零值。
			if err := tx.Model(&models.PingTask{}).Where("id = ?", task.Id).Updates(map[string]interface{}{
				"name":        task.Name,
				"clients":     task.Clients,
				"all_clients": task.DefaultOn,
				"type":        task.Type,
				"target":      task.Target,
				"interval":    task.Interval,
			}).Error; err != nil {
				return err
			}
			if pingTaskIdentityChanged(existing, *task) {
				if err := resetPingLossLearningForTaskIdentity(tx, *task, time.Now().UTC()); err != nil {
					return err
				}
			}
			removedClients := removedPingTaskClients(existing.Clients, task.Clients)
			addedClients := addedPingTaskClients(existing.Clients, task.Clients)
			if len(addedClients) > 0 {
				pendingDefaults = append(pendingDefaults, pendingPingLossDefault{taskID: task.Id, clients: addedClients})
			}
			if len(removedClients) > 0 {
				if err := tx.Where("task_id = ? AND client IN ?", task.Id, removedClients).Delete(&models.PingLossNotification{}).Error; err != nil {
					return err
				}
				if hasLegacyPingRecords {
					if err := tx.Exec("DELETE FROM ping_records WHERE task_id = ? AND client IN ?", task.Id, removedClients).Error; err != nil {
						return fmt.Errorf("delete legacy ping records for task %d: %w", task.Id, err)
					}
				}
				for _, client := range removedClients {
					assignment := metricstore.PingAssignment{Client: client, TaskID: task.Id}
					if err := metricstore.EnqueuePingAssignmentCleanup(tx, assignment); err != nil {
						return fmt.Errorf("queue ping assignment metric cleanup: %w", err)
					}
					removedAssignments = append(removedAssignments, assignment)
				}
			}
		}
		// Block removed assignments BEFORE COMMIT so the background cleanup worker
		// cannot finish & unblock the job before this guard is installed.
		if len(removedAssignments) > 0 {
			metricstore.BlockPingAssignmentWrites(removedAssignments)
			blockedAssignments = removedAssignments
		}
		return nil
	})
	if err != nil {
		if len(blockedAssignments) > 0 {
			metricstore.UnblockPingAssignmentWrites(blockedAssignments)
		}
		return nil, false, err
	}
	if len(pendingDefaults) > 0 {
		pingLossDefault, defaultErr := notificationdefaults.GetPingLossNotificationDefaultConfig()
		if defaultErr != nil {
			return removedAssignments, true, defaultErr
		}
		latencyDefault, defaultErr := notificationdefaults.GetLatencyAnomalyNotificationDefaultConfig()
		if defaultErr != nil {
			return removedAssignments, true, defaultErr
		}
		for _, pending := range pendingDefaults {
			if err := notificationdefaults.ApplyLoadedPingHealthDefaultsToTaskClients(db, pingLossDefault, latencyDefault, pending.taskID, pending.clients); err != nil {
				return removedAssignments, true, err
			}
		}
	}
	return removedAssignments, true, nil
}

func pingTaskIdentityChanged(existing, next models.PingTask) bool {
	return strings.TrimSpace(existing.Type) != strings.TrimSpace(next.Type) ||
		strings.TrimSpace(existing.Target) != strings.TrimSpace(next.Target)
}

func resetPingLossLearningForTaskIdentity(tx *gorm.DB, task models.PingTask, now time.Time) error {
	if tx == nil {
		return fmt.Errorf("db is required")
	}
	if task.Id == 0 {
		return fmt.Errorf("ping task ID is required")
	}
	var rules []models.PingLossNotification
	if err := tx.Where("task_id = ?", task.Id).Find(&rules).Error; err != nil {
		return err
	}
	for i := range rules {
		fp := models.AdaptiveBaselineFingerprint(task.Type, task.Target, rules[i].BaselineWindowSeconds, rules[i].BaselineMinimumSamples)
		if err := tx.Model(&models.PingLossNotification{}).
			Where("id = ?", rules[i].Id).
			Updates(map[string]any{
				"latency_alert_state":            models.LatencyAlertNormal,
				"latency_incident_notified":      false,
				"latency_active_since":           nil,
				"latency_last_notified":          nil,
				"adaptive_baseline_ms":           nil,
				"adaptive_baseline_status":       models.AdaptiveBaselineWarming,
				"adaptive_baseline_sample_count": 0,
				"adaptive_baseline_updated_at":   nil,
				"adaptive_baseline_resume_at":    nil,
				"adaptive_baseline_fingerprint":  fp,
				"adaptive_baseline_started_at":   now.UTC(),
			}).Error; err != nil {
			return err
		}
	}
	return nil
}

func addedPingTaskClients(previous, next models.StringArray) []string {
	existing := make(map[string]struct{}, len(previous))
	for _, client := range previous {
		if client == "" {
			continue
		}
		existing[client] = struct{}{}
	}
	added := make([]string, 0)
	seen := make(map[string]struct{})
	for _, client := range next {
		if client == "" {
			continue
		}
		if _, ok := existing[client]; ok {
			continue
		}
		if _, ok := seen[client]; ok {
			continue
		}
		seen[client] = struct{}{}
		added = append(added, client)
	}
	return added
}

func removedPingTaskClients(previous, next models.StringArray) []string {
	remaining := make(map[string]struct{}, len(next))
	for _, client := range next {
		remaining[client] = struct{}{}
	}
	removed := make([]string, 0)
	for _, client := range previous {
		if _, ok := remaining[client]; !ok {
			removed = append(removed, client)
		}
	}
	return removed
}

// normalizePingClients 保持 clients 字段序列化为 JSON 数组，避免空值变成 null。
func normalizePingClients(clients models.StringArray) models.StringArray {
	if clients == nil {
		return models.StringArray{}
	}
	return clients
}

func GetAllPingTasks() ([]models.PingTask, error) {
	db := dbcore.GetReadDBInstance()
	var tasks []models.PingTask
	if err := db.Order("weight ASC").Order("id ASC").Find(&tasks).Error; err != nil {
		return nil, err
	}
	return tasks, nil
}

// GetPingTasksByClient 获取指定服务器需要执行的延迟监测任务。

func UpdatePingTaskOrder(order map[uint]int) error {
	if len(order) == 0 {
		return nil
	}
	if err := updatePingTaskOrder(dbcore.GetDBInstance(), order); err != nil {
		return err
	}
	return ReloadPingSchedule()
}

func updatePingTaskOrder(db *gorm.DB, order map[uint]int) error {
	if len(order) == 0 {
		return nil
	}
	ids := make([]uint, 0, len(order))
	for id := range order {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	return db.Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&models.PingTask{}).Where("id IN ?", ids).Count(&count).Error; err != nil {
			return err
		}
		if count != int64(len(ids)) {
			return gorm.ErrRecordNotFound
		}
		for _, id := range ids {
			weight := order[id]
			result := tx.Model(&models.PingTask{}).Where("id = ?", id).Update("weight", weight)
			if result.Error != nil {
				return result.Error
			}
		}
		return nil
	})
}

// ping 记录已完全迁移到 metric store（指标 ping.latency_ms），运行期读写全部走
// metric store，旧 ping_records 表不再参与。

const (
	pingRecordWriteTimeout  = 5 * time.Second
	pingIngestBurst         = 16.0
	pingIngestMinRatePerSec = 0.5
	pingIngestStaleAge      = 10 * time.Minute
	pingIngestPruneMinSize  = 256
)

type pingIngestBucketKey struct {
	client string
	taskID uint
}

type pingIngestBucket struct {
	tokens   float64
	lastSeen time.Time
}

type pingIngestRateLimiter struct {
	mu      sync.Mutex
	buckets map[pingIngestBucketKey]*pingIngestBucket
}

var pingIngestLimiter = &pingIngestRateLimiter{
	buckets: make(map[pingIngestBucketKey]*pingIngestBucket),
}

func (l *pingIngestRateLimiter) allow(client string, taskID uint, intervalSec int, now time.Time) bool {
	if intervalSec < 1 {
		intervalSec = 1
	}
	rate := 2.0 / float64(intervalSec)
	if rate < pingIngestMinRatePerSec {
		rate = pingIngestMinRatePerSec
	}
	key := pingIngestBucketKey{client: client, taskID: taskID}

	l.mu.Lock()
	defer l.mu.Unlock()
	bucket, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= pingIngestPruneMinSize {
			for k, b := range l.buckets {
				if now.Sub(b.lastSeen) > pingIngestStaleAge {
					delete(l.buckets, k)
				}
			}
		}
		l.buckets[key] = &pingIngestBucket{
			tokens:   pingIngestBurst - 1,
			lastSeen: now,
		}
		return true
	}
	if elapsed := now.Sub(bucket.lastSeen).Seconds(); elapsed > 0 {
		bucket.tokens += elapsed * rate
		if bucket.tokens > pingIngestBurst {
			bucket.tokens = pingIngestBurst
		}
	}
	bucket.lastSeen = now
	if bucket.tokens < 1 {
		return false
	}
	bucket.tokens--
	return true
}

func (l *pingIngestRateLimiter) pruneUnassigned() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k := range l.buckets {
		if !utils.IsPingTaskAssigned(k.taskID, k.client) {
			delete(l.buckets, k)
		}
	}
}

func SavePingRecord(record models.PingRecord) error {
	intervalSec, assigned := utils.PingTaskAssignedInterval(record.TaskId, record.Client)
	if !assigned {
		return fmt.Errorf("ping task %d is not assigned to client %s", record.TaskId, record.Client)
	}
	if !pingIngestLimiter.allow(record.Client, record.TaskId, intervalSec, time.Now().UTC()) {
		return fmt.Errorf("ping rate limit exceeded for task %d client %s", record.TaskId, record.Client)
	}
	ctx, cancel := context.WithTimeout(context.Background(), pingRecordWriteTimeout)
	defer cancel()
	return metricstore.WritePingRecord(ctx, record)
}

func DeleteAllPingRecords() error {
	return metricstore.DeleteAllPingRecords(context.Background())
}

func ReloadPingSchedule() error {
	db := dbcore.GetReadDBInstance()
	var pingTasks []models.PingTask
	if err := db.Find(&pingTasks).Error; err != nil {
		return err
	}
	if err := utils.ReloadPingSchedule(pingTasks); err != nil {
		return err
	}
	pingIngestLimiter.pruneUnassigned()
	return nil
}

// AddDefaultOnClientUUID 在新客户端注册后，把该 UUID 追加到所有 default_on=true 的任务的 clients 中（去重）。
func AddDefaultOnClientUUID(uuid string) error {
	if uuid == "" {
		return nil
	}
	db := dbcore.GetDBInstance()
	var tasks []models.PingTask
	if err := db.Where("all_clients = ?", true).Find(&tasks).Error; err != nil {
		return err
	}
	if len(tasks) == 0 {
		return nil
	}
	changed := false
	for _, task := range tasks {
		exists := false
		for _, c := range task.Clients {
			if c == uuid {
				exists = true
				break
			}
		}
		if exists {
			continue
		}
		next := append(models.StringArray{}, task.Clients...)
		next = append(next, uuid)
		if err := db.Model(&models.PingTask{}).Where("id = ?", task.Id).Update("clients", next).Error; err != nil {
			return err
		}
		changed = true
	}
	if changed {
		return ReloadPingSchedule()
	}
	return nil
}

func GetPingRecords(uuid string, taskId int, start, end time.Time) ([]models.PingRecord, error) {
	return metricstore.GetPingRecords(context.Background(), uuid, taskId, start, end)
}
