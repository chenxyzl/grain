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
	mailbox   *ringbuffer.RingBuffer[mailboxEntry]
	receiver  Actor
	scheduler mailboxScheduler
	lifecycle actorLifecycleState
	timers    timerGroup
	idle      *idleController // nil when idleTimeout == 0
}

// idleController tracks monotonic inactivity for actors configured with WithIdleTimeout.
// Allocated on demand so actors without idle passivation pay only a nil pointer.
type idleController struct {
	owner      *processorMailBox
	timeout    time.Duration
	epoch      time.Time
	lastActive atomic.Int64
	armed      atomic.Bool
	mu         sync.Mutex
	timer      *time.Timer
	closed     bool
}

func newIdleController(owner *processorMailBox, timeout time.Duration) *idleController {
	return &idleController{
		owner:   owner,
		timeout: timeout,
		epoch:   time.Now(),
	}
}

func (c *idleController) monoNow() int64 {
	return time.Since(c.epoch).Nanoseconds()
}

// markActive updates the monotonic activity timestamp. Must be called BEFORE
// releasing drainRunning -> drainIdle (or decrementing unfinishedCalls to 0).
func (c *idleController) markActive() {
	c.lastActive.Store(c.monoNow())
}

func (c *idleController) ensureArmed() {
	if c.owner.lifecycle.stopRequested.Load() {
		return
	}
	if !c.armed.Load() {
		c.arm(c.timeout)
	}
}

func (c *idleController) arm(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.armed.Load() {
		return
	}
	c.armed.Store(true)
	if c.timer == nil {
		c.timer = time.AfterFunc(d, c.onTimer)
	} else {
		c.timer.Reset(d)
	}
}

func (c *idleController) rearm(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.timer == nil {
		return
	}
	c.timer.Reset(d)
}

func (c *idleController) stop() {
	c.mu.Lock()
	c.closed = true
	c.armed.Store(false)
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.mu.Unlock()
}

func (c *idleController) isBusy() bool {
	p := c.owner
	// Check order matches admission handoff: Push(Len>0) -> schedule(drainRunning) -> Pop(Len=0) -> unfinishedCalls++.
	return p.mailbox.Len() > 0 ||
		p.scheduler.drainStatus.Load() != int32(drainIdle) ||
		p.scheduler.unfinishedCalls.Load() != 0
}

func (c *idleController) onTimer() {
	p := c.owner
	if p.lifecycle.stopRequested.Load() {
		return
	}
	if c.isBusy() {
		// Disarm while busy so active actors don't wake up periodically; re-check after
		// disarming (Dekker) so an actor that went idle concurrently is never missed.
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return
		}
		c.armed.Store(false)
		if !c.isBusy() && !p.lifecycle.stopRequested.Load() {
			c.armed.Store(true)
			if c.timer != nil {
				c.timer.Reset(c.timeout)
			}
		}
		c.mu.Unlock()
		return
	}
	remaining := c.timeout - time.Duration(c.monoNow()-c.lastActive.Load())
	if remaining > 0 {
		c.rearm(remaining)
		return
	}
	p.poison()
}

func (p *processorMailBox) self() *ActorRef { return p.selfRef }

// Called before publishing the processor. Startup is first in the mailbox, so
// even a concurrent send before the spawner starts draining cannot overtake Started.
func (p *processorMailBox) initializeScheduling() {
	if p.idleTimeout > 0 {
		p.idle = newIdleController(p, p.idleTimeout)
	}
	p.scheduler.initialize(p)
	p.receiver._bind(p.self(), &p.scheduler.executionGate)
	p.mailbox.Push(mailboxEntry{target: p.self(), sender: p.self(), message: msgInitialize})
}

func (p *processorMailBox) init() { p.scheduler.schedule() }

func (p *processorMailBox) send(entry mailboxEntry) {
	switch p.enqueue(entry) {
	case ringbuffer.PushOK:
	case ringbuffer.PushOverflow:
		p.toDeadLetter(entry, DeadLetterReasonOverflow)
	case ringbuffer.PushClosed:
		p.toDeadLetter(entry, DeadLetterReasonStopped)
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
	if p.idle != nil {
		p.idle.stop()
	}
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

func (p *processorMailBox) toDeadLetter(entry mailboxEntry, reason string) {
	if entry.isAsk() {
		var replyErr *message.ErrCode
		switch reason {
		case DeadLetterReasonOverflow:
			replyErr = message.WithErrCode(message.CodeMailboxOverflow, "ask target mailbox unavailable: "+reason)
		case DeadLetterReasonStopped:
			replyErr = message.WithErrCode(message.CodeActorStopped, "ask target mailbox unavailable: "+reason)
		default:
			replyErr = message.WithErr("ask target mailbox unavailable: " + reason)
		}
		p.system.replyFailure(entry, replyErr)
	}
	p.system.emitDeadLetter(DeadLetter{
		Target:  entry.target,
		Owner:   p.self(),
		Sender:  entry.senderRef(),
		Message: entry.message,
		MsgSnId: entry.msgSnId,
		Reason:  reason,
	})
}

// enqueue reports admission to internal producers that can retry on overflow.
// Business send retains its dead-letter behavior.
func (p *processorMailBox) enqueue(entry mailboxEntry) ringbuffer.PushResult {
	result := p.mailbox.Push(entry)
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
