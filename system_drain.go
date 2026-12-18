package grain

import "time"

type drainPhase string

const (
	business     drainPhase = "business"
	lateBusiness drainPhase = "late business"
	events       drainPhase = "events"
	writers      drainPhase = "writers"
)

func phaseOf(v process) drainPhase {
	switch v.self().Kind() {
	case defaultWriteStreamKind:
		return writers
	case defaultSystemKind:
		return events
	}
	if o := v.opts(); o != nil && !o.poisonFirstOnQuit {
		return lateBusiness
	}
	return business
}

// stopActors reports whether every phase drained within its budget.
//
// That result is load-bearing, not informational. Every grain's single-activation lock hangs off
// this node's etcd lease, so revoking the lease while an activation is still running frees its
// lock — a peer then activates the same grain and the two write the same state (lost update), no
// network partition needed. A member key left behind for one lease TTL is the strictly lesser
// evil, so a false result must suppress the revoke.
func (x *System) stopActors() bool {
	x.Logger().Info("stop all actors begin")
	// Refuse on-demand activation from here on: grpc still listens (stopped only after this
	// returns), so inbound envelopes would spawn actors nothing poisons.
	x.registry.closeRegistration()
	x.timers.stop()
	// wake Asks blocked on a reply so shutdown doesn't wait out askTimeout
	x.pending.wakePendingAsks()
	groups := make(map[drainPhase][]process, 4)
	x.registry.rangeIt(func(_ string, p process) {
		group := phaseOf(p)
		groups[group] = append(groups[group], p)
	})
	drained := true
	// Preserve the original two budgets. Late actors and infrastructure share one.
	if !x.drainPhase(business, groups[business], time.Now().Add(x.config.shutdownTimeout)) {
		drained = false
	}
	deadline := time.Now().Add(x.config.shutdownTimeout)
	for _, phase := range []drainPhase{lateBusiness, events, writers} {
		if !x.drainPhase(phase, groups[phase], deadline) {
			drained = false
		}
	}
	if drained {
		x.Logger().Info("stop all actors success")
		return true
	}
	x.Logger().Error("stop all actors INCOMPLETE: actors are still running, so this node will " +
		"NOT revoke its etcd lease; their grain locks stay held until it expires, which keeps " +
		"peers from double-activating them")
	return false
}

func (x *System) drainPhase(phase drainPhase, group []process, deadline time.Time) bool {
	if len(group) == 0 {
		return true
	}
	// No registry locks while poisoning. A fast stop may already have
	// unregistered by the time we install the waiter.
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
