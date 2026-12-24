package grain

import (
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

func TestProcessorSpawnPoliciesShareCreationReservation(t *testing.T) {
	sys := newTestSystem(t)
	var builds, starts atomic.Int32
	opts, err := newOpts(func() Actor {
		builds.Add(1)
		return &schedulerTestActor{onStart: func() { starts.Add(1) }}
	}, withOptsDirectSelf("shared-spawn", sys.addr, sys))
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan *processorMailBox, 64)
	failures := make(chan error, 64)
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := 0; i < 64; i++ {
		workers.Go(func() {
			<-start
			if i%2 == 0 {
				proc, err := getOrSpawnProcessor(sys, opts)
				if err != nil {
					failures <- err
					return
				}
				results <- proc
				return
			}
			proc, err := spawnNewProcessor(sys, opts)
			if err != nil {
				if !errors.Is(err, ErrNameExists) {
					failures <- err
				}
				return
			}
			results <- proc
		})
	}
	close(start)
	workers.Wait()
	close(results)
	close(failures)
	for err := range failures {
		t.Errorf("unexpected spawn error: %v", err)
	}
	winner := sys.registry.lookup(opts.selfRef.ID())
	if winner == nil {
		t.Fatal("nothing registered")
	}
	defer winner.poison()
	for proc := range results {
		if proc != winner {
			t.Fatal("returned different instances for the same ID")
		}
	}
	waitFor(t, func() bool { return starts.Load() == 1 }, "single startup")
	if builds.Load() != 1 {
		t.Fatalf("producer called %d times", builds.Load())
	}
	creator := &sys.processorCreation
	creator.mu.Lock()
	active := len(creator.active)
	creator.mu.Unlock()
	if active != 0 {
		t.Fatal("creation reservations leaked")
	}
}

func TestProcessorCreationOfDifferentIDsRunsConcurrently(t *testing.T) {
	sys := newTestSystem(t)
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	results := make(chan *processorMailBox, 2)
	for _, id := range []string{"independent-a", "independent-b"} {
		opts, err := newOpts(func() Actor { entered <- struct{}{}; <-release; return &schedulerTestActor{} }, withOptsDirectSelf(id, sys.addr, sys))
		if err != nil {
			t.Fatal(err)
		}
		go func() { proc, _ := getOrSpawnProcessor(sys, opts); results <- proc }()
	}
	receiveTestValue(t, entered)
	receiveTestValue(t, entered) // both producers must run before either is released
	unblock()
	for range 2 {
		receiveTestValue(t, results).poison()
	}
}

func TestProcessorCreationFailureReleasesReservation(t *testing.T) {
	for _, mode := range []string{"panic", "goexit"} {
		t.Run(mode, func(t *testing.T) {
			sys := newTestSystem(t)
			opts, err := newOpts(func() Actor {
				if mode == "goexit" {
					runtime.Goexit()
				}
				panic("producer failed")
			}, withOptsDirectSelf("retry-creation", sys.addr, sys))
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { defer close(done); defer func() { _ = recover() }(); getOrSpawnProcessor(sys, opts) }()
			receiveTestValue(t, done)
			if sys.registry.lookup(opts.selfRef.ID()) != nil {
				t.Fatal("failed producer published a processor")
			}
			opts.producer = func() Actor { return &schedulerTestActor{} }
			result := make(chan *processorMailBox, 1)
			go func() { proc, _ := getOrSpawnProcessor(sys, opts); result <- proc }()
			receiveTestValue(t, result).poison()
			creator := &sys.processorCreation
			creator.mu.Lock()
			active := len(creator.active)
			creator.mu.Unlock()
			if active != 0 {
				t.Fatal("creation reservation leaked after retry")
			}
		})
	}
}

func TestRegistryOnlyPublishesAndRemovesExpectedInstance(t *testing.T) {
	reg := newRegistry()
	ref := newClusterActorRef("player", "registry-only", nil)
	first := newStubProcessor(ref)
	second := newStubProcessor(ref)
	actual, inserted := reg.register(ref.ID(), first)
	if actual != first || !inserted || first.scheduler.drainStatus.Load() != int32(drainIdle) {
		t.Fatal("register must publish without starting")
	}
	actual, inserted = reg.register(ref.ID(), second)
	if actual != first || inserted || second.scheduler.drainStatus.Load() != int32(drainIdle) {
		t.Fatal("register replaced or started a duplicate")
	}
	reg.remove(ref.ID(), first)
	reg.register(ref.ID(), second)
	reg.remove(ref.ID(), first)
	if reg.lookup(ref.ID()) != second {
		t.Fatal("stale cleanup removed replacement")
	}
}

func TestOnDemandCreationCannotPublishAfterShutdown(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var starts atomic.Int32
	opts, err := newOpts(func() Actor {
		close(entered)
		<-release
		return &schedulerTestActor{onStart: func() { starts.Add(1) }}
	}, withOptsDirectSelf("late-on-demand", sys.addr, sys))
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan *processorMailBox, 1)
	go func() { proc, _ := getOrSpawnProcessor(sys, opts); result <- proc }()
	receiveTestValue(t, entered)
	if !sys.stopActors() {
		t.Fatal("shutdown waited for an unpublished producer")
	}
	unblock()
	if proc := receiveTestValue(t, result); proc != nil {
		t.Fatal("on-demand creation published after shutdown")
	}
	if sys.registry.lookup(opts.selfRef.ID()) != nil || starts.Load() != 0 {
		t.Fatal("refused actor was registered or started")
	}

	opts.producer = func() Actor { t.Fatal("shutdown must refuse before invoking another producer"); return nil }
	if proc, _ := getOrSpawnProcessor(sys, opts); proc != nil {
		t.Fatal("on-demand creation accepted after shutdown")
	}
	if _, err := spawnNewProcessor(sys, opts); !errors.Is(err, ErrSystemStopping) {
		t.Fatalf("explicit creation after shutdown: %v", err)
	}
}
