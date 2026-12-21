package grain

import (
	"fmt"
	"slices"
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

// The grain registration key is the cluster's single-activation lock: setTxn is create-only, so
// of two nodes racing to activate the same cluster actor exactly one wins and the loser's start()
// stops it before Started() ever runs. The VALUE is the owning node's address, and it is
// load-bearing rather than informational: removeTxn is a compare-and-delete against it, which is
// what makes "delete only the lock I hold" true. A value that is not per-node degenerates that
// into an unconditional delete, letting the loser free the winner's lock and the grain run twice.
var (
	defaultRegisterToCluster = func(clusterProvider activationRegistry, config *config, ref ActorRef) error {
		// Only cluster grains hold single-activation locks in etcd. A local direct actor whose
		// custom WithKindName happens to match a cluster kind must never register in etcd.
		if !ref.isCluster() || !slices.Contains(config.state.Kinds, ref.Kind()) {
			return nil
		}
		attempts := config.clusterRegisterAttempts
		if attempts < 1 {
			attempts = defaultRegisterTimes
		}
		backoff := config.clusterRegisterBackoff
		if backoff <= 0 {
			backoff = defaultRegisterBackoff
		}
		maxBackoff := max(backoff, maxRegisterBackoff)
		wait := backoff
		// Backoff sits BETWEEN attempts only, so a doomed run does not burn a final wait with
		// Started() blocked. Abort immediately when the owning system enters shutdown (via
		// stoppingChan, NOT Done(), because Done() only closes after actor drain finishes).
		for i := range attempts {
			sys := ref.ownerSystem()
			if sys != nil && sys.isStopping() {
				return ErrSystemStopping
			}
			if i > 0 {
				timer := time.NewTimer(wait)
				if sys != nil {
					if stopCh := sys.stoppingChan(); stopCh != nil {
						select {
						case <-timer.C:
						case <-stopCh:
							timer.Stop()
							return ErrSystemStopping
						}
					} else {
						<-timer.C
					}
				} else {
					<-timer.C
				}
				if sys != nil && sys.isStopping() {
					return ErrSystemStopping
				}
				if wait < maxBackoff/2 {
					wait *= 2
				} else {
					wait = maxBackoff
				}
			}
			ok, err := clusterProvider.setTxn(config.getActorRegisterName(ref), config.state.Address)
			if err != nil {
				if i+1 == attempts {
					return fmt.Errorf("register %s: %w", ref.ID(), err)
				}
				continue
			}
			if ok {
				return nil
			}
		}
		return fmt.Errorf("failed register cluster actor to clusterProvider, ref:%v", ref.ID())
	}
	defaultUnregisterFromCluster = func(clusterProvider activationRegistry, config *config, ref ActorRef) error {
		//unRegister from cluster
		if !ref.isCluster() || !slices.Contains(config.state.Kinds, ref.Kind()) {
			return nil
		}
		// Reported, not swallowed: a failed de-registration leaves a stale routing entry
		// pointing at an actor that no longer exists, so peers keep sending to it.
		ok, err := clusterProvider.removeTxn(config.getActorRegisterName(ref), config.state.Address)
		if err != nil {
			return fmt.Errorf("unregister %s: %w", ref.ID(), err)
		}
		if !ok {
			return fmt.Errorf("failed unregister cluster actor from clusterProvider, ref:%v", ref.ID())
		}
		return nil
	}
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

	registerToCluster     func(clusterProvider activationRegistry, config *config, ref ActorRef) error
	unRegisterFromCluster func(clusterProvider activationRegistry, config *config, ref ActorRef) error
}

// newOpts ...
func newOpts(p Producer, opts ...ActorOption) actorOptions {
	ret := actorOptions{
		producer:              p,
		mailboxInitSize:       defaultMailboxInitSize,
		mailboxMaxSize:        defaultMailboxMaxSize,
		poisonFirstOnQuit:     true,
		kind:                  defaultLocalKind,
		registerToCluster:     defaultRegisterToCluster,
		unRegisterFromCluster: defaultUnregisterFromCluster,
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
