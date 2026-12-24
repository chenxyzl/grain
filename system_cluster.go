package grain

import (
	"fmt"
	"slices"
	"time"
)

func (x *System) clusterMemberChanged() {
	clusterNodes, clusterProviderVersion := x.clusterProvider.nodeSnapshot()
	x.Logger().Warn("cluster node changed", "clusterProviderVersion", clusterProviderVersion)
	addr := x.addr
	// rangeIt invokes the callback outside the registry lock, so the hashing below is unlocked
	x.registry.rangeIt(func(key string, v *processorMailBox) {
		self := v.self()
		if self.isDirect() {
			return
		}
		newAddr := resolveClusterAddress(clusterNodes, self.Kind(), self.Name())
		if newAddr != "" && newAddr != addr {
			// no longer owned by this node: stop it (a stateful actor persists in PreStop and
			// reloads in Started on the new owner). v.poison(), not x.Poison(self): that would
			// hit Poison's "not in registry -> tell(poison)" fallback, which for a cluster ref
			// spawns the actor just to kill it.
			v.poison()
		}
	})
}

func (x *System) activateClusterActor(ref ActorRef) (*processorMailBox, error) {
	kind, ok := x.config.kinds[ref.Kind()]
	if !ok {
		return nil, ErrActorNotFound
	}
	opts := newOpts(kind.producer, kind.opts...)
	// A forwarded or scheduled reference may belong to another System.
	// Keep the caller's reference intact and bind Self to the activating node.
	if ref.ownerSystem() != x {
		ref = newClusterActorRef(ref.Kind(), ref.Name(), x)
	}
	opts.selfRef, opts.kind = ref, ref.Kind()
	return getOrSpawnProcessor(x, opts)
}

func (x *System) ownsClusterRegistration(ref ActorRef) bool {
	return ref.isCluster() && slices.Contains(x.config.state.Kinds, ref.Kind())
}

// registerClusterActor acquires the cluster's single-activation lock for ref when it is a
// cluster grain hosted by this node. setTxn is create-only and stores this node's address,
// which removeTxn compares against so a node that lost a race can never release the winner's lock.
func (x *System) registerClusterActor(ref ActorRef) (bool, error) {
	if !x.ownsClusterRegistration(ref) {
		return false, nil
	}
	attempts := x.config.clusterRegisterAttempts
	if attempts < 1 {
		attempts = defaultRegisterTimes
	}
	backoff := x.config.clusterRegisterBackoff
	if backoff <= 0 {
		backoff = defaultRegisterBackoff
	}
	maxBackoff := max(backoff, maxRegisterBackoff)
	wait := backoff
	// Backoff sits BETWEEN attempts only, so a doomed run does not burn a final wait with
	// Started() blocked. Abort immediately when the owning system enters shutdown (via
	// stoppingChan, NOT Done(), because Done() only closes after actor drain finishes).
	for i := range attempts {
		if x.isStopping() {
			return false, ErrSystemStopping
		}
		if i > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-x.stoppingChan():
				timer.Stop()
				return false, ErrSystemStopping
			}
			if x.isStopping() {
				return false, ErrSystemStopping
			}
			if wait < maxBackoff/2 {
				wait *= 2
			} else {
				wait = maxBackoff
			}
		}
		ok, err := x.clusterProvider.setTxn(x.config.getActorRegisterName(ref), x.config.state.Address)
		if err != nil {
			if i+1 == attempts {
				return false, fmt.Errorf("register %s: %w", ref.ID(), err)
			}
			continue
		}
		if ok {
			return true, nil
		}
	}
	return false, fmt.Errorf("failed register cluster actor to clusterProvider, ref:%v", ref.ID())
}

// unregisterClusterActor releases the single-activation lock owned by this node.
// Reported rather than swallowed because a failed delete leaves a stale routing entry.
func (x *System) unregisterClusterActor(ref ActorRef) error {
	if !x.ownsClusterRegistration(ref) {
		return nil
	}
	ok, err := x.clusterProvider.removeTxn(x.config.getActorRegisterName(ref), x.config.state.Address)
	if err != nil {
		return fmt.Errorf("unregister %s: %w", ref.ID(), err)
	}
	if !ok {
		return fmt.Errorf("failed unregister cluster actor from clusterProvider, ref:%v", ref.ID())
	}
	return nil
}
