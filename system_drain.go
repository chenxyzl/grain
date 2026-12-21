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
func (x *System) stopActors() bool {
	_, allDrained := x.drainAllActors()
	return allDrained
}

// drainAllActors returns (businessDrained, allDrained).
//
// businessDrained is load-bearing for etcd lease revocation: every grain's single-activation
// lock hangs off this node's lease, so revoking while a business actor is still running would
// let a peer double-activate the grain. A stalled outbound write stream to a dead peer does not
// hold any grain activation, so writers timing out alone must not suppress lease revocation.
func (x *System) drainAllActors() (businessDrained bool, allDrained bool) {
	x.Logger().Info("stop all actors begin")
	// Unblock any in-flight cluster registration backoff waiting for shutdown.
	x.lifecycle.markStopping()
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
	businessDrained = true
	// Preserve the original two budgets. Late actors and infrastructure share one.
	if !x.drainPhase(business, groups[business], time.Now().Add(x.config.shutdownTimeout)) {
		businessDrained = false
	}
	deadline := time.Now().Add(x.config.shutdownTimeout)
	if !x.drainPhase(lateBusiness, groups[lateBusiness], deadline) {
		businessDrained = false
	}
	eventsDrained := x.drainPhase(events, groups[events], deadline)
	writersDrained := x.drainPhase(writers, groups[writers], deadline)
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
