package grain

import (
	"fmt"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/remote"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// Wire names of internal framework control messages guarded on inbound envelopes.
var (
	msgNameInitialize  = string(proto.MessageName(msgInitialize))
	msgNamePoison      = string(proto.MessageName(msgPoison))
	msgNameSubscribe   = string(proto.MessageName((*message.Subscribe)(nil)))
	msgNameUnsubscribe = string(proto.MessageName((*message.Unsubscribe)(nil)))
)

func (x *System) recvEnvelope(envelope *remote.Envelope) {
	if envelope == nil {
		x.Logger().Error("recvEnvelope, nil envelope")
		return
	}
	msgName := envelope.GetMsgName()
	if msgName == msgNameInitialize {
		x.Logger().Error("recvEnvelope, refusing a remote framework control message",
			"actor", envelope.GetTarget(), "msgName", msgName)
		return
	}
	// Validate target BEFORE any registry lookup or protobuf unmarshalling.
	targetStr := envelope.GetTarget()
	if targetStr == "" {
		x.Logger().Error("recvEnvelope, empty target", "msgName", msgName)
		return
	}
	target := newActorRefFromAID(targetStr, x)
	if !target.isValid() {
		x.Logger().Error("recvEnvelope, invalid target", "actor", targetStr, "msgName", msgName)
		return
	}
	// Parse optional sender early so decode/routing errors can fail-fast a waiting remote Ask.
	var sender *ActorRef
	if s := envelope.GetSender(); s != "" {
		sender = newActorRefFromAID(s, x)
		if !sender.isValid() {
			sender = nil
		}
	}
	// Never re-forward an inbound direct envelope aimed at another node.
	if target.isDirect() && target.directAddress() != x.addr {
		x.Logger().Warn("recvEnvelope, refusing to forward non-local direct target",
			"actor", targetStr, "localAddr", x.addr)
		x.bestEffortRejectRemoteAsk(sender, target, message.WithErrCode(message.CodeActorNotFound, "direct target does not belong to this node"))
		return
	}
	// Protect internal framework actors from remote control injection: outbound write_stream
	// actors are strictly local, and system actors (event_stream) only accept user broadcasts.
	if target.Kind() == defaultWriteStreamKind {
		x.Logger().Warn("recvEnvelope, refusing remote envelope targeting write_stream",
			"actor", targetStr, "msgName", msgName)
		x.bestEffortRejectRemoteAsk(sender, target, message.WithErrCode(message.CodeActorNotFound, "cannot target internal write_stream remotely"))
		return
	}
	if target.Kind() == defaultSystemKind && (msgName == msgNamePoison || msgName == msgNameSubscribe || msgName == msgNameUnsubscribe) {
		x.Logger().Warn("recvEnvelope, refusing remote control message targeting system actor",
			"actor", targetStr, "msgName", msgName)
		x.bestEffortRejectRemoteAsk(sender, target, message.WithErrCode(message.CodeActorNotFound, "cannot send control message to system actor remotely"))
		return
	}
	typ, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName(msgName))
	if err != nil {
		x.Logger().Error("recvEnvelope, unregister msg type", "actor", targetStr, "msgName", msgName, "err", err)
		x.handleDecodeFailure(sender, target, message.WithErr(fmt.Sprintf("unregistered message type: %s", msgName)))
		return
	}
	bodyMsg := typ.New().Interface()
	if err := proto.Unmarshal(envelope.GetContent(), bodyMsg); err != nil {
		x.Logger().Error("recvEnvelope, msg unmarshal err", "actor", targetStr, "msgName", msgName, "err", err)
		x.handleDecodeFailure(sender, target, message.WithErr(fmt.Sprintf("unmarshal %s failed: %v", msgName, err)))
		return
	}
	if x.isStopping() {
		// No forwarding or activation during teardown. Replies can still race shutdown wakeup.
		if target.isAsk() && target.isDirect() && target.directAddress() == x.addr {
			x.pending.deliverReply(target.askSnId(), bodyMsg)
			return
		}
		x.bestEffortRejectRemoteAsk(sender, target, message.WithErrCode(message.CodeSystemStopping, "actor system is stopping"))
		x.emitDeadLetter(DeadLetter{
			Target:  target,
			Sender:  sender,
			Message: bodyMsg,
			MsgSnId: envelope.GetMsgSnId(),
			Reason:  DeadLetterReasonStopped,
		})
		return
	}
	hops := envelope.GetHops()
	if hops == 0 {
		hops = 1
	}
	x.tellEnvelope(mailboxEntry{
		target:  target,
		sender:  sender,
		msgSnId: envelope.GetMsgSnId(),
		message: bodyMsg,
		hops:    hops,
	})
}

// handleDecodeFailure routes a wire decode error (unregistered message type or corrupt
// protobuf payload) back to the waiting Ask:
//   - Local reply endpoints (target.isAsk()) wake the local pending waiter directly.
//   - Ordinary Tells or envelopes without a valid Ask sender log only and open no stream.
//   - While running, known cluster members reuse replyFailure so even a first-time Ask
//     without an existing return stream fails fast instead of waiting for ErrAskTimeout.
//   - While stopping or for unknown/untrusted sender addresses, fall back to
//     bestEffortRejectRemoteAsk so we never dial arbitrary addresses or spawn streams on shutdown.
func (x *System) handleDecodeFailure(sender *ActorRef, target *ActorRef, errMsg *message.ErrCode) {
	if target.isAsk() {
		x.pending.deliverReply(target.askSnId(), errMsg)
		return
	}
	if sender == nil || !sender.isDirect() || !sender.isAsk() {
		return
	}
	if sender.directAddress() == x.addr {
		x.pending.deliverReply(sender.askSnId(), errMsg)
		return
	}
	if !x.isStopping() && x.isClusterMemberAddr(sender.directAddress()) {
		x.replyFailure(mailboxEntry{target: target, sender: sender}, errMsg)
		return
	}
	x.bestEffortRejectRemoteAsk(sender, target, errMsg)
}

func (x *System) isClusterMemberAddr(addr string) bool {
	if addr == "" {
		return false
	}
	nodes, _ := x.clusterProvider.nodeSnapshot()
	for i := range nodes {
		if nodes[i].Address == addr {
			return true
		}
	}
	return false
}

// bestEffortRejectRemoteAsk replies to a remote Ask using an already-open return stream (or
// local pending table) without spawning new streams or emitting secondary dead letters.
func (x *System) bestEffortRejectRemoteAsk(sender *ActorRef, target *ActorRef, errMsg *message.ErrCode) {
	if sender == nil || !sender.isDirect() || !sender.isAsk() || target.isAsk() {
		return
	}
	if sender.directAddress() == x.addr {
		x.pending.deliverReply(sender.askSnId(), errMsg)
		return
	}
	if streamRef := x.routing.lookupStreamRef(sender.directAddress()); streamRef != nil {
		if proc := x.registry.lookup(streamRef.ID()); proc != nil {
			proc.enqueue(mailboxEntry{target: sender, message: errMsg})
		}
	}
}
