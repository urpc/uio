package shardpool

import (
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"
)

// Every phase crosses both tier thresholds with simultaneous lifecycle calls.
// In particular, a late first split/merge must not undo the second one.
func TestConcurrentKeyLifecyclesEndAtCorrectTier(t *testing.T) {
	const base, workers, perWorker, rounds = 4, 16, 256, 16
	pool := New(base, 2, taskKey, func(*task) {})
	defer pool.Stop()
	parallel := func(change func()) {
		var group sync.WaitGroup
		start := make(chan struct{})
		for range workers {
			group.Add(1)
			go func() {
				defer group.Done()
				<-start
				for range perWorker {
					change()
				}
			}()
		}
		close(start)
		group.Wait()
	}
	for round := range rounds {
		parallel(pool.AddKey)
		if got := pool.keys.Load(); got != workers*perWorker {
			t.Fatalf("round %d after grow: keys=%d", round, got)
		}
		if got := pool.active.Load(); got != 4*base {
			t.Fatalf("round %d after grow: active=%d, want %d", round, got, 4*base)
		}
		parallel(pool.RemoveKey)
		if got := pool.keys.Load(); got != 0 {
			t.Fatalf("round %d after shrink: keys=%d", round, got)
		}
		if got := pool.active.Load(); got != base {
			t.Fatalf("round %d after shrink: active=%d, want %d", round, got, base)
		}
	}
}

func TestHigherTierQueuesAllocateLazilyAndIsolateHeader(t *testing.T) {
	var p Pool[*task]
	activeLine := unsafe.Offsetof(p.active) / cacheLineSize
	keysLine := unsafe.Offsetof(p.keys) / cacheLineSize
	if activeLine == keysLine {
		t.Fatalf("active (offset %d) and keys (offset %d) share a cache line",
			unsafe.Offsetof(p.active), unsafe.Offsetof(p.keys))
	}

	const base = 4
	var ran atomic.Int64
	pool := New(base, 8, taskKey, func(*task) { ran.Add(1) })
	defer pool.Stop()

	for i := range base {
		if len(pool.shards[i].slots) != 8 {
			t.Fatalf("base shard %d slots = %d, want 8", i, len(pool.shards[i].slots))
		}
	}
	for i := base; i < 4*base; i++ {
		if pool.shards[i].slots != nil {
			t.Fatalf("higher-tier shard %d eagerly allocated %d slots", i, len(pool.shards[i].slots))
		}
	}

	// Grow through both split thresholds while submitting concurrently, then
	// shrink back to base and verify every submitted task completes.
	const submitters = 8
	const tasksEach = 200
	var wg sync.WaitGroup
	wg.Add(submitters + 1)
	go func() {
		defer wg.Done()
		for range base * SplitKeysPerShard4 {
			pool.AddKey()
		}
		for range base * SplitKeysPerShard4 {
			pool.RemoveKey()
		}
	}()
	for s := range submitters {
		go func(id int) {
			defer wg.Done()
			for i := range tasksEach {
				pool.Submit(&task{key: uint32(id*tasksEach + i)})
			}
		}(s)
	}
	wg.Wait()
	pool.Stop()
	if got, want := ran.Load(), int64(submitters*tasksEach); got != want {
		t.Fatalf("ran %d tasks, want %d", got, want)
	}
	if got := pool.everActive.Load(); got != 4*base {
		t.Fatalf("everActive = %d, want %d", got, 4*base)
	}
}
