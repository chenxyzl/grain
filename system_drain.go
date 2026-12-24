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

// drainAllActors returns (businessDrained, allDrained).
//
// businessDrained is load-bearing for etcd lease revocation: every grain's single-activation
// lock hangs off this node's lease, so revoking while a business actor is still running would
// let a peer double-activate the grain. A stalled outbound write stream to a dead peer does not
// hold any grain activation, so writers timing out alone must not suppress lease revocation.
func (x *System) drainAllActors() (businessDrained bool, allDrained bool) {
	x.Logger().Info("stop all actors begin")
	// Refuse on-demand activation from here on: grpc still listens until cleanup stops it.
	x.registry.closeRegistration()
	x.timers.stop()
	// Wake Asks blocked on a reply so shutdown doesn't wait out askTimeout.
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
	// Guarantee a minimal grace floor for events and writers even if lateBusiness
	// consumed the shared deadline, so Unsubscribe and CloseSend aren't cut off at 0ms.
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
