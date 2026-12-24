package grain

import (
	"google.golang.org/protobuf/proto"
)

// mailboxEntry is stored by value inside the mailbox ring buffer so ordinary Tell sends
// incur zero heap allocations. Local Ask replies carry replySys != nil with correlation id
// in msgSnId, only materializing a *ActorRef if the handler explicitly reads ctx.Sender()
// or hits dead letters.
type mailboxEntry struct {
	target   *ActorRef
	sender   *ActorRef
	replySys *System // non-nil iff this entry is a local Ask (correlation id == msgSnId)
	msgSnId  uint64
	message  proto.Message
	hops     uint32
}

func (e mailboxEntry) isAsk() bool {
	return e.replySys != nil || (e.sender != nil && e.sender.isAsk())
}

func (e mailboxEntry) senderRef() *ActorRef {
	if e.sender != nil {
		return e.sender
	}
	if e.replySys != nil {
		return newReplyRef(e.msgSnId, e.replySys)
	}
	return nil
}

// Context is a lightweight value carrying metadata and reply/forward helpers for one message
// delivered to Receive. Passing by value keeps synchronous handlers allocation-free on the
// stack while allowing callers to copy Context by value and retain it across goroutines for
// asynchronous or deferred Reply/ReplyError/Forward calls.
//
// Concurrency caveats when retaining Context outside Receive:
//   - Message() still returns the shared proto.Message pointer; proto.Clone before mutating
//     concurrently.
//   - Async goroutines must not access actor fields without synchronization, and must not
//     call reentrant BaseActor.Ask or AskContext.
type Context struct {
	mailboxEntry
	system *System
}

func (x Context) Target() *ActorRef { return x.target }

// Sender returns the sender reference, or nil for fire-and-forget Tell.
// For local Asks, each call may construct a fresh *ActorRef; compare logical identity with
// ID() and store the result in a local variable if reused within a handler.
func (x Context) Sender() *ActorRef      { return x.senderRef() }
func (x Context) Message() proto.Message { return x.message }
func (x Context) MessageID() uint64      { return x.msgSnId }

func (x Context) Reply(message proto.Message) {
	if message == nil {
		if x.system != nil {
			x.system.Logger().Error("reply message is nil", "target", x.target)
		}
		return
	}
	// Fast path: local Ask reply bypasses routing and ActorRef allocation.
	if x.replySys != nil {
		x.replySys.pending.deliverReply(x.msgSnId, message)
		return
	}
	if x.sender != nil && x.sender.isAsk() && x.sender.system == x.system && x.sender.directAddress() == x.system.addr {
		x.system.pending.deliverReply(x.sender.askSnId(), message)
		return
	}
	if x.system == nil {
		return
	}
	x.system.tellEnvelope(mailboxEntry{
		target:  x.sender,
		sender:  x.target,
		msgSnId: x.msgSnId,
		message: message,
	})
}

// Forward re-sends this message to target as-is, keeping the original sender/reply endpoint and
// msgSnId so target replies directly to the original caller.
func (x Context) Forward(target *ActorRef) {
	if x.system == nil {
		return
	}
	x.system.tellEnvelope(mailboxEntry{
		target:   target,
		sender:   x.sender,
		replySys: x.replySys,
		msgSnId:  x.msgSnId,
		message:  x.message,
		hops:     x.hops,
	})
}

func (x Context) ReplyError(err error) {
	if err == nil {
		return
	}
	x.Reply(encodeReplyError(err))
}
