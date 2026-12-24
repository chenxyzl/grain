package grain

import (
	"github.com/chenxyzl/grain/internal/message"
	"google.golang.org/protobuf/proto"
)

// Subscribe binds the event to an actor address. A replacement with the same
// ID inherits it until Unsubscribe or system shutdown.
func (x *System) Subscribe(ref *ActorRef, msg proto.Message) {
	if !x.running() || ref == nil || msg == nil {
		return
	}
	eventName := string(proto.MessageName(msg))
	if eventName == "" {
		return
	}
	x.tell(x.eventStream, &message.Subscribe{ActorId: ref.ID(), EventName: eventName})
}

// Unsubscribe also accepts cleanup from PreStop until the event mailbox closes.
func (x *System) Unsubscribe(ref *ActorRef, msg proto.Message) {
	if !x.lifecycle.current().servicesAvailable() || ref == nil || msg == nil {
		return
	}
	eventName := string(proto.MessageName(msg))
	if eventName == "" {
		return
	}
	x.tell(x.eventStream, &message.Unsubscribe{ActorId: ref.ID(), EventName: eventName})
}

// PublishLocal publishes a local event on this node.
func (x *System) PublishLocal(msg proto.Message) {
	if !x.running() || msg == nil {
		return
	}
	x.tell(x.eventStream, msg)
}

// PublishGlobal publishes a cluster-wide event.
func (x *System) PublishGlobal(msg proto.Message) {
	if !x.running() || msg == nil {
		return
	}
	x.tell(x.eventStream, &message.BroadcastPublishProtoWrapper{Message: msg})
}
