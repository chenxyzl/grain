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

// execution 是单个 drainer 协程私有的执行状态（从 executionPool 复用）。
// 普通消息由同一 drainer 连续排空；一旦在 Receive 内首次发起重入 Ask，排空职责会交接给后继
// drainer，本 execution 恢复后只负责完成当前这一条消息的处理便退出。
type execution struct {
	scheduler                 *mailboxScheduler
	callKind                  callKind // 当前处于 start / receive / stop 哪个阶段（决定是否允许 Ask）
	drainOwnershipTransferred bool     // 是否已因首次重入 Ask 将邮箱排空职责交接给后继 drainer
	holdingGate               bool     // 当前是否持有 executionGate 锁（供 defer 清理判断是否需要 leave）
	callAccounted             bool     // 当前消息是否已计入 unfinishedCalls（供 defer 清理准确扣减）
	goroutineID               uint64   // 本 drainer 协程启动时缓存的 Goid
}

func (call *execution) reset(s *mailboxScheduler, goid uint64) {
	call.scheduler = s
	call.callKind = callReceive
	call.drainOwnershipTransferred = false
	call.holdingGate = false
	call.callAccounted = false
	call.goroutineID = goid
}

// invoke 在已持有执行许可的前提下执行单条入队消息（Initialize / Poison / 业务 Receive）。
func (call *execution) invoke(entry mailboxEntry) {
	p := call.scheduler.processor
	// 通过非闭包 defer 捕获 panic，既零分配又能在 Receive panic 时立刻向等待中的 Ask 回错。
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

// suspend 在 Actor 发起重入 Ask 等待回复前调用：
// 1. 若尚未交班，先启动一个后继 drainer 接管排空职责（允许回环或其它消息继续处理，避免死锁）；
// 2. 释放 executionGate 执行许可，让后继 drainer 或其他已就绪的 Ask 可以进入 Actor。
func (call *execution) suspend() {
	if !call.drainOwnershipTransferred {
		call.drainOwnershipTransferred = true
		// 后继 drainer 直接继承当前已有的 drainRunning 身份，不需要重新 CAS。
		go call.scheduler.drain()
	}
	call.holdingGate = false
	call.scheduler.executionGate.leave()
}

// resume 在 Ask 收到回复/超时/取消后调用，重新抢回 executionGate 执行许可再继续执行 handler。
func (call *execution) resume() {
	call.scheduler.executionGate.enter(call)
	call.holdingGate = true
}
