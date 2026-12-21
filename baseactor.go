package grain

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"
)

//var _ Actor = (*BaseActor)(nil)

// BaseActor is embedded by every user actor for Self/System/Logger/Ask and the self-scheduling
// helpers. Its reference is a named field, not an embedded ActorRef: use x.Self().Tell(m) etc.
type BaseActor struct {
	self ActorRef
	// cached from self at _init: every helper needs it, and it saves an interface hop
	system *System
	// Built on FIRST USE: slog.With is ~680ns/360B, and the 360B would stay live per actor for
	// life, while most actors never log. atomic.Pointer, not a plain field, because handlers do
	// spawn goroutines that log and an unsynchronized lazy write there is a genuine race; two
	// racers build equivalent loggers, so last-writer-wins is fine.
	logger        atomic.Pointer[slog.Logger]
	executionGate *executionGate // bound before publication; execution identity stays actor-local
}

//func (x *BaseActor) Started()             {}
//func (x *BaseActor) PreStop()             {}
//func (x *BaseActor) Receive(ctx IContext) {}

func (x *BaseActor) _init(self ActorRef) {
	x.self = self
	x.system = self.ownerSystem()
	// logger is deliberately NOT built here — see the field comment.
}

func (x *BaseActor) _bindExecutionGate(gate *executionGate) { x.executionGate = gate }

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
func (x *BaseActor) Self() ActorRef {
	x.mustInited()
	return x.self
}

// System returns the actor system this actor belongs to.
func (x *BaseActor) System() *System {
	x.mustInited()
	return x.system
}

// Logger returns a logger tagged with this actor's ref and derived from the SYSTEM logger, so
// actor lines also carry system address and node id — a cluster ref alone does not name the node.
func (x *BaseActor) Logger() *slog.Logger {
	x.mustInited()
	if l := x.logger.Load(); l != nil {
		return l
	}
	// Resolved on first use, hence after system.init() swapped in the system+node logger. An actor
	// spawned before Start() falls back to bootstrap slog.Default(), but is unroutable anyway.
	l := x.system.Logger().With("actor", x.self)
	x.logger.Store(l)
	return l
}

// Ask sends msg to target and blocks for a reply of type T, which must be written explicitly
// since it appears only in the result: x.Ask[*pb.HelloReply](target, &pb.HelloAsk{}). Reentrant —
// while waiting it yields execution permission so other messages (including a reply chain a->b->a)
// still get processed, then waits for permission to resume; the actor stays serialized.
//
// Only valid on the owning normal handler goroutine. A child goroutine or another
// actor's handler receives ErrAskInvalidContext without sending anything.
// Refused from Started() (reentrancy is off there, so the actor
// cannot answer incoming requests and the Ask may never be satisfiable) and from PreStop()
// (cleanup must finish before stopping): nothing is sent, ErrAskNotRunning returns at once.
// To Ask at startup, Tell self from Started() and Ask while handling that message.
//
// Failures are RETURNED as errors, never panicked (wrong phase, nil target, timeout,
// actor not found, remote error, reply type mismatch, shutdown while waiting). Match a cause with
// errors.Is(err, ErrActorNotFound).
func (x *BaseActor) Ask[T proto.Message](target ActorRef, msg proto.Message) (T, error) {
	return x.AskContext[T](context.Background(), target, msg)
}

// AskContext is the context-aware reentrant Ask for use inside Receive.
// If ctx has a deadline it governs the wait; otherwise the system's WithAskTimeout applies.
func (x *BaseActor) AskContext[T proto.Message](ctx context.Context, target ActorRef, msg proto.Message) (T, error) {
	self := x.Self()
	// The gate is bound to this actor before publication; no registry or scheduler lookup is needed.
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

// ScheduleOnce delivers the same message to this activation after delay.
// Scheduling fails after this activation closes its timer group.
func (x *BaseActor) ScheduleOnce(delay time.Duration, msg proto.Message) (context.CancelFunc, error) {
	x.mustInited()
	owner := x.executionGate.owner
	return owner.timers.schedule(delay, 0, owner.tick(msg))
}

// ScheduleRepeated sends msg to this activation until cancellation or stop.
// The interval must be positive. Every tick shares the same message instance.
func (x *BaseActor) ScheduleRepeated(delay time.Duration, interval time.Duration, msg proto.Message) (context.CancelFunc, error) {
	x.mustInited()
	owner := x.executionGate.owner
	if interval <= 0 {
		return nil, ErrInvalidInterval
	}
	return owner.timers.schedule(delay, interval, owner.tick(msg))
}

// Capture the activation, so a late callback cannot reach a replacement.
func (p *processorMailBox) tick(msg proto.Message) func() {
	return func() {
		if !p.lifecycle.stopRequested.Load() {
			p.send(newContext(p.self(), nil, msg, p.system.nextSnId(), p.system))
		}
	}
}
