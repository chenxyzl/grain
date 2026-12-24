package grain

import "sync/atomic"

type actorLifecycle uint8

const (
	actorInitializing actorLifecycle = iota
	actorStarting
	actorStarted
	actorStopping
	actorStopped
)

// actorLifecycleState 管理单个 Actor 实例的生命周期阶段。
// lifecycleState 与 clusterRegistrationOwned 仅在持有 executionGate 执行许可时访问；
// stopRequested 可能由任意发送方触发，因此使用独立原子门闩。
type actorLifecycleState struct {
	lifecycleState           actorLifecycle
	stopRequested            atomic.Bool
	clusterRegistrationOwned bool
}

// start 执行一次性的激活初始化：先抢占集群唯一激活锁（仅集群 Grain），再回调业务 Started()。
// 若任一步返回 error、panic 或 Goexit，通过 defer 直接走 stop() 清理残留消息与集群锁，且跳过 PreStop()。
func (l *actorLifecycleState) start(call *execution) {
	if l.lifecycleState != actorInitializing {
		return
	}
	p := call.scheduler.processor
	l.lifecycleState = actorStarting
	started := false
	defer func() {
		if !started {
			l.stop(call)
		}
	}()
	acquired, err := p.system.registerClusterActor(p.self())
	if err != nil {
		p.system.Logger().Error("register to cluster failed, stop self", "id", p.self(), "err", err)
		return
	}
	l.clusterRegistrationOwned = acquired
	if err := p.receiver.Started(); err != nil {
		p.system.Logger().Error("actor Started failed, stop self", "id", p.self(), "err", err)
		return
	}
	l.lifecycleState = actorStarted
	started = true
}

// stop 负责 Actor 的终态回收。利用 defer LIFO 严格保证清理顺序：
// 1. 立即关闭邮箱/定时器入队并置位 stopRequested；
// 2. 若此前 Started() 成功，执行 PreStop()；
// 3. 将竞争窗口中残留的队列消息转为死信并回复等待中的 Ask；
// 4. 释放本实例持有的集群激活锁；
// 5. 最后置 drainStopped 并从本地 registry 注销（唤醒停机等待并允许同名新实例激活）。
func (l *actorLifecycleState) stop(call *execution) {
	if l.lifecycleState == actorStopped || l.lifecycleState == actorStopping {
		return
	}
	p := call.scheduler.processor
	runPreStop := l.lifecycleState == actorStarted
	l.lifecycleState = actorStopping
	// 启动失败可能绕过 poison() 直接进入 stop()，因此这里统一关入队并置位 stopRequested。
	p.closeAdmission()
	l.stopRequested.Store(true)
	defer func() {
		// 最后一步注销：移除 registry 才会通知停机排空完成，并放行同名重建。
		l.lifecycleState = actorStopped
		call.scheduler.drainStatus.Store(int32(drainStopped))
		p.system.registry.remove(p.self().ID(), p)
	}()
	defer func() {
		if l.clusterRegistrationOwned {
			if err := p.system.unregisterClusterActor(p.self()); err != nil {
				p.system.Logger().Warn("unregister from cluster failed, stale routing entry may remain", "id", p.self(), "err", err)
			}
		}
	}()
	// 在仍持有集群锁且尚未注销 registry 前，先把队列中未消费的请求转死信并立即给 Ask 回错。
	defer func() {
		for {
			entry, ok := p.mailbox.Pop()
			if !ok {
				break
			}
			p.toDeadLetter(entry, DeadLetterReasonStopped)
		}
	}()
	if runPreStop {
		call.callKind = callStop
		p.receiver.PreStop()
	}
}
