package grain

import (
	"github.com/chenxyzl/grain/internal/message"
	"google.golang.org/protobuf/proto"
)

const maxForwardHops uint32 = 4

func (x *System) tell(target *ActorRef, msg proto.Message) {
	// Ordinary Tell leaves msgSnId == 0 to avoid contending on the global askId cache line.
	x.tellEnvelope(mailboxEntry{target: target, message: msg})
}

func (x *System) tellEnvelope(entry mailboxEntry) {
	target := entry.target
	if target == nil {
		if entry.isAsk() {
			x.replyFailure(entry, encodeReplyError(ErrNilTarget))
		}
		x.Logger().Error("target actor is nil")
		return
	}
	if entry.message == nil {
		x.Logger().Error("message is nil", "target", target)
		return
	}
	if target.isDirect() {
		if target.directAddress() == x.addr {
			x.sendToLocal(entry)
		} else {
			x.sendToRemote(x.routing.resolve(x, target), entry)
		}
		return
	}
	if !target.isCluster() {
		x.failDelivery(entry, ErrActorNotFound)
		return
	}
	// Fast path: cluster grain already registered locally.
	if proc := x.registry.lookup(target.ID()); proc != nil {
		if _, ok := entry.message.(*message.Poison); ok {
			proc.poison()
			return
		}
		entry.target = proc.self()
		proc.send(entry)
		return
	}
	route := x.routing.resolve(x, target)
	if route.address == "" {
		if entry.isAsk() {
			x.replyFailure(entry, message.WithErrCode(message.CodeActorNotFound, "actor kind is not hosted by any node in the cluster"))
		}
		x.Logger().Error("actor kind not in cluster",
			"actor", target, "msgName", proto.MessageName(entry.message))
		x.emitDeadLetter(DeadLetter{
			Target:  target,
			Sender:  entry.senderRef(),
			Message: entry.message,
			MsgSnId: entry.msgSnId,
			Reason:  DeadLetterReasonNoOwner,
		})
		return
	}
	if route.address == x.addr {
		x.sendToLocal(entry)
		return
	}
	x.sendToRemote(route, entry)
}

func (x *System) sendToLocal(entry mailboxEntry) {
	target := entry.target
	// reply target: delivered by snId via the pending table — a reply is a future, not an actor.
	if target.isAsk() {
		x.pending.deliverReply(target.askSnId(), entry.message)
		return
	}
	proc := x.registry.lookup(target.ID())
	if proc == nil {
		// Poison for a non-running actor is a no-op, checked BEFORE on-demand activation.
		if _, ok := entry.message.(*message.Poison); ok {
			return
		}
		err := ErrActorNotFound
		if target.isCluster() {
			proc, err = x.activateClusterActor(target)
		}
		if err != nil {
			x.failDelivery(entry, err)
			return
		}
	} else if _, ok := entry.message.(*message.Poison); ok {
		proc.poison()
		return
	}
	entry.target = proc.self()
	proc.send(entry)
}

func (x *System) sendToRemote(route resolvedRoute, entry mailboxEntry) {
	if entry.hops >= maxForwardHops {
		x.Logger().Warn("remote forward hop limit exceeded",
			"target", entry.target, "hops", entry.hops, "dest", route.address)
		x.failDelivery(entry, ErrForwardHopLimit)
		return
	}
	targetAddress, writeStreamActorRef := route.address, route.stream
	if writeStreamActorRef == nil {
		x.failDelivery(entry, ErrRemoteUnreachable)
		return
	}
	proc := x.registry.lookup(writeStreamActorRef.ID())
	if proc == nil {
		opts, err := newOpts(func() Actor {
			return newStreamWriterActor(targetAddress, x.config.dialOptions, x.config.callOptions)
		}, withBuiltinKind(writeStreamActorRef.Kind()), WithStopFirst(false), WithMailboxMaxSize(x.config.writeStreamMailboxMaxSize))
		if err != nil {
			x.failDelivery(entry, err)
			return
		}
		opts.selfRef = writeStreamActorRef
		proc, err = getOrSpawnProcessor(x, opts)
		if err != nil {
			x.failDelivery(entry, err)
			return
		}
	}
	proc.send(entry)
}

func (x *System) Poison(ref *ActorRef) {
	if ref == nil {
		return
	}
	// local: non-blocking control latch. remote: poison travels as an ordinary message.
	if proc := x.registry.lookup(ref.ID()); proc != nil {
		proc.poison()
		return
	}
	x.tell(ref, msgPoison)
}

func (x *System) replyFailure(entry mailboxEntry, errMsg *message.ErrCode) {
	if entry.replySys != nil {
		entry.replySys.pending.deliverReply(entry.msgSnId, errMsg)
		return
	}
	if entry.sender != nil && entry.sender.isAsk() {
		if entry.sender.directAddress() == x.addr {
			x.pending.deliverReply(entry.sender.askSnId(), errMsg)
			return
		}
		// During shutdown never spawn new return streams or emit secondary dead letters.
		if x.isStopping() {
			x.bestEffortRejectRemoteAsk(entry.sender, entry.target, errMsg)
			return
		}
		x.tellEnvelope(mailboxEntry{target: entry.sender, message: errMsg})
	}
}

func (x *System) failDelivery(entry mailboxEntry, err error) {
	if entry.isAsk() {
		x.replyFailure(entry, encodeReplyError(err))
	}
	reason := err.Error()
	switch err {
	case ErrSystemStopping, ErrActorStopped:
		reason = DeadLetterReasonStopped
	case ErrActorNotFound:
		reason = DeadLetterReasonNotFound
	case ErrForwardHopLimit:
		reason = DeadLetterReasonHopLimit
	case ErrRemoteUnreachable:
		reason = DeadLetterReasonUnreachable
	}
	x.emitDeadLetter(DeadLetter{
		Target:  entry.target,
		Sender:  entry.senderRef(),
		Message: entry.message,
		MsgSnId: entry.msgSnId,
		Reason:  reason,
	})
}
