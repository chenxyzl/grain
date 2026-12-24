package grain

import (
	"errors"
	"time"
)

// WithIdleTimeout passivates (poisons) this actor after it remains idle with no queued messages
// and no suspended Ask calls for at least d (measured with a monotonic clock). Primarily useful
// for cluster grains to reclaim memory and etcd locks when inactive; the next message reactivates
// the grain on demand.
func WithIdleTimeout(d time.Duration) ActorOption {
	return func(opts *actorOptions) error {
		if d <= 0 {
			return errors.New("grain: WithIdleTimeout requires a positive duration")
		}
		opts.idleTimeout = d
		return nil
	}
}

// WithMailboxSize sets the mailbox's INITIAL capacity (default 4). The mailbox doubles on
// demand up to its max size and shrinks back once drained after a burst.
func WithMailboxSize(size int) ActorOption {
	return func(opts *actorOptions) error {
		opts.mailboxInitSize = size
		return nil
	}
}

// WithMailboxMaxSize sets the mailbox's MAX capacity (default 4096). Once full at this size,
// further messages overflow to a dead letter instead of blocking the sender.
func WithMailboxMaxSize(size int) ActorOption {
	return func(opts *actorOptions) error {
		opts.mailboxMaxSize = size
		return nil
	}
}

// WithStopFirst(false) drains this actor after ordinary actors and before internal services.
func WithStopFirst(poisonFirstOnQuit bool) ActorOption {
	return func(opts *actorOptions) error {
		opts.poisonFirstOnQuit = poisonFirstOnQuit
		return nil
	}
}

// WithKindName assigns a custom local kind. Framework kinds are reserved.
func WithKindName(kindName string) ActorOption {
	return func(opts *actorOptions) error {
		if err := validateKindName(kindName); err != nil {
			return err
		}
		opts.kind = kindName
		return nil
	}
}

func withBuiltinKind(kindName string) ActorOption {
	return func(opts *actorOptions) error {
		opts.kind = kindName
		return nil
	}
}
