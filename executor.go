/*
 * Copyright 2024 the urpc project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      https://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package uio

import (
	"runtime"

	"github.com/urpc/uio/internal/shardpool"
)

// NewExecutor returns an Executor backed by the sharded worker pool uio runs
// its own connection turns on: a task queues on the shard its ShardKey picks
// and stays on that shard's workers, a backlog brings in more workers, and a
// task that runs long or blocks costs its shard one worker while the rest keep
// running. procs <= 0 uses GOMAXPROCS.
//
// It suits scheduling application work that may block — a uhttp handler run off
// the connection turn (Options.Executor), for instance — with the same elastic,
// affinity-aware scheduling as the transport. Give the work a stable ShardKey
// per connection to keep one connection's tasks on one CPU. Tasks run off-turn
// (the turn mark is a connection turn's own concern, not the scheduler's), so
// they may block without holding up a connection's I/O.
//
// Excess workers park while idle and exit after a quiet period, while one
// parked worker per active shard (and the idle-reaping janitor once started)
// remain for the pool's lifetime; share one Executor across the servers that
// use it.
func NewExecutor(procs int) Executor {
	if procs <= 0 {
		procs = runtime.GOMAXPROCS(0)
	}
	pool := shardpool.New[IOTask](procs, executorShardCapacity, IOTask.ShardKey, IOTask.RunTask)
	return &shardExecutor{pool: pool}
}

// executorShardCapacity bounds one shard's queued tasks; a task past it runs on
// a goroutine of its own rather than waiting (see shardpool.Pool.Submit).
const executorShardCapacity = 256

type shardExecutor struct {
	pool *shardpool.Pool[IOTask]
}

func (e *shardExecutor) Submit(task IOTask) bool {
	// The pool runs every task exactly once, on a shard worker or, past the
	// queue bound, an overflow goroutine; none is refused.
	e.pool.Submit(task)
	return true
}

func (e *shardExecutor) SubmitBatch(tasks []IOTask) int {
	e.pool.SubmitBatch(tasks)
	return len(tasks)
}
