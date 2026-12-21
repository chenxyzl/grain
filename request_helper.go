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
func Ask[T proto.Message](ctx context.Context, target ActorRef, req proto.Message) (T, error) {
	return askImpl[T](ctx, nil, target, req, nil)
}

// askImpl pairs suspension with restoration before returning or unwinding into
// user defers. Pending cleanup precedes resume, which can wait for another handler.
func askImpl[T proto.Message](ctx context.Context, asker ActorRef, target ActorRef, req proto.Message, call *execution) (T, error) {
	var zero T
	if ctx == nil {
		return zero, errors.New("grain: nil context")
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if target == nil {
		return zero, fmt.Errorf("ask target is nil, sender:%v", asker)
	}
	// When an actor asks, register pending state and route from the ASKING system
	// so its shutdown always wakes the suspended handler even for foreign ActorRefs.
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
	reply := sys.registerAsk(requestID)
	if reply == nil {
		return zero, ErrSystemStopping
	}
	if call != nil {
		call.suspend()
		defer call.resume()
	}
	defer sys.pending.cancelAsk(requestID)
	sys.tellWithSender(target, req, newReplyRef(requestID, sys.addr, sys), requestID)
	return awaitReply[T](ctx, reply, sys.config.askTimeout)
}

// askTimerPool reuses per-Ask timeout timers, avoiding the ~3 allocations time.NewTimer costs
// per Ask. A timer's lifetime is fully scoped to one awaitReply call (Reset on borrow, Stop +
// return on release), so concurrent and nested/reentrant Asks each hold their own.
var askTimerPool = sync.Pool{
	New: func() any {
		t := time.NewTimer(time.Hour)
		t.Stop()
		return t
	},
}

// awaitReply blocks for a reply, ctx cancellation/deadline, or the default timeout when ctx
// has no deadline, then decodes it into T. Nil error = success.
func awaitReply[T proto.Message](ctx context.Context, ch chan proto.Message, timeout time.Duration) (T, error) {
	var null T
	var timeoutC <-chan time.Time
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		timer := askTimerPool.Get().(*time.Timer)
		timer.Reset(timeout)
		defer func() {
			// Go 1.23+: Stop plus Reset-on-next-borrow cleans a fired-but-unread C, so no manual drain
			timer.Stop()
			askTimerPool.Put(timer)
		}()
		timeoutC = timer.C
	}
	select {
	case resp := <-ch:
		// The framework sentinels are matched BEFORE T on purpose: both are themselves
		// proto.Messages, so a `case T` placed first would hand them back as successful replies
		// whenever T is an interface (Ask[proto.Message]). Consequence: Ask[*message.ErrCode]
		// reports an error rather than returning the ErrCode as a value.
		switch msg := resp.(type) {
		case *message.Poison:
			return null, errors.New("ask reply poisoned")
		case *message.ErrCode:
			if msg == nil {
				return null, errors.New("nil error reply")
			}
			return null, decodeReplyError(msg)
		case T:
			return msg, nil
		case error:
			return null, errors.New(msg.Error())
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
