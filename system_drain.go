package grain

import "time"

type drainPhase string

const (
	business     drainPhase = "business"
	lateBusiness drainPhase = "late business"
	events       drainPhase = "events"
	writers      drainPhase = "writers"

	minInfraDrainGraceCap = 2 * time.Second
)

func phaseOf(v *processorMailBox) drainPhase {
	switch v.self().Kind() {
	case defaultWriteStreamKind:
		return writers
	case defaultSystemKind:
		return events
	}
	if !v.poisonFirstOnQuit {
		return lateBusiness
	}
	return business
}

// drainAllActors 按依赖顺序分四阶段排空全节点 Actor：
//  1. business（普通业务 Actor）
//  2. lateBusiness（WithStopFirst(false) 的延迟退出业务 Actor）
//  3. events（全局事件流 Actor，确保业务 PreStop 中的 Unsubscribe 有机会落库）
//  4. writers（出站写流 Actor，确保在途回复与退订尽量发往对端）
//
// 返回值 (businessDrained, allDrained) 中，businessDrained 直接决定能否安全撤销 etcd lease：
// 只要仍有业务 Actor 未排空，就绝不能主动撤销租约，否则集群 Grain 激活锁会提前释放导致其他节点双活；
// 反之，若业务已全部排空而仅写流对端失联超时，则仍可安全撤销租约。
func (x *System) drainAllActors() (businessDrained bool, allDrained bool) {
	x.Logger().Info("stop all actors begin")
	// 立即关闭注册表准入、停掉系统定时器并唤醒所有阻塞中的 Ask，避免停机干等 askTimeout。
	x.registry.closeRegistration()
	x.timers.stop()
	x.pending.wakePendingAsks()
	groups := make(map[drainPhase][]*processorMailBox, 4)
	x.registry.rangeIt(func(_ string, p *processorMailBox) {
		group := phaseOf(p)
		groups[group] = append(groups[group], p)
	})
	businessDrained = true
	if !x.drainPhase(business, groups[business], time.Now().Add(x.config.shutdownTimeout)) {
		businessDrained = false
	}
	deadline := time.Now().Add(x.config.shutdownTimeout)
	if !x.drainPhase(lateBusiness, groups[lateBusiness], deadline) {
		businessDrained = false
	}
	// 即使 lateBusiness 耗尽了第二份共享预算，也为 events 和 writers 保留最低保底预算，
	// 避免 Unsubscribe 与写流 CloseSend 被 0ms 直接掐断。
	infraFloor := min(x.config.shutdownTimeout, minInfraDrainGraceCap)
	eventsDeadline := deadline
	if minEnd := time.Now().Add(infraFloor); eventsDeadline.Before(minEnd) {
		eventsDeadline = minEnd
	}
	eventsDrained := x.drainPhase(events, groups[events], eventsDeadline)
	writersDeadline := deadline
	if minEnd := time.Now().Add(infraFloor); writersDeadline.Before(minEnd) {
		writersDeadline = minEnd
	}
	writersDrained := x.drainPhase(writers, groups[writers], writersDeadline)

	allDrained = businessDrained && eventsDrained && writersDrained
	if allDrained {
		x.Logger().Info("stop all actors success")
		return true, true
	}
	if !businessDrained {
		x.Logger().Error("stop all actors INCOMPLETE: business actors are still running, so this node will " +
			"NOT revoke its etcd lease; their grain locks stay held until it expires, which keeps " +
			"peers from double-activating them")
	} else {
		x.Logger().Warn("stop all actors completed business drain, but infrastructure timed out; revoking etcd lease is still safe",
			"eventsDrained", eventsDrained, "writersDrained", writersDrained)
	}
	return businessDrained, allDrained
}

func (x *System) drainPhase(phase drainPhase, group []*processorMailBox, deadline time.Time) bool {
	if len(group) == 0 {
		return true
	}
	for _, p := range group {
		p.poison()
	}
	w := x.registry.waitForRemoval(group)
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-w.done:
		return true
	case <-timer.C:
		pending := x.registry.finishWait(w)
		if len(pending) == 0 {
			return true
		}
		left := make([]string, 0, len(pending))
		for id, p := range pending {
			p.interruptDrain()
			left = append(left, id)
		}
		x.Logger().Error("actor drain timed out", "phase", phase, "left", len(left), "actors", left)
		return false
	}
}
