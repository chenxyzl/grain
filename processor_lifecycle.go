package grain

import "sync/atomic"

type actorLifecycle uint8

const (
	actorInitializing actorLifecycle = iota
	actorStarting
	actorStarted
	actorStopping
	actorStopped
)

// phase and registration ownership are accessed only with execution permission.
// stopRequested is an independent atomic latch because senders can request stop.
type actorLifecycleState struct {
	lifecycleState           actorLifecycle
	stopRequested            atomic.Bool
	clusterRegistrationOwned bool
}

func (l *actorLifecycleState) start(call *execution) {
	if l.lifecycleState != actorInitializing {
		return
	}
	p := call.scheduler.processor
	l.lifecycleState = actorStarting
	started := false
	// Registration or Started can return error or panic/Goexit; all must clean up resources.
	defer func() {
		if !started {
			l.stop(call)
		}
	}()
	acquired, err := p.system.registerClusterActor(p.self())
	if err != nil {
		p.system.Logger().Error("register to cluster failed, stop self", "id", p.self(), "err", err)
		return
	}
	l.clusterRegistrationOwned = acquired
	if err := p.receiver.Started(); err != nil {
		p.system.Logger().Error("actor Started failed, stop self", "id", p.self(), "err", err)
		return
	}
	l.lifecycleState = actorStarted
	started = true
}

func (l *actorLifecycleState) stop(call *execution) {
	if l.lifecycleState == actorStopped || l.lifecycleState == actorStopping {
		return
	}
	p := call.scheduler.processor
	runPreStop := l.lifecycleState == actorStarted
	l.lifecycleState = actorStopping
	// Failed startup can bypass poison. Close admission and latch stopRequested so late
	// timers or redundant poison() calls observe stopped state. Unregister last: removal
	// signals completion to shutdown and permits a replacement with the same ID.
	p.closeAdmission()
	l.stopRequested.Store(true)
	defer func() {
		l.lifecycleState = actorStopped
		call.scheduler.drainStatus.Store(int32(drainStopped))
		p.system.registry.remove(p.self().ID(), p)
	}()
	defer func() {
		if l.clusterRegistrationOwned {
			if err := p.system.unregisterClusterActor(p.self()); err != nil {
				p.system.Logger().Warn("unregister from cluster failed, stale routing entry may remain", "id", p.self(), "err", err)
			}
		}
	}()
	// Reject queued requests while the activation still owns its registration.
	defer func() {
		for {
			entry, ok := p.mailbox.Pop()
			if !ok {
				break
			}
			p.toDeadLetter(entry, DeadLetterReasonStopped)
		}
	}()
	if runPreStop {
		call.callKind = callStop
		p.receiver.PreStop()
	}
}
