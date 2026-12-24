package grain

import (
	"fmt"
	"time"
)

func (x *System) clusterMemberChanged() {
	gen := x.routing.currentGeneration(x.clusterProvider)
	x.Logger().Warn("cluster node changed", "clusterProviderVersion", gen.version)
	addr := x.addr
	// rangeIt invokes the callback outside registry locks; reuse pre-indexed gen.byKind.
	x.registry.rangeIt(func(key string, v *processorMailBox) {
		self := v.self()
		if self.isDirect() {
			return
		}
		newAddr := resolveAddressFromAddrs(gen.byKind[self.Kind()], self.Name())
		if newAddr != "" && newAddr != addr {
			v.poison()
		}
	})
}

func (x *System) activateClusterActor(ref *ActorRef) (*processorMailBox, error) {
	kind, ok := x.config.kinds[ref.Kind()]
	if !ok {
		return nil, ErrActorNotFound
	}
	opts, err := newOpts(kind.producer, kind.opts...)
	if err != nil {
		return nil, err
	}
	// A forwarded or scheduled reference may belong to another System.
	// Keep the caller's reference intact and bind Self to the activating node.
	if ref.ownerSystem() != x {
		ref = newClusterActorRef(ref.Kind(), ref.Name(), x)
	}
	opts.selfRef, opts.kind = ref, ref.Kind()
	return getOrSpawnProcessor(x, opts)
}

func (x *System) ownsClusterRegistration(ref *ActorRef) bool {
	if !ref.isCluster() {
		return false
	}
	_, ok := x.config.kinds[ref.Kind()]
	return ok
}

// registerClusterActor acquires the cluster's single-activation lock for ref when it is a
// cluster grain hosted by this node.
func (x *System) registerClusterActor(ref *ActorRef) (bool, error) {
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
	key := x.config.getActorRegisterName(ref)
	addr := x.config.state.Address
	wait := backoff
	uncertain := false
	cleanupUncertain := func() {
		if uncertain {
			_, _ = x.clusterProvider.removeTxn(key, addr)
		}
	}
	for i := range attempts {
		if x.isStopping() {
			cleanupUncertain()
			return false, ErrSystemStopping
		}
		if i > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-x.stoppingChan():
				timer.Stop()
				cleanupUncertain()
				return false, ErrSystemStopping
			}
			if x.isStopping() {
				cleanupUncertain()
				return false, ErrSystemStopping
			}
			if wait < maxBackoff/2 {
				wait *= 2
			} else {
				wait = maxBackoff
			}
		}
		ok, err := x.clusterProvider.setTxn(key, addr)
		if err != nil {
			uncertain = true
			if i+1 == attempts {
				cleanupUncertain()
				return false, fmt.Errorf("register %s: %w", ref.ID(), err)
			}
			continue
		}
		uncertain = false
		if ok {
			return true, nil
		}
	}
	cleanupUncertain()
	return false, fmt.Errorf("failed register cluster actor to clusterProvider, ref:%v", ref.ID())
}

// unregisterClusterActor releases the single-activation lock owned by this node.
func (x *System) unregisterClusterActor(ref *ActorRef) error {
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
