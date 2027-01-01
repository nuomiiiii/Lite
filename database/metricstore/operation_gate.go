package metricstore

import (
	"context"

	"golang.org/x/sync/semaphore"
)

// storeOperationGate keeps an active Store stable while allowing regular
// report writes, compaction, and inspection to proceed together. Store
// replacement and physical maintenance take the whole gate exclusively.
type storeOperationGate struct {
	semaphore *semaphore.Weighted
}

const storeOperationGateWeight int64 = 1024

func newStoreOperationGate() *storeOperationGate {
	return &storeOperationGate{semaphore: semaphore.NewWeighted(storeOperationGateWeight)}
}

func (g *storeOperationGate) Acquire(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return g.semaphore.Acquire(ctx, storeOperationGateWeight)
}

func (g *storeOperationGate) TryAcquire() bool {
	return g.semaphore.TryAcquire(storeOperationGateWeight)
}

func (g *storeOperationGate) Release() {
	g.semaphore.Release(storeOperationGateWeight)
}

func (g *storeOperationGate) AcquireShared(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return g.semaphore.Acquire(ctx, 1)
}

func (g *storeOperationGate) ReleaseShared() {
	g.semaphore.Release(1)
}
