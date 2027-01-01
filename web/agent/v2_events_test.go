package agent

import (
	"testing"
	"time"

	"github.com/nuomiiiii/lite/database/metricstore"
	v2 "github.com/nuomiiiii/lite/protocol/v2"
)

func TestRemoveMCPWorkEventsByLeaseIDLeavesOtherGrantsAndCancels(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
	})

	EnqueueV2Event("node-a", v2.MethodAgentMCPExec, v2.MCPExecParams{TaskID: "keep-me", LeaseID: "lease-a"})
	EnqueueV2Event("node-a", v2.MethodAgentMCPFile, v2.MCPFileParams{TaskID: "drop-file", LeaseID: "lease-b"})
	EnqueueV2Event("node-a", v2.MethodAgentMCPCancel, v2.MCPCancelParams{OperationID: "op", LeaseID: "lease-b"})
	EnqueueV2Event("node-b", v2.MethodAgentMCPExec, v2.MCPExecParams{TaskID: "drop-exec", LeaseID: "lease-b"})

	removed := RemoveMCPWorkEventsByLeaseID("lease-b")
	if len(removed) != 2 {
		t.Fatalf("removed = %d, want 2: %+v", len(removed), removed)
	}
	leftA := TakeV2Events("node-a", nil, 16)
	if len(leftA) != 2 {
		t.Fatalf("node-a remaining = %#v", leftA)
	}
	methods := map[string]bool{}
	for _, event := range leftA {
		methods[event.Method] = true
	}
	if !methods[v2.MethodAgentMCPExec] || !methods[v2.MethodAgentMCPCancel] {
		t.Fatalf("cancel for the edited grant and unrelated exec must remain: %#v", leftA)
	}
	if left := TakeV2Events("node-b", nil, 16); len(left) != 0 {
		t.Fatalf("node-b exec for lease-b remained: %#v", left)
	}
}

func TestRemoveV2EventsByMethodsPreservesUnrelatedEvents(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
	})

	EnqueueV2Event("node-a", v2.MethodAgentExec, v2.ExecParams{TaskID: "task"})
	EnqueueV2Event("node-a", v2.MethodAgentRemote, v2.RemoteRequestParams{RequestID: "remote"})
	EnqueueV2Event("node-a", v2.MethodAgentPing, v2.PingParams{TaskID: 7})
	EnqueueV2Event("node-b", v2.MethodAgentExec, v2.ExecParams{TaskID: "other"})

	RemoveV2EventsByMethods("node-a", v2.MethodAgentExec, v2.MethodAgentRemote)
	events := TakeV2Events("node-a", nil, 16)
	if len(events) != 1 || events[0].Method != v2.MethodAgentPing {
		t.Fatalf("node-a events after protection = %#v", events)
	}
	other := TakeV2Events("node-b", nil, 16)
	if len(other) != 1 || other[0].Method != v2.MethodAgentExec {
		t.Fatalf("unrelated node events changed = %#v", other)
	}
}

func TestRemoveAllV2EventsByMethodsClearsEveryQueue(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
	})

	EnqueueV2Event("node-a", v2.MethodAgentExec, v2.ExecParams{TaskID: "task"})
	EnqueueV2Event("node-b", v2.MethodAgentRemote, v2.RemoteRequestParams{RequestID: "remote"})
	EnqueueV2Event("node-b", v2.MethodAgentPing, v2.PingParams{TaskID: 3})
	RemoveAllV2EventsByMethods(v2.MethodAgentExec, v2.MethodAgentRemote)
	if events := TakeV2Events("node-a", nil, 16); len(events) != 0 {
		t.Fatalf("node-a remote events remained: %#v", events)
	}
	if events := TakeV2Events("node-b", nil, 16); len(events) != 1 || events[0].Method != v2.MethodAgentPing {
		t.Fatalf("node-b events = %#v", events)
	}
}

func TestRemoteEventsExpireWithin45Seconds(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
	})

	event := EnqueueV2Event("node-a", v2.MethodAgentRemote, v2.RemoteRequestParams{RequestID: "session-1"})
	if event.ID == "" {
		t.Fatal("remote event was not queued")
	}
	ttl := event.ExpiresAt.Sub(event.CreatedAt)
	if ttl != pendingRemoteEventTTL {
		t.Fatalf("remote event ttl = %s, want %s", ttl, pendingRemoteEventTTL)
	}
}

func TestRemoveV2RemoteRequestDropsQueuedEvent(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
	})

	EnqueueV2Event("node-a", v2.MethodAgentRemote, v2.RemoteRequestParams{RequestID: "session-1"})
	EnqueueV2Event("node-a", v2.MethodAgentRemote, v2.RemoteRequestParams{RequestID: "session-2"})
	RemoveV2RemoteRequest("node-a", "session-1")
	events := TakeV2Events("node-a", nil, 16)
	if len(events) != 1 {
		t.Fatalf("queued remote events = %#v", events)
	}
	var params v2.RemoteRequestParams
	if err := bindV2EventParams(events[0].Params, &params); err != nil || params.RequestID != "session-2" {
		t.Fatalf("remaining remote request = %+v %v", params, err)
	}
}

func TestRemoveV2EventQueueClearsOnlyDeletedClient(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
	})

	EnqueueV2Event("node-a", v2.MethodAgentExec, v2.ExecParams{TaskID: "task-a"})
	EnqueueV2Event("node-b", v2.MethodAgentExec, v2.ExecParams{TaskID: "task-b"})
	RemoveV2EventQueue("node-a")
	metricstore.BlockEntityWrites("node-a")
	t.Cleanup(func() { metricstore.UnblockEntityWrites("node-a") })
	if event := EnqueueV2Event("node-a", v2.MethodAgentExec, v2.ExecParams{TaskID: "late"}); event.ID != "" {
		t.Fatalf("blocked node accepted late event: %#v", event)
	}

	if events := TakeV2Events("node-a", nil, 16); len(events) != 0 {
		t.Fatalf("deleted node events = %#v", events)
	}
	if events := TakeV2Events("node-b", nil, 16); len(events) != 1 {
		t.Fatalf("unrelated node events = %#v", events)
	}
}

func TestConfigEventsCoalesceToLatestRevisionPerNode(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
	})

	EnqueueV2Event("node-a", v2.MethodAgentConfig, v2.ConfigParams{Revision: 1})
	latest := EnqueueV2Event("node-a", v2.MethodAgentConfig, v2.ConfigParams{Revision: 2})
	EnqueueV2Event("node-a", v2.MethodAgentExec, v2.ExecParams{TaskID: "keep"})
	EnqueueV2Event("node-b", v2.MethodAgentConfig, v2.ConfigParams{Revision: 7})

	events := TakeV2Events("node-a", nil, 16)
	if len(events) != 2 || events[0].ID != latest.ID || events[0].Method != v2.MethodAgentConfig || events[1].Method != v2.MethodAgentExec {
		t.Fatalf("node-a coalesced events = %#v", events)
	}
	var config v2.ConfigParams
	if err := bindV2EventParams(events[0].Params, &config); err != nil || config.Revision != 2 {
		t.Fatalf("latest config = %+v, %v", config, err)
	}
	other := TakeV2Events("node-b", nil, 16)
	if len(other) != 1 || other[0].Method != v2.MethodAgentConfig {
		t.Fatalf("node-b config changed = %#v", other)
	}
}

func TestOfflineConfigQueueKeepsOnlyNewestRevisionAcrossRepeatedSaves(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
	})

	for revision := uint64(1); revision <= 25; revision++ {
		EnqueueV2Event("offline-node", v2.MethodAgentConfig, v2.ConfigParams{Revision: revision})
	}

	events := TakeV2Events("offline-node", nil, v2EventQueueLimit)
	if len(events) != 1 || events[0].Method != v2.MethodAgentConfig {
		t.Fatalf("offline config queue = %#v, want one config event", events)
	}
	var config v2.ConfigParams
	if err := bindV2EventParams(events[0].Params, &config); err != nil || config.Revision != 25 {
		t.Fatalf("queued config = %+v, %v; want revision 25", config, err)
	}
}

func TestEnqueueV2EventRefusesWhenQueueIsFullOfExec(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
	})

	for i := 0; i < v2EventQueueLimit; i++ {
		event := EnqueueV2Event("node-full", v2.MethodAgentExec, v2.ExecParams{TaskID: "task-" + itoa(i)})
		if event.ID == "" {
			t.Fatalf("exec %d was not queued", i)
		}
	}
	if event := EnqueueV2Event("node-full", v2.MethodAgentExec, v2.ExecParams{TaskID: "overflow"}); event.ID != "" {
		t.Fatal("queue accepted an exec after it was full")
	}
	if event := EnqueueV2Event("node-full", v2.MethodAgentRemote, v2.RemoteRequestParams{RequestID: "late"}); event.ID != "" {
		t.Fatal("queue dropped exec events to enqueue remote")
	}
	events := TakeV2Events("node-full", nil, v2EventQueueLimit+1)
	if len(events) != v2EventQueueLimit {
		t.Fatalf("queued events = %d, want %d", len(events), v2EventQueueLimit)
	}
}

func TestConfigStillCoalescesWhenQueueIsOtherwiseFull(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
	})

	EnqueueV2Event("node-a", v2.MethodAgentConfig, v2.ConfigParams{Revision: 1})
	for i := 0; i < v2EventQueueLimit-1; i++ {
		EnqueueV2Event("node-a", v2.MethodAgentExec, v2.ExecParams{TaskID: "task-" + itoa(i)})
	}
	latest := EnqueueV2Event("node-a", v2.MethodAgentConfig, v2.ConfigParams{Revision: 9})
	if latest.ID == "" {
		t.Fatal("coalesced config was refused")
	}
	events := TakeV2Events("node-a", nil, v2EventQueueLimit)
	if len(events) != v2EventQueueLimit {
		t.Fatalf("events = %d, want %d", len(events), v2EventQueueLimit)
	}
}

func TestRemoveAllRemoteEventsAlsoClearsQueuedExec(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
	})

	EnqueueV2Event("node-a", v2.MethodAgentExec, v2.ExecParams{TaskID: "keep"})
	EnqueueV2Event("node-a", v2.MethodAgentRemote, v2.RemoteRequestParams{RequestID: "drop"})
	EnqueueV2Event("node-a", v2.MethodAgentPing, v2.PingParams{TaskID: 9})
	removed := RemoveAllV2EventsByMethods(v2.MethodAgentRemote, v2.MethodAgentExec)
	if len(removed) != 2 {
		t.Fatalf("removed = %#v", removed)
	}
	events := TakeV2Events("node-a", nil, 8)
	if len(events) != 1 || events[0].Method != v2.MethodAgentPing {
		t.Fatalf("events after disabling remote = %#v", events)
	}
}

func TestDispatchV2ExecEventEnqueuesWithEventID(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
	})

	queued, notified := DispatchV2ExecEvent("node-exec", v2.ExecParams{TaskID: "task-1", Command: "hostname"})
	if !queued {
		t.Fatal("exec event was not queued")
	}
	if notified {
		t.Fatal("offline node was treated as websocket-notified")
	}
	events := TakeV2Events("node-exec", nil, 8)
	if len(events) != 1 || events[0].ID == "" || events[0].Method != v2.MethodAgentExec {
		t.Fatalf("queued exec = %#v", events)
	}
}

func TestSweepExpiredExecEventsPersistDeliveryTimeout(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
		SetExpiredV2ExecHandler(nil)
	})

	var gotUUID, gotTask string
	SetExpiredV2ExecHandler(func(uuid, taskID string) {
		gotUUID = uuid
		gotTask = taskID
	})
	event := EnqueueV2Event("node-timeout", v2.MethodAgentExec, v2.ExecParams{TaskID: "task-late", Command: "true"})
	if event.ID == "" {
		t.Fatal("exec event was not queued")
	}
	v2EventMu.Lock()
	q := v2EventQueues["node-timeout"]
	q.events[0].ExpiresAt = time.Now().UTC().Add(-time.Second)
	v2EventMu.Unlock()
	SweepExpiredV2Events()
	if gotUUID != "node-timeout" || gotTask != "task-late" {
		t.Fatalf("expired exec handler uuid=%q task=%q", gotUUID, gotTask)
	}
	if events := TakeV2Events("node-timeout", nil, 8); len(events) != 0 {
		t.Fatalf("expired exec remained queued: %#v", events)
	}
}

func TestRemoveV2EventsByTaskIDDropsMatchingMCPExec(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
	})

	keep := EnqueueV2Event("node-mcp", v2.MethodAgentMCPExec, v2.MCPExecParams{TaskID: "op_keep", Command: "true"})
	drop := EnqueueV2Event("node-mcp", v2.MethodAgentMCPExec, v2.MCPExecParams{TaskID: "op_drop", Command: "true"})
	if keep.ID == "" || drop.ID == "" {
		t.Fatal("mcp exec events were not queued")
	}
	RemoveV2EventsByTaskID("node-mcp", "op_drop")
	events := TakeV2Events("node-mcp", nil, 8)
	if len(events) != 1 || MCPTaskID(events[0]) != "op_keep" {
		t.Fatalf("queued after remove = %#v", events)
	}
}

func TestEnqueueMCPEventTTLFollowsOperationDeadline(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
	})

	deadline := time.Now().UTC().Add(2 * time.Second)
	event := EnqueueV2Event("node-ttl", v2.MethodAgentMCPFile, v2.MCPFileParams{
		TaskID:            "op_ttl",
		OperationDeadline: deadline,
	})
	if event.ID == "" {
		t.Fatal("mcp file event was not queued")
	}
	ttl := event.ExpiresAt.Sub(event.CreatedAt)
	if ttl < time.Second || ttl > 3*time.Second {
		t.Fatalf("mcp event ttl = %s, want around 2s", ttl)
	}
}

func TestMCPTransferV2EventLifecycle(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
		SetExpiredV2ExecHandler(nil)
	})

	deadline := time.Now().UTC().Add(2 * time.Second)
	ev1 := EnqueueV2Event("node-tr", v2.MethodAgentMCPTransfer, v2.MCPTransferParams{
		TaskID:            "op_tr_1",
		TransferID:        "tr_01",
		LeaseID:           "ls_a",
		OperationID:       "op_tr_1",
		OperationDeadline: deadline,
	})
	ev2 := EnqueueV2Event("node-tr", v2.MethodAgentMCPTransfer, v2.MCPTransferParams{
		TaskID:            "op_tr_2",
		TransferID:        "tr_02",
		LeaseID:           "ls_b",
		OperationID:       "op_tr_2",
		OperationDeadline: time.Now().UTC().Add(2 * time.Minute),
	})
	if ev1.ID == "" || ev2.ID == "" {
		t.Fatal("transfer events were not queued")
	}
	if ttl := ev1.ExpiresAt.Sub(ev1.CreatedAt); ttl < time.Second || ttl > 3*time.Second {
		t.Fatalf("transfer event ttl = %s, want around 2s", ttl)
	}
	if MCPTaskID(ev1) != "op_tr_1" || MCPEventLeaseID(ev1) != "ls_a" {
		t.Fatalf("task=%q lease=%q", MCPTaskID(ev1), MCPEventLeaseID(ev1))
	}

	// Remove by task ID drops ev1 only.
	RemoveV2EventsByTaskID("node-tr", "op_tr_1")
	removedByLease := RemoveMCPWorkEventsByLeaseID("ls_b")
	if len(removedByLease) != 1 || MCPTaskID(removedByLease[0].Event) != "op_tr_2" {
		t.Fatalf("RemoveMCPWorkEventsByLeaseID removed = %#v", removedByLease)
	}
	if left := TakeV2Events("node-tr", nil, 8); len(left) != 0 {
		t.Fatalf("expected empty queue, got %#v", left)
	}

	// Expired transfer event invokes expiredV2ExecHandler.
	var expiredUUID, expiredTask string
	SetExpiredV2ExecHandler(func(uuid, taskID string) {
		expiredUUID = uuid
		expiredTask = taskID
	})
	ev3 := EnqueueV2Event("node-tr", v2.MethodAgentMCPTransfer, v2.MCPTransferParams{
		TaskID:      "op_tr_exp",
		TransferID:  "tr_03",
		LeaseID:     "ls_c",
		OperationID: "op_tr_exp",
	})
	if ev3.ID == "" {
		t.Fatal("ev3 was not queued")
	}
	v2EventMu.Lock()
	v2EventQueues["node-tr"].events[0].ExpiresAt = time.Now().UTC().Add(-time.Second)
	v2EventMu.Unlock()
	SweepExpiredV2Events()
	if expiredUUID != "node-tr" || expiredTask != "op_tr_exp" {
		t.Fatalf("expired handler uuid=%q task=%q", expiredUUID, expiredTask)
	}
}

func TestEnqueueV2EventDeferredDelaysExpiredCallbackUntilInvoked(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
		SetExpiredV2ExecHandler(nil)
	})

	calls := 0
	var gotUUID, gotTask string
	SetExpiredV2ExecHandler(func(uuid, taskID string) {
		calls++
		gotUUID = uuid
		gotTask = taskID
	})

	first := EnqueueV2Event("node-defer", v2.MethodAgentExec, v2.ExecParams{TaskID: "task-old"})
	if first.ID == "" {
		t.Fatal("seed event failed")
	}
	v2EventMu.Lock()
	v2EventQueues["node-defer"].events[0].ExpiresAt = time.Now().UTC().Add(-time.Second)
	v2EventMu.Unlock()

	ev, flushExpired := EnqueueV2EventDeferred("node-defer", v2.MethodAgentExec, v2.ExecParams{TaskID: "task-new"})
	if ev.ID == "" {
		t.Fatal("deferred enqueue failed")
	}
	if calls != 0 {
		t.Fatalf("expired handler ran synchronously inside EnqueueV2EventDeferred: calls=%d", calls)
	}
	if flushExpired == nil {
		t.Fatal("expected non-nil flushExpired callback")
	}
	flushExpired()
	if calls != 1 || gotUUID != "node-defer" || gotTask != "task-old" {
		t.Fatalf("after flushExpired: calls=%d uuid=%q task=%q", calls, gotUUID, gotTask)
	}
}

func TestDispatchV2EventDeferredAndExecDeferredDelayExpiredCallback(t *testing.T) {
	v2EventMu.Lock()
	original := v2EventQueues
	v2EventQueues = make(map[string]*v2EventQueue)
	v2EventMu.Unlock()
	t.Cleanup(func() {
		v2EventMu.Lock()
		v2EventQueues = original
		v2EventMu.Unlock()
		SetExpiredV2ExecHandler(nil)
	})

	var expired []string
	SetExpiredV2ExecHandler(func(uuid, taskID string) {
		expired = append(expired, uuid+"/"+taskID)
	})

	// 1. DispatchV2EventDeferred delays expired callback until flushed.
	ev1 := EnqueueV2Event("node-defer-evt", v2.MethodAgentExec, v2.ExecParams{TaskID: "task-exp-1"})
	if ev1.ID == "" {
		t.Fatal("seed event 1 failed")
	}
	v2EventMu.Lock()
	v2EventQueues["node-defer-evt"].events[0].ExpiresAt = time.Now().UTC().Add(-time.Second)
	v2EventMu.Unlock()

	ok, flush1 := DispatchV2EventDeferred("node-defer-evt", v2.MethodAgentMCPCancel, v2.MCPCancelParams{OperationID: "op-1", LeaseID: "ls-1"})
	if !ok {
		t.Fatal("DispatchV2EventDeferred returned false")
	}
	if len(expired) != 0 {
		t.Fatalf("DispatchV2EventDeferred fired expired callback synchronously: %v", expired)
	}
	if flush1 == nil {
		t.Fatal("expected non-nil flush callback from DispatchV2EventDeferred")
	}
	flush1()
	if len(expired) != 1 || expired[0] != "node-defer-evt/task-exp-1" {
		t.Fatalf("after flush1: expired=%v", expired)
	}

	// 2. DispatchV2ExecEventDeferred delays expired callback until flushed.
	ev2 := EnqueueV2Event("node-defer-exec", v2.MethodAgentExec, v2.ExecParams{TaskID: "task-exp-2"})
	if ev2.ID == "" {
		t.Fatal("seed event 2 failed")
	}
	v2EventMu.Lock()
	v2EventQueues["node-defer-exec"].events[0].ExpiresAt = time.Now().UTC().Add(-time.Second)
	v2EventMu.Unlock()

	queued, notified, flush2 := DispatchV2ExecEventDeferred("node-defer-exec", v2.ExecParams{TaskID: "task-new", Command: "true"})
	if !queued || notified {
		t.Fatalf("DispatchV2ExecEventDeferred queued=%v notified=%v, want true/false", queued, notified)
	}
	if len(expired) != 1 {
		t.Fatalf("DispatchV2ExecEventDeferred fired expired callback synchronously: %v", expired)
	}
	if flush2 == nil {
		t.Fatal("expected non-nil flush callback from DispatchV2ExecEventDeferred")
	}
	flush2()
	if len(expired) != 2 || expired[1] != "node-defer-exec/task-exp-2" {
		t.Fatalf("after flush2: expired=%v", expired)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
