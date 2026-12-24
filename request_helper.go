package grain

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"google.golang.org/protobuf/proto"
)

// Ask waits outside an actor handler. Cancellation stops waiting but cannot
// recall a delivered message. If ctx carries a deadline it governs the wait;
// otherwise the system's WithAskTimeout applies. Inside Receive use BaseActor.Ask
// or BaseActor.AskContext to permit reentry.
func Ask[T proto.Message](ctx context.Context, target *ActorRef, req proto.Message) (T, error) {
	return askImpl[T](ctx, nil, target, req, nil)
}

// askImpl 是外部 grain.Ask 与 Actor 内部重入 BaseActor.Ask 的统一实现。
// 当 call != nil（Actor 重入 Ask）时，严格按如下 defer LIFO 顺序保护单线程语义：
// 1. 先 suspend() 交班给后继 drainer 并释放 executionGate；
// 2. 投递请求并阻塞等待回复；
// 3. 返回或 panic 展开时先 cancelAsk 清理等待表，再 resume() 抢回执行许可，最后才进入用户的 defer/recover。
func askImpl[T proto.Message](ctx context.Context, asker *ActorRef, target *ActorRef, req proto.Message, call *execution) (T, error) {
	var zero T
	if ctx == nil {
		return zero, errors.New("grain: nil context")
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if target == nil {
		return zero, fmt.Errorf("%w: sender:%v", ErrNilTarget, asker)
	}
	if req == nil {
		return zero, ErrNilMessage
	}
	// Actor 发起 Ask 时优先在发起方所属 System 登记 pending 并路由，
	// 确保即使 target 来自另一个 System，发起方系统停机时也能立刻唤醒挂起的 handler。
	var sys *System
	if asker != nil {
		sys = asker.ownerSystem()
	}
	if sys == nil {
		sys = target.ownerSystem()
	}
	if sys == nil {
		return zero, errors.New("grain: ask target has no owning system")
	}
	requestID := sys.nextSnId()
	waiter := sys.registerAsk(requestID)
	if waiter == nil {
		return zero, ErrSystemStopping
	}
	if call != nil {
		call.suspend()
		defer call.resume()
	}
	defer sys.pending.cancelAsk(requestID, waiter)
	sys.tellEnvelope(mailboxEntry{
		target:   target,
		replySys: sys,
		msgSnId:  requestID,
		message:  req,
	})
	return awaitReply[T](ctx, waiter.ch, sys.config.askTimeout)
}

// askTimerPool 复用默认超时定时器（Go 1.23+ 定时器通道同步清空，Stop 后可直接安全 Reset 复用）。
var askTimerPool = sync.Pool{
	New: func() any {
		t := time.NewTimer(time.Hour)
		t.Stop()
		return t
	},
}

// awaitReply 阻塞等待回复、ctx 取消/截止时间，或在 ctx 无 deadline 时使用系统默认 askTimeout。
func awaitReply[T proto.Message](ctx context.Context, ch chan proto.Message, timeout time.Duration) (T, error) {
	var null T
	var timeoutC <-chan time.Time
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		timer := askTimerPool.Get().(*time.Timer)
		timer.Reset(timeout)
		defer func() {
			timer.Stop()
			askTimerPool.Put(timer)
		}()
		timeoutC = timer.C
	}
	select {
	case resp := <-ch:
		// 必须先匹配 *message.ErrCode 再匹配 T，避免 Ask[proto.Message] 把框架错误当成正常消息返回。
		switch msg := resp.(type) {
		case *message.ErrCode:
			if msg == nil {
				return null, errors.New("grain: nil error reply")
			}
			return null, decodeReplyError(msg)
		case T:
			return msg, nil
		default:
			return null, fmt.Errorf("msg type err, need:%v, now:%v",
				proto.MessageName(null), proto.MessageName(msg))
		}
	case <-timeoutC:
		return null, ErrAskTimeout
	case <-ctx.Done():
		return null, ctx.Err()
	}
}
