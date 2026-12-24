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

// mailboxScheduler owns scheduling and execution accounting, not a dedicated
// goroutine. One drainer runs Receive directly until the mailbox is empty or an
// Ask transfers draining to a successor. Suspended calls remain counted.
type mailboxScheduler struct {
	processor       *processorMailBox
	drainStatus     atomic.Int32
	unfinishedCalls atomic.Int32
	executionGate   executionGate
}

func (s *mailboxScheduler) initialize(p *processorMailBox) {
	s.processor = p
	s.executionGate.owner = p
}

func (s *mailboxScheduler) schedule() {
	if s.drainStatus.CompareAndSwap(int32(drainIdle), int32(drainRunning)) {
		go s.drain()
	}
}

func (s *mailboxScheduler) cleanupDrain(call *execution) {
	if call.holdingGate {
		if call.drainOwnershipTransferred && s.processor.idle != nil {
			s.processor.idle.markActive()
		}
		call.holdingGate = false
		s.executionGate.leave()
	}
	if call.callAccounted {
		remaining := s.unfinishedCalls.Add(-1)
		call.callAccounted = false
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
	// Non-closure defer avoids closure allocation while still handling runtime.Goexit().
	defer s.cleanupDrain(call)

	for s.drainStatus.Load() != int32(drainStopped) {
		entry, ok := s.processor.mailbox.Pop()
		if !ok {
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
			return
		}
		// Fast path: keep holding executionGate across consecutive non-reentrant messages.
		// Yield between messages only when suspended Ask calls exist so they resume fairly.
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

func (s *mailboxScheduler) finishDraining() {
	if s.processor.idle != nil {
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
