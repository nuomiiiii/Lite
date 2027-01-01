package metricstore

import (
	"errors"
	"sync"

	"github.com/nuomiiiii/lite/database/models"
)

var ErrMetricWriteBlocked = errors.New("metric writes are blocked for a deleted target")

type pingWriteEpoch struct {
	assignment uint64
	task       uint64
	clear      uint64
}

var deletionGuards = struct {
	sync.RWMutex
	entities             map[string]struct{}
	pingTasks            map[uint]struct{}
	pingAssignments      map[PingAssignment]struct{}
	pingAssignmentEpochs map[PingAssignment]uint64
	pingTaskEpochs       map[uint]uint64
	pingClearEpoch       uint64
}{
	entities:             make(map[string]struct{}),
	pingTasks:            make(map[uint]struct{}),
	pingAssignments:      make(map[PingAssignment]struct{}),
	pingAssignmentEpochs: make(map[PingAssignment]uint64),
	pingTaskEpochs:       make(map[uint]uint64),
}

func BlockEntityWrites(entityID string) {
	if entityID == "" {
		return
	}
	deletionGuards.Lock()
	deletionGuards.entities[entityID] = struct{}{}
	deletionGuards.Unlock()
}

func UnblockEntityWrites(entityID string) {
	deletionGuards.Lock()
	delete(deletionGuards.entities, entityID)
	deletionGuards.Unlock()
}

func EntityWritesBlocked(entityID string) bool {
	deletionGuards.RLock()
	_, blocked := deletionGuards.entities[entityID]
	deletionGuards.RUnlock()
	return blocked
}

func BlockPingTaskWrites(taskIDs []uint) {
	deletionGuards.Lock()
	for _, taskID := range taskIDs {
		deletionGuards.pingTasks[taskID] = struct{}{}
	}
	deletionGuards.Unlock()
}

func UnblockPingTaskWrites(taskIDs []uint) {
	deletionGuards.Lock()
	for _, taskID := range taskIDs {
		delete(deletionGuards.pingTasks, taskID)
	}
	deletionGuards.Unlock()
}

func PingTaskWritesBlocked(taskID uint) bool {
	deletionGuards.RLock()
	_, blocked := deletionGuards.pingTasks[taskID]
	deletionGuards.RUnlock()
	return blocked
}

func BlockPingAssignmentWrites(assignments []PingAssignment) {
	deletionGuards.Lock()
	for _, assignment := range assignments {
		if assignment.Client != "" && assignment.TaskID != 0 {
			deletionGuards.pingAssignments[assignment] = struct{}{}
			deletionGuards.pingAssignmentEpochs[assignment]++
		}
	}
	deletionGuards.Unlock()
}

func UnblockPingAssignmentWrites(assignments []PingAssignment) {
	deletionGuards.Lock()
	for _, assignment := range assignments {
		delete(deletionGuards.pingAssignments, assignment)
	}
	deletionGuards.Unlock()
}

func PingAssignmentWritesBlocked(assignment PingAssignment) bool {
	deletionGuards.RLock()
	_, blocked := deletionGuards.pingAssignments[assignment]
	deletionGuards.RUnlock()
	return blocked
}

func bumpPingAssignmentEpochs(assignments map[PingAssignment]struct{}) {
	deletionGuards.Lock()
	for assignment := range assignments {
		deletionGuards.pingAssignmentEpochs[assignment]++
	}
	deletionGuards.Unlock()
}

func bumpPingTaskEpochs(taskIDs []uint) {
	deletionGuards.Lock()
	for _, taskID := range taskIDs {
		if taskID != 0 {
			deletionGuards.pingTaskEpochs[taskID]++
		}
	}
	deletionGuards.Unlock()
}

func bumpPingClearEpoch() {
	deletionGuards.Lock()
	deletionGuards.pingClearEpoch++
	deletionGuards.Unlock()
}

func capturePingWriteEpoch(rec models.PingRecord) (pingWriteEpoch, bool) {
	assignment := PingAssignment{Client: rec.Client, TaskID: rec.TaskId}
	deletionGuards.RLock()
	defer deletionGuards.RUnlock()
	if _, blocked := deletionGuards.entities[rec.Client]; blocked {
		return pingWriteEpoch{}, false
	}
	if _, blocked := deletionGuards.pingTasks[rec.TaskId]; blocked {
		return pingWriteEpoch{}, false
	}
	if _, blocked := deletionGuards.pingAssignments[assignment]; blocked {
		return pingWriteEpoch{}, false
	}
	return pingWriteEpoch{
		assignment: deletionGuards.pingAssignmentEpochs[assignment],
		task:       deletionGuards.pingTaskEpochs[rec.TaskId],
		clear:      deletionGuards.pingClearEpoch,
	}, true
}

func pingWriteEpochBlockedOrStaleLocked(rec models.PingRecord, epoch pingWriteEpoch) bool {
	assignment := PingAssignment{Client: rec.Client, TaskID: rec.TaskId}
	if _, blocked := deletionGuards.entities[rec.Client]; blocked {
		return true
	}
	if _, blocked := deletionGuards.pingTasks[rec.TaskId]; blocked {
		return true
	}
	if _, blocked := deletionGuards.pingAssignments[assignment]; blocked {
		return true
	}
	if deletionGuards.pingAssignmentEpochs[assignment] != epoch.assignment {
		return true
	}
	if deletionGuards.pingTaskEpochs[rec.TaskId] != epoch.task {
		return true
	}
	return deletionGuards.pingClearEpoch != epoch.clear
}

func filterAllowedPingRecords(items []queuedPingRecord) []queuedPingRecord {
	deletionGuards.RLock()
	defer deletionGuards.RUnlock()
	allowed := make([]queuedPingRecord, 0, len(items))
	for _, item := range items {
		if !pingWriteEpochBlockedOrStaleLocked(item.record, item.epoch) {
			allowed = append(allowed, item)
		}
	}
	return allowed
}
