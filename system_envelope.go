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

// recvEnvelope 是入站 gRPC 流收到远端信封后的统一入口。
// 处理顺序严格遵循「控制消息拦截 -> 目标合法性与归属校验 -> 内建 Actor 保护 -> Protobuf 解包 -> 停机准入 -> 本地/转发投递」。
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
	// 在查注册表与反序列化之前先校验目标 AID 合法性，防止畸形包穿透到路由层。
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
	// 提前解析可选的 sender，便于后续路由/解码出错时立即给远端 Ask 回错。
	var sender *ActorRef
	if s := envelope.GetSender(); s != "" {
		sender = newActorRefFromAID(s, x)
		if !sender.isValid() {
			sender = nil
		}
	}
	// 禁止对非本机地址的入站 direct 信封做二次转发，直接拒绝。
	if target.isDirect() && target.directAddress() != x.addr {
		x.Logger().Warn("recvEnvelope, refusing to forward non-local direct target",
			"actor", targetStr, "localAddr", x.addr)
		x.bestEffortRejectRemoteAsk(sender, target, message.WithErrCode(message.CodeActorNotFound, "direct target does not belong to this node"))
		return
	}
	// 保护内部框架 Actor 免受远端控制注入：write_stream 仅限本机调用，event_stream 仅接受业务广播事件。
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

// handleDecodeFailure 统一处理入站解包失败（类型未注册或反序列化出错）的错误回传分流：
//   - 若目标是本机回复端点（target.isAsk()），直接唤醒本地 pending 等待者；
//   - 若为普通 Tell 或无有效 Ask sender，仅记录日志不建连接；
//   - 若系统正常运行且 sender 属于集群已知成员，复用 replyFailure 按需建立反向写流立即回错（解决首次 Ask 超时）；
//   - 若系统正在停机或 sender 不在集群成员表中，退回 bestEffortRejectRemoteAsk，避免停机建流或拨号陌生地址。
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

// bestEffortRejectRemoteAsk 仅利用已存在的返程写流（或本机 pending 表）向远端 Ask 回错，
// 绝不新建写流、绝不向 routing.streams 写入新项、也不产生二次死信。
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
