package writecontrol

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestControlNilAndInexactLifecycle(t *testing.T) {
	var nilCtrl *Control
	if nilCtrl.Inexact() {
		t.Fatal("nil control reported inexact")
	}
	if got := nilCtrl.OutboundLimit(); got != 0 {
		t.Fatalf("nil control outbound limit = %d, want 0", got)
	}
	nilCtrl.Watch(func(int) { t.Fatal("nil control ran watcher") })
	nilCtrl.Notify(10)

	exact := New(false)
	if exact.Inexact() {
		t.Fatal("exact control reported inexact")
	}
	if got := exact.OutboundLimit(); got != 0 {
		t.Fatalf("default control outbound limit = %d, want 0", got)
	}
	exact.Notify(4)
	exact.Watch(nil)

	inexact := New(true)
	if !inexact.Inexact() {
		t.Fatal("inexact control did not report inexact")
	}

	bounded := NewWithLimit(true, 64<<10)
	if !bounded.Inexact() {
		t.Fatal("bounded control did not report inexact")
	}
	if got := bounded.OutboundLimit(); got != 64<<10 {
		t.Fatalf("bounded control outbound limit = %d, want %d", got, 64<<10)
	}

	clamped := NewWithLimit(false, -128)
	if got := clamped.OutboundLimit(); got != 0 {
		t.Fatalf("negative limit control = %d, want 0", got)
	}
}

func TestControlConcurrentWatchAndNotify(t *testing.T) {
	ctrl := New(false)
	var hits atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctrl.Watch(func(n int) { hits.Add(int64(n)) })
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				ctrl.Notify(1)
			}
		}()
	}
	wg.Wait()
	hits.Store(0)
	ctrl.Notify(1)
	if got := hits.Load(); got != 8 {
		t.Fatalf("watchers invoked = %d, want 8", got)
	}
}
