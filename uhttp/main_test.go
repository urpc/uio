package uhttp

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMain mirrors Go's net/http/main_test.go: once all tests pass, verify no
// server loops, coarse clock, handlers, or client transport goroutines leaked.
func TestMain(m *testing.M) {
	v := m.Run()
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	if v == 0 && !testing.Short() && !runningBenchOrFuzz() && goroutineLeaked() {
		os.Exit(1)
	}
	os.Exit(v)
}

func runningBenchOrFuzz() bool {
	for _, name := range []string{"test.bench", "test.fuzz"} {
		if f := flag.Lookup(name); f != nil && f.Value.String() != "" {
			return true
		}
	}
	return false
}

func interestingGoroutines() []string {
	buf := make([]byte, 2<<20)
	buf = buf[:runtime.Stack(buf, true)]
	var gs []string
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		_, stack, _ := strings.Cut(g, "\n")
		stack = strings.TrimSpace(stack)
		if stack == "" ||
			strings.Contains(stack, "testing.Main(") ||
			strings.Contains(stack, "testing.(*M).") ||
			strings.Contains(stack, "created by testing.RunTests") ||
			strings.Contains(stack, "interestingGoroutines") ||
			strings.Contains(stack, "runtime.goexit") && !strings.Contains(stack, "\n") ||
			strings.Contains(stack, "created by runtime.gc") ||
			strings.Contains(stack, "runtime.MHeap_Scavenger") ||
			strings.Contains(stack, "os/signal.signal_recv") ||
			// Package-wide shared defaultPool parked workers and idle reaper intentionally
			// live for the process lifetime; an active worker stuck in a handler is still caught.
			(strings.Contains(stack, "internal/shardpool.(*worker[") && strings.Contains(stack, ").park(")) ||
			strings.Contains(stack, "internal/shardpool.(*Pool[") && strings.Contains(stack, ").retireIdleWorkers(") {
			continue
		}
		gs = append(gs, stack)
	}
	slices.Sort(gs)
	return gs
}

func goroutineLeaked() bool {
	deadline := time.Now().Add(2 * time.Second)
	for {
		gs := interestingGoroutines()
		if len(gs) == 0 {
			return false
		}
		if time.Now().After(deadline) {
			fmt.Fprintf(os.Stderr, "uhttp: TestMain detected %d leaked goroutine(s):\n", len(gs))
			for i, stack := range gs {
				fmt.Fprintf(os.Stderr, "--- leaked goroutine %d ---\n%s\n", i+1, stack)
			}
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
}
