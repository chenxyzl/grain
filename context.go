package grain

import (
	"google.golang.org/protobuf/proto"
)

// mailboxEntry 按值存放在邮箱环形队列中，使普通 Tell 投递零堆分配。
// 本地 Ask 仅记录 replySys != nil 与关联号 msgSnId，不提前构造 *ActorRef；
// 只有业务主动读取 ctx.Sender() 或进入死信/远端写流时才按需物化回复引用。
type mailboxEntry struct {
	target   *ActorRef     // 目标 Actor 引用
	sender   *ActorRef     // 显式发送方（远端 Ask 或带 sender 的投递）；本地 Ask 时为 nil
	replySys *System       // 非 nil 表示本消息是本地 Ask，回复直接投递到 replySys.pending[msgSnId]
	msgSnId  uint64        // 请求关联号（普通 Tell 为 0，避免争用全局 askId 缓存行）
	message  proto.Message // 实际业务消息载荷
	hops     uint32        // 跨节点转发跳数（防集群拓扑抖动时路由环路）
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

// Context 是传递给 Receive 的轻量值类型上下文，携带消息元数据与 Reply/Forward 能力。
// 按值传参让同步处理完全落在栈上（0 堆分配），同时允许业务按值保存或传入子协程做延迟/异步回复。
//
// 跨协程保留 Context 时的注意事项：
//   - Message() 返回的仍是共享的 proto.Message 指针；并发修改前需先 proto.Clone。
//   - 异步协程不得无同步访问 Actor 自身状态，也不得调用可重入的 BaseActor.Ask / AskContext。
type Context struct {
	mailboxEntry
	system *System
}

func (x Context) Target() *ActorRef { return x.target }

// Sender 返回发送方引用（普通 Tell 返回 nil）。
// 本地 Ask 每次调用会按需构造新的 *ActorRef；逻辑身份比较请用 ID()，同一 handler 内多次使用建议存局部变量。
func (x Context) Sender() *ActorRef      { return x.senderRef() }
func (x Context) Message() proto.Message { return x.message }
func (x Context) MessageID() uint64      { return x.msgSnId }

// Reply 向当前请求的发起方回复消息：
// 本地 Ask 走直达快路径（直接写 pending 等待表，零路由、零引用分配）；远端 Ask 则经由 tellEnvelope 走写流回传。
func (x Context) Reply(message proto.Message) {
	if message == nil {
		if x.system != nil {
			x.system.Logger().Error("reply message is nil", "target", x.target)
		}
		return
	}
	// 快路径：本地 Ask 直接交付到发起方系统的 pending 表，绕过路由与 ActorRef 分配。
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

// Forward 将当前消息原样转发给 target，保留原始 sender/replySys、msgSnId 与 hops，
// 使下游目标可以直接 Reply 给最初的请求方。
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
