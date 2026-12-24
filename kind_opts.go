package grain

import (
	"fmt"
	"time"
)

const (
	// defaultMailboxInitSize is the starting mailbox capacity; the mailbox doubles on demand up
	// to defaultMailboxMaxSize, so this is a floor, not a limit. Deliberately small: local Tell
	// throughput is identical from 1 to 512 slots (the ring just grows, steady-state depth is
	// 0-1), while 128 slots cost 2304 bytes eagerly zeroed per actor. Use WithMailboxSize to
	// pre-reserve for a kind known to burst.
	defaultMailboxInitSize = 8
	// defaultMailboxMaxSize is the hard ceiling; once reached, further messages
	// overflow to a dead letter instead of blocking the sender.
	defaultMailboxMaxSize = 4096
	defaultRegisterTimes  = 3
	maxRegisterBackoff    = 30 * time.Second
)

type ActorOption func(*actorOptions)

type actorOptions struct {
	kindErr           error
	idleTimeoutErr    error
	invalidOption     bool
	producer          Producer
	mailboxInitSize   int
	mailboxMaxSize    int
	idleTimeout       time.Duration
	kind              string
	poisonFirstOnQuit bool
	selfRef           ActorRef
}

// newOpts builds actorOptions with defaults and applies every option in order.
func newOpts(p Producer, opts ...ActorOption) actorOptions {
	ret := actorOptions{
		producer:          p,
		mailboxInitSize:   defaultMailboxInitSize,
		mailboxMaxSize:    defaultMailboxMaxSize,
		poisonFirstOnQuit: true,
		kind:              defaultLocalKind,
	}
	for _, opt := range opts {
		if opt == nil {
			ret.invalidOption = true
			continue
		}
		opt(&ret)
	}
	return ret
}

func (o actorOptions) validate() error {
	if o.kindErr != nil {
		return o.kindErr
	}
	if o.idleTimeoutErr != nil {
		return o.idleTimeoutErr
	}
	if o.invalidOption {
		return fmt.Errorf("grain: nil actor option")
	}
	if o.producer == nil {
		return fmt.Errorf("grain: nil actor producer")
	}
	if o.mailboxInitSize < 1 || o.mailboxMaxSize < o.mailboxInitSize {
		return fmt.Errorf("grain: expected 1 <= initial mailbox size <= maximum, got %d and %d", o.mailboxInitSize, o.mailboxMaxSize)
	}
	return nil
}
