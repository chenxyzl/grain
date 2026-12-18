package grain

func (x *System) clusterMemberChanged() {
	clusterNodes, clusterProviderVersion := x.clusterProvider.nodeSnapshot()
	x.Logger().Warn("cluster node changed", "clusterProviderVersion", clusterProviderVersion)
	addr := x.addr
	// rangeIt invokes the callback outside the registry lock, so the hashing below is unlocked
	x.registry.rangeIt(func(key string, v process) {
		self := v.self()
		if self.isDirect() {
			return
		}
		newAddr := x.addrHash.resolveAddress(clusterNodes, self.Kind(), self.Name())
		if newAddr != "" && newAddr != addr {
			// no longer owned by this node: stop it (a stateful actor persists in PreStop and
			// reloads in Started on the new owner). v.poison(), not x.Poison(self): that would
			// hit Poison's "not in registry -> tell(poison)" fallback, which for a cluster ref
			// spawns the actor just to kill it.
			v.poison()
		}
	})
}

func (x *System) activateClusterActor(ref ActorRef) (process, error) {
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
