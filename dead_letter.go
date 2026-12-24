package grain

import (
	"github.com/chenxyzl/grain/internal/ghelper"
	"google.golang.org/protobuf/proto"
)

// Dead-letter reasons.
const (
	DeadLetterReasonOverflow    = "mailbox overflow"            // mailbox full and at max capacity
	DeadLetterReasonStopped     = "actor stopped"               // target actor already stopped
	DeadLetterReasonNotFound    = "actor not found"             // target not registered and could not be activated
	DeadLetterReasonNoOwner     = "kind not hosted by any node" // cluster ref whose kind no node hosts
	DeadLetterReasonUnreachable = "remote node unreachable"     // outbound stream to peer failed
	DeadLetterReasonHopLimit    = "forward hop limit exceeded"  // remote forwarding exceeded maxForwardHops
)

// DeadLetter describes an undeliverable message, surfaced to the DeadLetterHandler set via
// WithDeadLetter (defaults to a WARN log).
type DeadLetter struct {
	Target  *ActorRef // intended recipient; for a cross-node send the remote actor
	Owner   *ActorRef // actor whose mailbox rejected it (nil if no mailbox was involved)
	Sender  *ActorRef // may be nil
	Message proto.Message
	MsgSnId uint64
	Reason  string
}

// DeadLetterHandler receives undeliverable messages. Invoked on the sender's goroutine, so it
// must be fast and non-blocking. A panic in it is recovered and logged, not propagated.
type DeadLetterHandler func(DeadLetter)

func (x *System) emitDeadLetter(dl DeadLetter) {
	if h := x.config.deadLetterHandler; h != nil {
		defer func() {
			if err := recover(); err != nil {
				x.Logger().Error("dead letter handler panic",
					"owner", dl.Owner, "target", dl.Target, "reason", dl.Reason,
					"err", err, "stack", ghelper.StackTrace())
			}
		}()
		h(dl)
		return
	}
	x.Logger().Warn("dead letter",
		"owner", dl.Owner, "target", dl.Target,
		"msgName", proto.MessageName(dl.Message), "reason", dl.Reason)
}
