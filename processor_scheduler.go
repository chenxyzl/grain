package grain

import (
	"sync"
	"sync/atomic"

	"github.com/timandy/routine"
)

type drainStatus int32

const (
	drainIdle drainStatus = iota
	drainRunning
	drainStopped
)

var executionPool = sync.Pool{
	New: func() any { return &execution{} },
}

// mailboxScheduler 实现「按需排空（on-demand drainer）」调度模型，空闲 Actor 零常驻协程：
// 有消息时启动一个 drainer 协程连续执行 Receive，邮箱空后即退出；仅发生重入 Ask 时才交班给后继。
// unfinishedCalls 统计所有已出队但尚未结束的调用（含挂起中的 Ask），归零后才允许执行 PreStop。
type mailboxScheduler struct {
	processor       *processorMailBox
	drainStatus     atomic.Int32  // 排空状态机：drainIdle -> drainRunning -> drainStopped
	unfinishedCalls atomic.Int32  // 未完成调用计数（含正在执行的与挂起等待 Ask 回复的 handler）
	executionGate   executionGate // 串行执行锁与协程身份校验器
}

func (s *mailboxScheduler) initialize(p *processorMailBox) {
	s.processor = p
	s.executionGate.owner = p
}

// schedule 尝试将排空状态从 idle 切为 running 并拉起一个 drainer 协程。
func (s *mailboxScheduler) schedule() {
	if s.drainStatus.CompareAndSwap(int32(drainIdle), int32(drainRunning)) {
		go s.drain()
	}
}

// cleanupDrain 作为 drain() 的 defer 统一收尾（同时兜底 handler 调用 runtime.Goexit() 的场景）：
// 归还执行许可、扣减未完成调用计数、归还 execution 到对象池，未交班者还需执行停车重检。
func (s *mailboxScheduler) cleanupDrain(call *execution) {
	if call.holdingGate {
		// 已交班的 Ask handler 退出前刷新活跃时间，必须在释放锁与扣减计数之前完成。
		if call.drainOwnershipTransferred && s.processor.idle != nil {
			s.processor.idle.markActive()
		}
		call.holdingGate = false
		s.executionGate.leave()
	}
	if call.callAccounted {
		remaining := s.unfinishedCalls.Add(-1)
		call.callAccounted = false
		// 最后一个已交班的挂起调用结束时，若期间已有停止请求则补发一次调度以触发 PreStop；
		// 否则若配置了空闲钝化，确保空闲定时器处于激活状态。
		if call.drainOwnershipTransferred && remaining == 0 {
			if s.processor.lifecycle.stopRequested.Load() {
				s.schedule()
			} else if s.processor.idle != nil {
				s.processor.idle.ensureArmed()
			}
		}
	}
	transferred := call.drainOwnershipTransferred
	call.reset(nil, 0)
	executionPool.Put(call)
	if !transferred {
		s.finishDraining()
	}
}

func (s *mailboxScheduler) drain() {
	call := executionPool.Get().(*execution)
	call.reset(s, routine.Goid())
	// 使用具名方法 defer 避免闭包堆分配，同时保证即使业务调用 runtime.Goexit() 也能正确清理。
	defer s.cleanupDrain(call)

	for s.drainStatus.Load() != int32(drainStopped) {
		entry, ok := s.processor.mailbox.Pop()
		if !ok {
			// 邮箱已空：如果当前快路径仍持有执行许可和调用计数，尝试直接原地停止或先释放再检查停止条件。
			if call.callAccounted {
				if s.processor.lifecycle.stopRequested.Load() && s.unfinishedCalls.Load() == 1 {
					if s.processor.mailbox.Len() > 0 {
						continue
					}
					s.unfinishedCalls.Add(-1)
					call.callAccounted = false
					if s.drainStatus.Load() != int32(drainStopped) && s.processor.mailbox.Len() == 0 && s.unfinishedCalls.Load() == 0 {
						call.callKind = callStop
						call.stop()
					}
					return
				}
				if call.holdingGate {
					call.holdingGate = false
					s.executionGate.leave()
				}
				s.unfinishedCalls.Add(-1)
				call.callAccounted = false
			}
			if s.stopReady() {
				s.stopIfIdle(call)
			}
			return
		}

		if !call.callAccounted {
			s.unfinishedCalls.Add(1)
			call.callAccounted = true
		}
		if !call.holdingGate {
			s.executionGate.enter(call)
			call.holdingGate = true
		}

		call.invoke(entry)

		if call.drainOwnershipTransferred {
			// 已交班给后继 drainer，本协程处理完当前消息即退出，不再继续从邮箱取下一条。
			return
		}
		// 批处理快路径：若当前没有其他挂起中的重入 Ask（unfinishedCalls == 1），
		// 持续持有 executionGate 连续处理后续消息，省去逐条加解锁与原子计数开销；
		// 一旦存在挂起调用（unfinishedCalls > 1），立即让出许可使其能公平恢复执行。
		if s.unfinishedCalls.Load() > 1 {
			call.holdingGate = false
			s.executionGate.leave()
			s.unfinishedCalls.Add(-1)
			call.callAccounted = false
		}
	}
}

func (s *mailboxScheduler) stopReady() bool {
	return s.processor.lifecycle.stopRequested.Load() && s.unfinishedCalls.Load() == 0
}

// finishDraining 将排空状态从 running 切回 idle，并做一次 Dekker 重检：
// 防止「本协程看到空邮箱」与「发送方 Push/Poison 看到 running 未拉起新协程」发生竞态漏唤醒。
func (s *mailboxScheduler) finishDraining() {
	if s.processor.idle != nil {
		// 必须在 CAS 切回 idle 之前记录最后活跃时间，避免并发空闲定时器误判。
		s.processor.idle.markActive()
	}
	if !s.drainStatus.CompareAndSwap(int32(drainRunning), int32(drainIdle)) {
		return
	}
	if s.processor.mailbox.Len() > 0 || s.stopReady() {
		s.schedule()
		return
	}
	if s.processor.idle != nil && s.unfinishedCalls.Load() == 0 {
		s.processor.idle.ensureArmed()
	}
}

// stopIfIdle 获取执行许可后二次核对邮箱与未完成计数均为空，再执行 PreStop 与注销流程。
func (s *mailboxScheduler) stopIfIdle(call *execution) {
	call.callKind = callStop
	s.executionGate.enter(call)
	call.holdingGate = true
	defer func() {
		if call.holdingGate {
			call.holdingGate = false
			s.executionGate.leave()
		}
	}()
	if s.drainStatus.Load() == int32(drainStopped) || s.processor.mailbox.Len() != 0 || s.unfinishedCalls.Load() != 0 {
		return
	}
	call.stop()
}
