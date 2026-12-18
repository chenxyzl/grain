package grain

import (
	"testing"
	"time"
)

// stubProc is a minimal process for registry-level tests.
type stubProc struct {
	ref      ActorRef
	poisoned bool
}

func (s *stubProc) self() ActorRef      { return s.ref }
func (s *stubProc) opts() *actorOptions { return nil }
func (s *stubProc) init()               {}
func (s *stubProc) send(ctx Context)    {}
func (s *stubProc) poison()             { s.poisoned = true }

// rangeIt's callback must be able to re-enter the registry. The trap: IterCb holds a shard
// read lock, and RWMutex read locks are not reentrant once a writer is queued, so a
// same-shard lookup from inside the callback would wedge the shard for everyone.
func TestRangeItCallbackMayReenterRegistry(t *testing.T) {
	reg := newRegistry()
	ref := newClusterActorRef("player", "p1", nil)
	reg.processes.Set(ref.ID(), &stubProc{ref: ref})

	inCallback := make(chan struct{})
	writerQueued := make(chan struct{})
	done := make(chan struct{})

	go func() {
		reg.rangeIt(func(key string, v process) {
			close(inCallback)
			<-writerQueued           // a writer is now queued on this key's shard
			_ = reg.lookup(ref.ID()) // re-entrant read of the same shard
		})
		close(done)
	}()

	<-inCallback
	// queue a writer on the same shard, as any actor stopping/spawning would
	go func() { reg.remove(ref.ID(), nil) }() // nil proc: RemoveCb still takes the shard write lock
	time.Sleep(100 * time.Millisecond)        // give Lock() time to enqueue
	close(writerQueued)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: rangeIt's callback blocked re-entering the registry — " +
			"the callback is running under the shard lock again")
	}
}

// The snapshot must not drop or duplicate entries.
func TestRangeItVisitsEverything(t *testing.T) {
	reg := newRegistry()
	want := map[string]bool{}
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		ref := newClusterActorRef("player", name, nil)
		reg.processes.Set(ref.ID(), &stubProc{ref: ref})
		want[ref.ID()] = true
	}

	got := map[string]int{}
	reg.rangeIt(func(key string, v process) {
		got[key]++
		if v.self().ID() != key {
			t.Errorf("key %q paired with process for %q", key, v.self().ID())
		}
	})

	if len(got) != len(want) {
		t.Fatalf("visited %d entries, want %d", len(got), len(want))
	}
	for id := range want {
		if got[id] != 1 {
			t.Errorf("entry %q visited %d times, want exactly 1", id, got[id])
		}
	}
}

func (*stubProc) interruptDrain() {}
