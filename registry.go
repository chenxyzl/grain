package grain

import (
	"sync"
	"sync/atomic"

	"github.com/chenxyzl/grain/internal/safemap"
)

// registry owns only the actor ID index. Creation and startup belong to the spawner.
type registry struct {
	registrationMu sync.RWMutex
	draining       *removalWait
	closed         atomic.Bool
	processes      safemap.ConcurrentMap[string, *processorMailBox]
}

func newRegistry() *registry { return &registry{processes: safemap.NewStringC[*processorMailBox]()} }

func (r *registry) lookup(id string) *processorMailBox {
	proc, _ := r.processes.Get(id)
	return proc
}

// closeRegistration waits for in-flight insertions before shutdown takes its snapshot.
func (r *registry) closeRegistration() {
	r.registrationMu.Lock()
	r.closed.Store(true)
	r.registrationMu.Unlock()
}

// register returns (nil, false) after closeRegistration.
// Otherwise it atomically publishes proc or returns the existing instance. It never
// constructs or starts a processor; only the inserting caller may start it.
func (r *registry) register(id string, proc *processorMailBox) (actual *processorMailBox, inserted bool) {
	r.registrationMu.RLock()
	defer r.registrationMu.RUnlock()
	if r.closed.Load() {
		return nil, false
	}
	actual, existed := r.processes.SetIfNotExist(id, proc)
	if existed {
		return actual, false
	}
	return proc, true
}

// remove cannot evict a newer activation that has reused the same actor ID.
func (r *registry) remove(id string, expected *processorMailBox) {
	removed := r.processes.RemoveCb(id, func(_ string, actual *processorMailBox, exists bool) bool {
		return exists && actual == expected
	})
	if !removed || !r.closed.Load() {
		return
	}
	// Always release the shard before taking registrationMu. A racing snapshot
	// either sees the deletion or installs a waiter before this notification.
	r.registrationMu.Lock()
	defer r.registrationMu.Unlock()
	w := r.draining
	if w != nil && w.pending[id] == expected && expected != nil {
		delete(w.pending, id)
		if len(w.pending) == 0 {
			close(w.done)
			r.draining = nil
		}
	}
}

// rangeIt invokes fun once per registered process. It MUST snapshot first and call fun
// outside the shard lock, so fun may re-enter the registry (lookup/register/remove/Poison): IterCb
// holds a shard read lock, and RWMutex read locks are not reentrant once a writer is queued,
// so a nested lookup on the same shard would wedge it. The snapshot may therefore hold an
// already-stopped process — every operation callers do on it must be idempotent.
func (r *registry) rangeIt(fun func(key string, v *processorMailBox)) {
	type entry struct {
		key  string
		proc *processorMailBox
	}
	var snapshot []entry
	r.processes.IterCb(func(key string, v *processorMailBox) {
		snapshot = append(snapshot, entry{key, v})
	})
	for _, e := range snapshot {
		fun(e.key, e.proc)
	}
}

// Only the shutdown coordinator waits, one group at a time. Registration
// is already closed, so a removed ID cannot reappear during this wait.
type removalWait struct {
	pending map[string]*processorMailBox
	done    chan struct{}
}

func (r *registry) waitForRemoval(group []*processorMailBox) *removalWait {
	r.registrationMu.Lock()
	defer r.registrationMu.Unlock()
	w := &removalWait{pending: make(map[string]*processorMailBox, len(group)), done: make(chan struct{})}
	for _, p := range group {
		id := p.self().ID()
		if r.lookup(id) == p {
			w.pending[id] = p
		}
	}
	if len(w.pending) == 0 {
		close(w.done)
	} else {
		r.draining = w
	}
	return w
}

// On timeout detach the waiter before the next phase takes ownership.
func (r *registry) finishWait(w *removalWait) map[string]*processorMailBox {
	r.registrationMu.Lock()
	defer r.registrationMu.Unlock()
	if r.draining == w {
		r.draining = nil
	}
	return w.pending
}
