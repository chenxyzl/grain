package grain

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"
)

// BaseActor is embedded by every user actor for Self/System/Logger/Ask, scheduling helpers,
// and default no-op Started/PreStop lifecycle hooks.
type BaseActor struct {
	self   *ActorRef
	system *System
	// Built lazily on first use: slog.With allocates ~360B per actor, while most actors never log.
	logger        atomic.Pointer[slog.Logger]
	executionGate *executionGate // bound before publication; execution identity stays actor-local
}

func (x *BaseActor) _bind(self *ActorRef, gate *executionGate) {
	x.self = self
	x.system = self.ownerSystem()
	x.executionGate = gate
}

// Started is a default no-op lifecycle hook. Override to initialize actor state.
func (*BaseActor) Started() error { return nil }

// PreStop is a default no-op lifecycle hook. Override to flush or release actor state.
func (*BaseActor) PreStop() {}

// mustInited turns "used before the actor was spawned" from a bare nil dereference into a
// message that names the mistake.
func (x *BaseActor) mustInited() {
	if x.self == nil {
		panic("grain: BaseActor used before the actor was spawned. Self/System/Logger/Ask " +
			"are only valid from Started, Receive and PreStop — not from a constructor, a field " +
			"initializer, or the Producer func")
	}
}

// Self returns this actor's own reference: Self().Tell(m), Self().ID(), Self().Kind().
func (x *BaseActor) Self() *ActorRef {
	x.mustInited()
	return x.self
}

// System returns the actor system this actor belongs to.
func (x *BaseActor) System() *System {
	x.mustInited()
	return x.system
}

// Logger returns a logger tagged with this actor's ref and derived from the system logger.
func (x *BaseActor) Logger() *slog.Logger {
	x.mustInited()
	if l := x.logger.Load(); l != nil {
		return l
	}
	l := x.system.Logger().With("actor", x.self)
	x.logger.Store(l)
	return l
}

// Ask sends msg to target and blocks for a reply of type T. Reentrant — while waiting it
// yields execution permission so other messages (including a->b->a cycles) still run, then
// re-acquires permission before resuming; the actor stays strictly single-threaded.
//
// Only valid on the owning normal handler goroutine inside Receive. Calling from another
// goroutine returns ErrAskInvalidContext; calling from Started/PreStop returns ErrAskNotRunning.
func (x *BaseActor) Ask[T proto.Message](target *ActorRef, msg proto.Message) (T, error) {
	return x.AskContext[T](context.Background(), target, msg)
}

// AskContext is the context-aware reentrant Ask for use inside Receive.
// If ctx has a deadline it governs the wait; otherwise the system's WithAskTimeout applies.
func (x *BaseActor) AskContext[T proto.Message](ctx context.Context, target *ActorRef, msg proto.Message) (T, error) {
	self := x.Self()
	call := x.executionGate.currentExecution()
	if call == nil {
		var zero T
		return zero, ErrAskInvalidContext
	}
	if call.callKind != callReceive {
		var zero T
		return zero, ErrAskNotRunning
	}
	return askImpl[T](ctx, self, target, msg, call)
}

// ScheduleOnce delivers msg to this activation after delay.
// Scheduling fails with ErrActorStopped after this activation closes its timer group,
// or ErrNilMessage if msg is nil.
func (x *BaseActor) ScheduleOnce(delay time.Duration, msg proto.Message) (context.CancelFunc, error) {
	x.mustInited()
	if msg == nil {
		return nil, ErrNilMessage
	}
	owner := x.executionGate.owner
	cancel, err := owner.timers.schedule(delay, 0, owner.tick(msg))
	if errors.Is(err, errTimerClosed) {
		return nil, ErrActorStopped
	}
	return cancel, err
}

// ScheduleRepeated sends msg to this activation until cancellation or stop.
// The interval must be positive and msg must be non-nil. Every tick shares msg.
func (x *BaseActor) ScheduleRepeated(delay time.Duration, interval time.Duration, msg proto.Message) (context.CancelFunc, error) {
	x.mustInited()
	if msg == nil {
		return nil, ErrNilMessage
	}
	if interval <= 0 {
		return nil, ErrInvalidInterval
	}
	owner := x.executionGate.owner
	cancel, err := owner.timers.schedule(delay, interval, owner.tick(msg))
	if errors.Is(err, errTimerClosed) {
		return nil, ErrActorStopped
	}
	return cancel, err
}

// Capture the activation, so a late callback cannot reach a replacement.
func (p *processorMailBox) tick(msg proto.Message) func() {
	return func() {
		if !p.lifecycle.stopRequested.Load() {
			p.send(mailboxEntry{target: p.self(), message: msg})
		}
	}
}
