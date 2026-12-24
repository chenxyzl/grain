package grain

import (
	"fmt"
	"time"
)

const (
	// defaultMailboxInitSize is the starting mailbox capacity; the mailbox doubles on demand up
	// to defaultMailboxMaxSize and shrinks back with hysteresis when drained after a burst.
	defaultMailboxInitSize = 4
	// defaultMailboxMaxSize is the hard ceiling; once reached, further messages
	// overflow to a dead letter instead of blocking the sender.
	defaultMailboxMaxSize = 4096
	defaultRegisterTimes  = 3
	maxRegisterBackoff    = 30 * time.Second
)

type ActorOption func(*actorOptions) error

type actorOptions struct {
	producer          Producer
	mailboxInitSize   int
	mailboxMaxSize    int
	idleTimeout       time.Duration
	kind              string
	poisonFirstOnQuit bool
	selfRef           *ActorRef
}

// newOpts builds actorOptions with defaults, applies every option in order, and validates.
func newOpts(p Producer, opts ...ActorOption) (actorOptions, error) {
	ret := actorOptions{
		producer:          p,
		mailboxInitSize:   defaultMailboxInitSize,
		mailboxMaxSize:    defaultMailboxMaxSize,
		poisonFirstOnQuit: true,
		kind:              defaultLocalKind,
	}
	for _, opt := range opts {
		if opt == nil {
			return actorOptions{}, fmt.Errorf("grain: nil actor option")
		}
		if err := opt(&ret); err != nil {
			return actorOptions{}, err
		}
	}
	if err := ret.validate(); err != nil {
		return actorOptions{}, err
	}
	return ret, nil
}

func (o actorOptions) validate() error {
	if o.producer == nil {
		return fmt.Errorf("grain: nil actor producer")
	}
	if o.mailboxInitSize < 1 || o.mailboxMaxSize < o.mailboxInitSize {
		return fmt.Errorf("grain: expected 1 <= initial mailbox size <= maximum, got %d and %d", o.mailboxInitSize, o.mailboxMaxSize)
	}
	return nil
}
