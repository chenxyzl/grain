package grain

import (
	"errors"
	"time"
)

// WithIdleTimeout passivates (poisons) this actor after it remains idle with no queued messages
// and no suspended Ask calls for at least d (measured with a monotonic clock). Primarily useful
// for cluster grains to reclaim memory and etcd locks when inactive; the next message reactivates
// the grain on demand.
//
// Passivation follows normal Poison semantics: a message arriving concurrently right as the idle
// deadline fires is either drained before PreStop (if admitted before closeAdmission) or routed to
// dead letters / reactivated on the next send. Actor-scoped timers (BaseActor.ScheduleOnce /
// ScheduleRepeated) do not prevent passivation and are canceled when the activation stops; use
// System.ScheduleOnce / ScheduleRepeated for timers that should outlive a single activation.
func WithIdleTimeout(d time.Duration) ActorOption {
	return func(opts *actorOptions) {
		if d <= 0 {
			opts.idleTimeoutErr = errors.New("grain: WithIdleTimeout requires a positive duration")
			return
		}
		opts.idleTimeout = d
	}
}

// WithMailboxSize sets the mailbox's INITIAL capacity (default 8). The mailbox doubles on
// demand up to its max size, so this is only a floor: raise it to pre-reserve for a kind known to
// burst and skip the doublings. It trades memory per actor against a one-off growth cost and does
// not affect steady-state throughput. See WithMailboxMaxSize for the ceiling.
func WithMailboxSize(size int) ActorOption {
	return func(opts *actorOptions) {
		opts.mailboxInitSize = size
	}
}

// WithMailboxMaxSize sets the mailbox's MAX capacity (default 4096). Once full at this size,
// further messages overflow to a dead letter instead of blocking the sender.
func WithMailboxMaxSize(size int) ActorOption {
	return func(opts *actorOptions) {
		opts.mailboxMaxSize = size
	}
}

// WithStopFirst(false) drains this actor after ordinary actors and before internal services.
func WithStopFirst(poisonFirstOnQuit bool) ActorOption {
	return func(opts *actorOptions) {
		opts.poisonFirstOnQuit = poisonFirstOnQuit
	}
}

// WithKindName assigns a custom local kind. Framework kinds are reserved.
func WithKindName(kindName string) ActorOption {
	return func(opts *actorOptions) {
		if err := validateKindName(kindName); err != nil {
			opts.kindErr = err
			return
		}
		opts.kind = kindName
	}
}
func withBuiltinKind(kindName string) ActorOption {
	return func(opts *actorOptions) {
		opts.kind = kindName
	}
}
