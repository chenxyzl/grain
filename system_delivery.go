package grain

import (
	"github.com/chenxyzl/grain/internal/message"
	"google.golang.org/protobuf/proto"
)

func (x *System) tellWithSender(target ActorRef, msg proto.Message, sender ActorRef, msgSnId uint64) {
	if target == nil {
		x.Logger().Error("target actor is nil")
		return
	}
	if target.isDirect() {
		targetAddr := target.directAddress()
		if targetAddr == x.addr {
			x.sendToLocal(target, msg, sender, msgSnId)
		} else {
			x.sendToRemote(x.routing.resolve(x, target), target, msg, sender, msgSnId)
		}
	} else {
		//fast path: already registered locally
		if proc := x.registry.lookup(target.ID()); proc != nil {
			if _, ok := msg.(*message.Poison); ok {
				proc.poison()
				return
			}
			proc.send(newContext(proc.self(), sender, msg, msgSnId, x))
		} else {
			route := x.routing.resolve(x, target)
			ownerAddress := route.address
			if ownerAddress == "" {
				// Fail a waiting Ask NOW rather than wait out askTimeout: "no node hosts this
				// kind" is as decidable here as a missing actor or a dead mailbox.
				if sender != nil && sender.isAsk() {
					sender.Tell(message.WithErrCode(message.CodeActorNotFound, "actor kind is not hosted by any node in the cluster"))
				}
				x.Logger().Error("actor kind not in cluster",
					"actor", target, "msgName", proto.MessageName(msg))
				// no mailbox was involved, so Owner is nil
				x.emitDeadLetter(DeadLetter{Target: target, Sender: sender, Message: msg,
					MsgSnId: msgSnId, Reason: DeadLetterReasonNoOwner})
				return
			}
			if ownerAddress == x.addr {
				// this node owns the kind; sendToLocal activates on demand, after its poison check
				x.sendToLocal(target, msg, sender, msgSnId)
			} else {
				x.sendToRemote(route, target, msg, sender, msgSnId)
			}
		}
	}
}

func (x *System) tell(target ActorRef, msg proto.Message) {
	x.tellWithSender(target, msg, nil, x.nextSnId())
}

func (x *System) sendToLocal(target ActorRef, msg proto.Message, sender ActorRef, msgSnId uint64) {
	// reply target: delivered by snId via the pending table — a reply is a future, not an actor
	if target.isAsk() {
		x.pending.deliverReply(target.askSnId(), msg)
		return
	}
	proc := x.registry.lookup(target.ID())
	if proc == nil {
		// Poison for a non-running actor is a no-op, and must be checked BEFORE the on-demand
		// activation below: else stopping a dormant grain runs its full Started() then
		// PreStop(), which for a grain that persists in PreStop overwrites its real state.
		if _, ok := msg.(*message.Poison); ok {
			return
		}
		err := ErrActorNotFound
		if target.isCluster() {
			proc, err = x.activateClusterActor(target)
		}
		if err != nil {
			x.failDelivery(target, sender, msg, msgSnId, err)
			return
		}
	} else if _, ok := msg.(*message.Poison); ok {
		// Remote Poison uses the same non-blocking control latch as local Poison so a full
		// mailbox cannot drop a stop request. Ordering with prior Tell messages on the same
		// gRPC stream is preserved because poison drains already-queued messages before PreStop.
		proc.poison()
		return
	}
	proc.send(newContext(proc.self(), sender, msg, msgSnId, x))
}

func (x *System) sendToRemote(route resolvedRoute, target ActorRef, msg proto.Message, sender ActorRef, msgSnId uint64) {
	targetAddress, writeStreamActorRef := route.address, route.stream
	//get, or spawn idempotently: senders race here and a duplicate-id panic kills the process
	proc := x.registry.lookup(writeStreamActorRef.ID())
	if proc == nil {
		opts := newOpts(func() Actor {
			return newStreamWriterActor(targetAddress, x.config.dialOptions, x.config.callOptions)
		}, withBuiltinKind(writeStreamActorRef.Kind()), WithStopFirst(false), WithMailboxMaxSize(x.config.writeStreamMailboxMaxSize))
		opts.selfRef = writeStreamActorRef
		var err error
		proc, err = getOrSpawnProcessor(x, opts)
		if err != nil {
			x.failDelivery(target, sender, msg, msgSnId, err)
			return
		}
	}
	proc.send(newContext(target, sender, msg, msgSnId, x))
}

func (x *System) Poison(ref ActorRef) {
	if ref == nil {
		return
	}
	// local: the non-blocking control signal (never blocks on a full mailbox, safe under
	// registry locks). remote: poison travels as an ordinary message.
	if proc := x.registry.lookup(ref.ID()); proc != nil {
		proc.poison()
		return
	}
	x.tell(ref, msgPoison)
}

func (x *System) failDelivery(target, sender ActorRef, msg proto.Message, id uint64, err error) {
	if sender != nil && sender.isAsk() {
		sender.Tell(encodeReplyError(err))
	}
	reason := err.Error()
	switch err {
	case ErrSystemStopping:
		reason = DeadLetterReasonStopped
	case ErrActorNotFound:
		reason = DeadLetterReasonNotFound
	}
	x.emitDeadLetter(DeadLetter{Target: target, Sender: sender, Message: msg, MsgSnId: id, Reason: reason})
}
