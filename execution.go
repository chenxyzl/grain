package grain

import (
	"fmt"

	"github.com/chenxyzl/grain/internal/ghelper"
	"github.com/chenxyzl/grain/internal/message"
)

type callKind uint8

const (
	callStart callKind = iota
	callReceive
	callStop
)

func (k callKind) String() string {
	switch k {
	case callStart:
		return "start"
	case callReceive:
		return "receive"
	case callStop:
		return "stop"
	default:
		return fmt.Sprintf("callKind(%d)", k)
	}
}

// execution is private to one drainer goroutine. After the first Ask it finishes
// only its current call.
type execution struct {
	scheduler                 *mailboxScheduler
	callKind                  callKind
	drainOwnershipTransferred bool
	holdingGate               bool
	callAccounted             bool
	goroutineID               uint64
}

func (call *execution) reset(s *mailboxScheduler, goid uint64) {
	call.scheduler = s
	call.callKind = callReceive
	call.drainOwnershipTransferred = false
	call.holdingGate = false
	call.callAccounted = false
	call.goroutineID = goid
}

func (call *execution) invoke(entry mailboxEntry) {
	p := call.scheduler.processor
	defer call.recoverInvokePanic(entry, p.system)
	if entry.target == p.self() {
		switch entry.message.(type) {
		case *message.Initialize:
			call.callKind = callStart
			p.lifecycle.start(call)
			return
		case *message.Poison:
			p.poison()
			return
		}
	}
	call.callKind = callReceive
	p.receiver.Receive(Context{mailboxEntry: entry, system: p.system})
}

func (call *execution) stop() {
	defer call.recoverPanic()
	call.scheduler.processor.lifecycle.stop(call)
}

func (call *execution) recoverInvokePanic(entry mailboxEntry, sys *System) {
	if failure := recover(); failure != nil {
		call.reportPanic(failure)
		if call.callKind == callReceive && entry.isAsk() {
			(Context{mailboxEntry: entry, system: sys}).ReplyError(fmt.Errorf("actor panic: %v", failure))
		}
	}
}

func (call *execution) recoverPanic() {
	if failure := recover(); failure != nil {
		call.reportPanic(failure)
	}
}

func (call *execution) reportPanic(failure any) {
	defer func() { _ = recover() }()
	p := call.scheduler.processor
	p.system.Logger().Error("actor call panic", "id", p.self(), "callKind", call.callKind.String(), "err", failure, "stack", ghelper.StackTrace())
}

func (call *execution) suspend() {
	if !call.drainOwnershipTransferred {
		call.drainOwnershipTransferred = true
		// The successor inherits the existing drainRunning role; it does not CAS it.
		go call.scheduler.drain()
	}
	call.holdingGate = false
	call.scheduler.executionGate.leave()
}

func (call *execution) resume() {
	call.scheduler.executionGate.enter(call)
	call.holdingGate = true
}
