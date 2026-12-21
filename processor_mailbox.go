package grain

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/ringbuffer"
)

// processorMailBox connects message storage, lifecycle and scheduling. Each
// component owns its state; ordinary messages are handled by the drainer itself.
type processorMailBox struct {
	actorOptions
	system    *System
	mailbox   *ringbuffer.RingBuffer[Context]
	receiver  Actor
	scheduler mailboxScheduler
	lifecycle actorLifecycleState
	timers    timerGroup

	// Idle passivation state; untouched when idleTimeout == 0.
	// idleEpoch captures a monotonic baseline at initialization so idle intervals are immune
	// to wall-clock jumps. lastActive is stored as monotonic nanoseconds since idleEpoch BEFORE
	// publishing drainIdle or decrementing unfinishedCalls to zero.
	idleEpoch  time.Time
	lastActive atomic.Int64
	idleArmed  atomic.Bool
	idleMu     sync.Mutex
	idleTimer  *time.Timer
	idleClosed bool
}

var _ process = (*processorMailBox)(nil)

func (p *processorMailBox) self() ActorRef      { return p.selfRef }
func (p *processorMailBox) opts() *actorOptions { return &p.actorOptions }

// Called before publishing the processor. Startup is first in the mailbox, so
// even a concurrent send before the spawner starts draining cannot overtake Started.
func (p *processorMailBox) initializeScheduling() {
	if p.idleTimeout > 0 {
		p.idleEpoch = time.Now()
	}
	p.scheduler.initialize(p)
	p.receiver._bindExecutionGate(&p.scheduler.executionGate)
	p.mailbox.Push(newContext(p.self(), p.self(), msgInitialize, p.system.nextSnId(), p.system))
}
func (p *processorMailBox) init() { p.scheduler.schedule() }
func (p *processorMailBox) send(ctx Context) {
	switch p.enqueue(ctx) {
	case ringbuffer.PushOK:
	case ringbuffer.PushOverflow:
		p.toDeadLetter(ctx, DeadLetterReasonOverflow)
	case ringbuffer.PushClosed:
		p.toDeadLetter(ctx, DeadLetterReasonStopped)
	}
}

// Only transports have blocking I/O to cancel. Ordinary actors drain cooperatively.
type drainControl interface {
	drainUntil(time.Duration)
	interrupt()
}

// Close admission before publishing the stop request. Pop still sees queued messages.
func (p *processorMailBox) closeAdmission() {
	p.mailbox.Close()
	p.timers.stop()
	if p.idleTimeout > 0 {
		p.stopIdleTimer()
	}
}

func (p *processorMailBox) monoNow() int64 {
	return time.Since(p.idleEpoch).Nanoseconds()
}

// markActive updates the monotonic activity timestamp. Must be called BEFORE
// releasing drainRunning -> drainIdle (or decrementing unfinishedCalls to 0) so
// any onIdleTimer observing idle is guaranteed to see the refreshed timestamp.
func (p *processorMailBox) markActive() {
	if p.idleTimeout <= 0 {
		return
	}
	p.lastActive.Store(p.monoNow())
}

func (p *processorMailBox) ensureIdleTimerArmed() {
	if p.idleTimeout <= 0 || p.lifecycle.stopRequested.Load() {
		return
	}
	if !p.idleArmed.Load() {
		p.armIdleTimer(p.idleTimeout)
	}
}

func (p *processorMailBox) armIdleTimer(d time.Duration) {
	p.idleMu.Lock()
	defer p.idleMu.Unlock()
	if p.idleClosed || p.idleArmed.Load() {
		return
	}
	p.idleArmed.Store(true)
	p.idleTimer = time.AfterFunc(d, p.onIdleTimer)
}

func (p *processorMailBox) rearmIdleTimer(d time.Duration) {
	p.idleMu.Lock()
	defer p.idleMu.Unlock()
	if p.idleClosed || p.idleTimer == nil {
		return
	}
	p.idleTimer.Reset(d)
}

func (p *processorMailBox) stopIdleTimer() {
	p.idleMu.Lock()
	p.idleClosed = true
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
	p.idleMu.Unlock()
}

func (p *processorMailBox) onIdleTimer() {
	if p.lifecycle.stopRequested.Load() {
		return
	}
	busy := p.scheduler.drainStatus.Load() != int32(drainIdle) ||
		p.scheduler.unfinishedCalls.Load() != 0 ||
		p.mailbox.Len() > 0
	if busy {
		p.rearmIdleTimer(p.idleTimeout)
		return
	}
	remaining := p.idleTimeout - time.Duration(p.monoNow()-p.lastActive.Load())
	if remaining > 0 {
		p.rearmIdleTimer(remaining)
		return
	}
	p.poison()
}

func (p *processorMailBox) poison() {
	if p.lifecycle.stopRequested.Load() {
		p.scheduler.schedule()
		return
	}
	p.closeAdmission()
	if !p.lifecycle.stopRequested.Swap(true) {
		// Standalone stops own a timer. System shutdown enforces the shared deadline.
		if actor, ok := p.receiver.(drainControl); ok && !p.system.isStopping() {
			actor.drainUntil(p.system.config.shutdownTimeout)
		}
	}
	p.scheduler.schedule()
}
func (p *processorMailBox) toDeadLetter(ctx Context, reason string) {
	if sender := ctx.Sender(); sender != nil && sender.isAsk() {
		sender.Tell(message.WithErr("ask target mailbox unavailable: " + reason))
	}
	p.system.emitDeadLetter(DeadLetter{Target: ctx.Target(), Owner: p.self(), Sender: ctx.Sender(),
		Message: ctx.Message(), MsgSnId: ctx.MessageID(), Reason: reason})
}

// enqueue reports admission to internal producers that can retry on overflow.
// Business send retains its existing dead-letter behavior.
func (p *processorMailBox) enqueue(ctx Context) ringbuffer.PushResult {
	result := p.mailbox.Push(ctx)
	if result == ringbuffer.PushOK {
		p.scheduler.schedule()
	}
	return result
}

// interruptDrain releases blocked transport calls when the shared budget expires.
func (p *processorMailBox) interruptDrain() {
	if transport, ok := p.receiver.(drainControl); ok {
		transport.interrupt()
	}
}
