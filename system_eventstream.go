package grain

import (
	"github.com/chenxyzl/grain/internal/message"
	"google.golang.org/protobuf/proto"
)

// Subscribe binds the event to an actor address. A replacement with the same
// ID inherits it until Unsubscribe or system shutdown.
func (x *System) Subscribe(ref ActorRef, msg proto.Message) {
	if !x.running() {
		return
	}
	x.tell(x.eventStream, &message.Subscribe{ActorId: ref.ID(), EventName: string(proto.MessageName(msg))})
}

// Unsubscribe also accepts cleanup from PreStop until the event mailbox closes.
func (x *System) Unsubscribe(ref ActorRef, msg proto.Message) {
	if !x.lifecycle.current().servicesAvailable() {
		return
	}
	x.tell(x.eventStream, &message.Unsubscribe{ActorId: ref.ID(), EventName: string(proto.MessageName(msg))})
}

// PublishLocal publish local event
func (x *System) PublishLocal(msg proto.Message) {
	if !x.running() {
		return
	}
	x.tell(x.eventStream, msg)
}

// PublishGlobal publish cluster global event
func (x *System) PublishGlobal(msg proto.Message) {
	if !x.running() {
		return
	}
	x.tell(x.eventStream, &message.BroadcastPublishProtoWrapper{Message: msg})
}
