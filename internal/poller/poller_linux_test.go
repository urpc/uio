//go:build linux

package poller

import (
	"errors"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestCloseReleasesEveryWaiter runs a shared control wake first, so every
// waiter observes and drains it, and then blocks them again before closing.
// Each waiter must be released on its own descriptor: the shared wakefd a
// waiter consumed cannot be relied on to release the others.
func TestCloseReleasesEveryWaiter(t *testing.T) {
	for attempt := 0; attempt < 20; attempt++ {
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		const waiters = 4
		var woke sync.WaitGroup
		for i := 0; i < waiters; i++ {
			batch := &Batch{}
			out := make([]Event, 8)
			woke.Add(1)
			go func() {
				defer woke.Done()
				for {
					_, _ = p.WaitBatch(batch, out, -1)
					if p.Closed() {
						return
					}
				}
			}()
		}
		// Let every waiter block, then run one shared wake round: each of
		// them returns, drains the shared descriptor, and blocks again.
		time.Sleep(50 * time.Millisecond)
		_ = p.Wake()
		time.Sleep(50 * time.Millisecond)
		_ = p.Close(nil)

		done := make(chan struct{})
		go func() { woke.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("attempt %d: Close parked a waiter", attempt)
		}
		p.release()
	}
}

// A waiter that reaches WaitBatch after Close must leave the descriptors to
// the waiters still registered. Close wakes each of those on its private
// eventfd; closing that eventfd before the waiter collects the event takes
// the event out of epoll, and the waiter sleeps for good. The shared data
// poller meets this when one waiter starts late and Events closes at once.
func TestLateWaiterLeavesDescriptorsToRegisteredWaiters(t *testing.T) {
	for attempt := 0; attempt < 20; attempt++ {
		p, err := New()
		if err != nil {
			t.Fatal(err)
		}
		returned := make(chan struct{})
		waitErr := make(chan error, 1)
		go func() {
			var batch Batch
			events := make([]Event, 8)
			for {
				_, err := p.WaitBatch(&batch, events, -1)
				if err != nil || p.Closed() {
					waitErr <- err
					close(returned)
					return
				}
				// EINTR (e.g. Go async preemption SIGURG) returns (0, nil)
				// while open; re-enter as real event loops do.
			}
		}()
		// The waiter registers before it enters the kernel. One that returned
		// first met an error where it registers — no descriptor for its wake
		// eventfd, say — and no close can ever release it, so waiting for its
		// registration without a bound would hang instead of failing.
		deadline := time.Now().Add(5 * time.Second)
		registered := 0
		for registered == 0 {
			p.mu.Lock()
			registered = p.waiters
			p.mu.Unlock()
			if registered != 0 {
				break
			}
			select {
			case <-returned:
				err := <-waitErr
				_ = p.Close(nil)
				if errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENFILE) {
					t.Skipf("attempt %d: no descriptor for the waiter's wake event: %v", attempt, err)
				}
				t.Fatalf("attempt %d: the waiter returned before registering: %v", attempt, err)
			default:
			}
			if time.Now().After(deadline) {
				_ = p.Close(nil)
				t.Fatalf("attempt %d: no waiter registered in %v", attempt, 5*time.Second)
			}
			time.Sleep(10 * time.Microsecond)
		}
		// Let the registered waiter block in epoll_wait.
		time.Sleep(100 * time.Microsecond)
		_ = p.Close(nil)
		if _, err := p.WaitBatch(&Batch{}, make([]Event, 8), -1); err != nil {
			t.Fatalf("attempt %d: late WaitBatch: %v", attempt, err)
		}
		select {
		case <-returned:
			// A waiter woken by the close reports no error, as the late one
			// above does.
			if err := <-waitErr; err != nil {
				t.Fatalf("attempt %d: the registered waiter returned %v", attempt, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("attempt %d: the waiter registered before Close never returned", attempt)
		}
	}
}

// TestParkDuplicateIsCloseOnExec pins that the parked wait's duplicated epoll
// descriptor cannot leak into a child process: a plain dup clears FD_CLOEXEC,
// and re-setting the flag afterwards would leave a fork/exec window.
func TestParkDuplicateIsCloseOnExec(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close(nil)
	batch := &Batch{}
	p.mountPark(batch)
	if batch.parkFile == nil {
		t.Fatal("park was not mounted")
	}
	defer batch.parkFile.Close()
	flags, err := unix.FcntlInt(batch.parkFile.Fd(), unix.F_GETFD, 0)
	if err != nil {
		t.Fatal(err)
	}
	if flags&unix.FD_CLOEXEC == 0 {
		t.Fatal("parked epoll duplicate is not close-on-exec")
	}
}
