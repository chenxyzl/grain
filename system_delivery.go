package grain

import (
	"github.com/chenxyzl/grain/internal/message"
	"google.golang.org/protobuf/proto"
)

// maxForwardHops 限制跨节点消息转发的最大跳数，防止成员变更未收敛时在节点间无限 ping-pong。
const maxForwardHops uint32 = 4

func (x *System) tell(target *ActorRef, msg proto.Message) {
	// 普通 Tell 将 msgSnId 保持为 0，避免高频单向发送争用全局 askId 缓存行。
	x.tellEnvelope(mailboxEntry{target: target, message: msg})
}

// tellEnvelope 是框架内部所有消息投递的统一路由入口（支持本地直投、集群 Grain 路由与远端写流转发）。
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
	// 快路径：集群 Grain 已激活在本机注册表时直接本地投递，跳过路由表查找。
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

// sendToLocal 处理目标归属本节点的投递：
//   - 回复端点直接唤醒 pending 等待表；
//   - 远端抵达的 Poison 直接触发非阻塞 poison() 控制门闩，不经过满邮箱且不会误激活未运行的 Grain；
//   - 集群 Grain 未命中注册表时在此按需激活。
func (x *System) sendToLocal(entry mailboxEntry) {
	target := entry.target
	// 回复端点本质是 Future，直接按 snId 唤醒 pending 等待者，不走 Actor 邮箱。
	if target.isAsk() {
		x.pending.deliverReply(target.askSnId(), entry.message)
		return
	}
	proc := x.registry.lookup(target.ID())
	if proc == nil {
		// 对尚未激活的 Actor 发送 Poison 视为无操作，必须在按需激活之前拦截。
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

// sendToRemote 检查转发跳数上限，并将消息投递到对应远端节点的出站 write_stream Actor（按需创建）。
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

// replyFailure 在投递/处理失败时向等待中的 Ask 回传错误码。
// 停机期走 bestEffortRejectRemoteAsk，避免排空阶段再建新写流或触发内部错误消息的二次死信。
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
