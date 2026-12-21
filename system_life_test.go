package grain

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

// setPhase is test-only; production transitions must go through beginStart,
// commitStart, beginShutdown, and finishStop.
func (l *systemLifecycle) setPhase(next systemPhase) {
	l.mu.Lock()
	l.setPhaseLocked(next)
	l.mu.Unlock()
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestSystemLifecycleMilestoneChannels(t *testing.T) {
	t.Run("normal run then shutdown", func(t *testing.T) {
		l := newSystemLifecycle()
		startup, err := l.beginStart(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if l.current() != systemStarting || isClosed(l.stopping) || isClosed(l.done) {
			t.Fatal("channels closed prematurely during startup")
		}
		initialized := make(chan struct{})
		if err := l.commitStart(startup, nil, initialized); err != nil {
			t.Fatal(err)
		}
		if l.current() != systemRunning || isClosed(l.stopping) || isClosed(l.done) {
			t.Fatal("channels closed prematurely in running phase")
		}

		runCleanup, providerStarted := l.beginShutdown(nil)
		if !runCleanup || !providerStarted {
			t.Fatalf("beginShutdown = (%v, %v), want (true, true)", runCleanup, providerStarted)
		}
		if l.current() != systemDraining || !isClosed(l.stopping) || isClosed(l.done) {
			t.Fatal("draining must close stopping while keeping done open")
		}

		// Idempotent second shutdown request.
		if runCleanup, providerStarted := l.beginShutdown(nil); runCleanup || providerStarted {
			t.Fatalf("second beginShutdown = (%v, %v), want (false, false)", runCleanup, providerStarted)
		}

		wantErr := errors.New("cleanup err")
		l.finishStop(wantErr)
		if l.current() != systemStopped || !isClosed(l.stopping) || !isClosed(l.done) {
			t.Fatal("stopped must close done")
		}
		if err := l.waitDone(t.Context()); !errors.Is(err, wantErr) {
			t.Fatalf("waitDone = %v, want %v", err, wantErr)
		}
	})

	t.Run("shutdown cancels starting without double close on commitStart", func(t *testing.T) {
		l := newSystemLifecycle()
		startup, err := l.beginStart(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		runCleanup, providerStarted := l.beginShutdown(nil)
		if runCleanup || providerStarted {
			t.Fatalf("beginShutdown during start = (%v, %v), want (false, false)", runCleanup, providerStarted)
		}
		if l.current() != systemStopping || !isClosed(l.stopping) || isClosed(l.done) {
			t.Fatal("shutdown during start must enter stopping and close stopping channel")
		}
		if !errors.Is(context.Cause(startup), ErrSystemStopping) {
			t.Fatalf("startup cause = %v, want ErrSystemStopping", context.Cause(startup))
		}

		initialized := make(chan struct{})
		if err := l.commitStart(startup, nil, initialized); !errors.Is(err, ErrSystemStopping) {
			t.Fatalf("commitStart = %v, want ErrSystemStopping", err)
		}
		if l.current() != systemStopping || !isClosed(l.stopping) || isClosed(l.done) {
			t.Fatal("commitStart must stay in stopping with done still open")
		}
		l.finishStop(nil)
		if l.current() != systemStopped || !isClosed(l.done) {
			t.Fatal("finishStop must close done")
		}
	})

	t.Run("direct jump to stopped closes both channels", func(t *testing.T) {
		l := newSystemLifecycle()
		l.setPhase(systemStopped)
		if !isClosed(l.stopping) || !isClosed(l.done) {
			t.Fatal("direct transition to stopped must close both stopping and done")
		}
	})

	t.Run("finishStop preserves first error under concurrent waitDone", func(t *testing.T) {
		l := newSystemLifecycle()
		firstErr := errors.New("first stop error")
		secondErr := errors.New("second stop error")

		var wg sync.WaitGroup
		const waiters = 8
		results := make(chan error, waiters)
		for range waiters {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results <- l.waitDone(t.Context())
			}()
		}

		l.finishStop(firstErr)
		l.finishStop(secondErr)
		wg.Wait()
		close(results)

		for err := range results {
			if !errors.Is(err, firstErr) {
				t.Fatalf("waitDone = %v, want %v", err, firstErr)
			}
		}
		if err := l.waitDone(t.Context()); !errors.Is(err, firstErr) {
			t.Fatalf("post-stop waitDone = %v, want %v", err, firstErr)
		}
	})

	t.Run("concurrent beginShutdown and commitStart runs cleanup exactly once", func(t *testing.T) {
		for range 100 {
			l := newSystemLifecycle()
			startup, err := l.beginStart(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			initialized := make(chan struct{})
			ready := make(chan struct{})
			var cleanups atomic.Int32
			var wg sync.WaitGroup

			wg.Add(2)
			go func() {
				defer wg.Done()
				<-ready
				if err := l.commitStart(startup, nil, initialized); err != nil {
					cleanups.Add(1)
					l.finishStop(nil)
				}
			}()
			go func() {
				defer wg.Done()
				<-ready
				if runCleanup, _ := l.beginShutdown(nil); runCleanup {
					cleanups.Add(1)
					l.finishStop(nil)
				}
			}()

			close(ready)
			wg.Wait()

			if got := cleanups.Load(); got != 1 {
				t.Fatalf("cleanup count = %d, want 1", got)
			}
			if l.current() != systemStopped || !isClosed(l.stopping) || !isClosed(l.done) || !isClosed(initialized) {
				t.Fatal("lifecycle did not reach clean stopped state")
			}
			if err := l.waitDone(t.Context()); err != nil {
				t.Fatalf("waitDone = %v, want nil", err)
			}
		}
	})
}
