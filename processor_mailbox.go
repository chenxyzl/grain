package grain

import (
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
}

var _ process = (*processorMailBox)(nil)

func (p *processorMailBox) self() ActorRef      { return p.selfRef }
func (p *processorMailBox) opts() *actorOptions { return &p.actorOptions }

// Called before publishing the processor. Startup is first in the mailbox, so
// even a concurrent send before the spawner starts draining cannot overtake Started.
func (p *processorMailBox) initializeScheduling() {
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
