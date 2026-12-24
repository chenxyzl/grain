package grain

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/ringbuffer"
)

// processorMailBox 是单个 Actor 运行时实例的载体，组合邮箱队列、生命周期、调度器、定时器与空闲钝化器。
type processorMailBox struct {
	actorOptions
	system    *System
	mailbox   *ringbuffer.RingBuffer[mailboxEntry]
	receiver  Actor
	scheduler mailboxScheduler
	lifecycle actorLifecycleState
	timers    timerGroup
	idle      *idleController // 仅在配置 WithIdleTimeout 时按需分配，未配置时为 nil 节省内存
}

// idleController 使用相对实例启动时刻的单调时钟追踪空闲时长（免疫 NTP 校时回拨）。
// 持续忙碌的 Actor 会在定时器回调时主动撤防（disarm），等真正转入 idle 时再重新挂载，避免空转唤醒。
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
	// 检查顺序必须与消息交接链严格一致：Push(Len>0) -> schedule(drainRunning) -> Pop(Len=0) -> unfinishedCalls++，
	// 避免定时器恰好在入队出队窗口误判为空闲而提前钝化。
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
		// Actor 正忙时撤防定时器避免周期性空转；置 armed=false 后立即做一次 Dekker 重检，
		// 防止与 finishDraining() 并发转入 idle 导致钝化定时器漏挂。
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
		// 期间有过新活跃，按剩余时间精确续期。
		c.rearm(remaining)
		return
	}
	p.poison()
}

func (p *processorMailBox) self() *ActorRef { return p.selfRef }

// initializeScheduling 在实例发布到 registry 之前调用：
// 提前把 msgInitialize 压入队首，保证即使并发发送方先拉起 drainer，业务消息也绝不会越过 Started()。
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

// poison 是非阻塞停止门闩（不受邮箱满载影响）：
// 先关闭入队与定时器、再发布 stopRequested 并唤醒 drainer 排空存量消息后执行 PreStop。
func (p *processorMailBox) poison() {
	if p.lifecycle.stopRequested.Load() {
		p.scheduler.schedule()
		return
	}
	p.closeAdmission()
	if !p.lifecycle.stopRequested.Swap(true) {
		// 独立停止写流时由其自持超时定时器；系统整体停机时则由 drainAllActors 统一控制共享截止时间。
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
