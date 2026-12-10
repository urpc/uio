package shardpool

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestBorrowReservesQuotaForHealthyShards reproduces H2: when shard 0 saturates
// with blocking tasks (> 2*MaxWorkers) that depend on work dispatched to shard 1,
// borrow() must not strip shard 1 of its entire MaxWorkers quota and starve or
// deadlock shard 1's own queue.
func TestBorrowReservesQuotaForHealthyShards(t *testing.T) {
	const blockers = MaxWorkers*2 + 32
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }

	var blockedRunning atomic.Int32
	var doneBlockers atomic.Int32
	shard1Done := make(chan struct{}, 8)

	pool := New(2, 0, taskKey, func(one *task) {
		if one.key == 0 {
			blockedRunning.Add(1)
			<-release
			doneBlockers.Add(1)
			return
		}
		// Task on shard 1 unblocks shard 0's blocked tasks (loopback dependency).
		unblock()
		select {
		case shard1Done <- struct{}{}:
		default:
		}
	})
	defer func() {
		unblock()
		pool.Stop()
	}()

	for range blockers {
		pool.Submit(&task{key: 0})
	}

	// Wait briefly for shard 0 to exhaust its own workers and borrow aggressively.
	deadline := time.Now().Add(300 * time.Millisecond)
	for int(blockedRunning.Load()) < MaxWorkers*2-homeReserveTestHint && time.Now().Before(deadline) {
		if pool.starving.Load() {
			break
		}
		time.Sleep(500 * time.Microsecond)
	}

	// Submit independent work to shard 1 that unblocks shard 0.
	pool.Submit(&task{key: 1})

	select {
	case <-shard1Done:
	case <-time.After(1500 * time.Millisecond):
		t.Fatalf("shard 1 starved/deadlocked after shard 0 borrowed workers (blockedRunning=%d, s0.live=%d, s1.live=%d)",
			blockedRunning.Load(), pool.shards[0].liveWorkers(), pool.shards[1].liveWorkers())
	}

	waitFor(t, "all blocked tasks to finish", func() bool {
		return doneBlockers.Load() == blockers
	})
}

const homeReserveTestHint = 64
