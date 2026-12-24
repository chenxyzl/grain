package grain

import (
	"sync"
	"sync/atomic"
)

// routingResolver owns both cluster routing generations and the persistent per-peer
// outbound stream ActorRef table for one system.
type routingResolver struct {
	generation atomic.Pointer[routingGeneration]
	refreshMu  sync.Mutex
	streams    sync.Map // destination address -> local write_stream *ActorRef
}

type routingGeneration struct {
	version int64
	byKind  map[string][]string // kind -> non-empty candidate node addresses, built once per generation
}

func newRoutingGeneration(version int64, nodes []nodeState) *routingGeneration {
	byKind := make(map[string][]string)
	for i := range nodes {
		node := &nodes[i]
		if node.Address == "" {
			continue
		}
		for _, kind := range node.Kinds {
			byKind[kind] = append(byKind[kind], node.Address)
		}
	}
	return &routingGeneration{version: version, byKind: byKind}
}

// actorRouteCache caches the latest resolved cluster route on an ActorRef using lock-free CAS.
type actorRouteCache struct {
	entry atomic.Pointer[cachedActorRoute]
}

type cachedActorRoute struct {
	resolver *routingResolver // one reference can be used by different sending systems
	version  int64
	resolvedRoute
}

type resolvedRoute struct {
	address string    // empty for an unhosted cluster kind
	stream  *ActorRef // nil for local or unhosted destinations
}

func (r *routingResolver) lookupStreamRef(address string) *ActorRef {
	if ref, ok := r.streams.Load(address); ok {
		return ref.(*ActorRef)
	}
	return nil
}

func (r *routingResolver) streamRef(sys *System, address string) *ActorRef {
	if ref, ok := r.streams.Load(address); ok {
		return ref.(*ActorRef)
	}
	ref := newDirectActorRef(defaultWriteStreamKind, address, sys.addr, sys)
	actual, _ := r.streams.LoadOrStore(address, ref)
	return actual.(*ActorRef)
}

func (r *routingResolver) currentGeneration(provider nodeDirectory) *routingGeneration {
	version := provider.nodesVersion()
	current := r.generation.Load()
	if current != nil && current.version >= version {
		return current
	}
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()
	current = r.generation.Load()
	if current != nil && current.version >= version {
		return current
	}
	nodes, snapshotVersion := provider.nodeSnapshot()
	if current != nil && current.version >= snapshotVersion {
		return current
	}
	next := newRoutingGeneration(snapshotVersion, nodes)
	r.generation.Store(next)
	return next
}

// resolve returns the owning address and (when remote) the outbound write_stream ActorRef.
// Direct sends never touch clusterProvider or routingGeneration.
func (r *routingResolver) resolve(sys *System, target *ActorRef) resolvedRoute {
	if target.isDirect() {
		address := target.directAddress()
		if address == "" || address == sys.addr {
			return resolvedRoute{address: address}
		}
		// Fast path: remote direct refs never depend on cluster membership, so cache with version 0.
		cache := target.routeCache()
		if cache != nil {
			if entry := cache.entry.Load(); entry != nil && entry.resolver == r && entry.version == 0 {
				return entry.resolvedRoute
			}
		}
		route := resolvedRoute{address: address, stream: r.streamRef(sys, address)}
		if cache != nil {
			cache.entry.Store(&cachedActorRoute{resolver: r, version: 0, resolvedRoute: route})
		}
		return route
	}
	if !target.isCluster() {
		return resolvedRoute{}
	}
	generation := r.currentGeneration(sys.clusterProvider)
	cache := target.routeCache()
	if cache != nil {
		entry := cache.entry.Load()
		if entry != nil && entry.resolver == r && entry.version == generation.version {
			return entry.resolvedRoute
		}
	}
	route := resolvedRoute{
		address: resolveAddressFromAddrs(generation.byKind[target.Kind()], target.Name()),
	}
	if route.address != "" && route.address != sys.addr {
		route.stream = r.streamRef(sys, route.address)
	}
	if cache != nil {
		next := &cachedActorRoute{resolver: r, version: generation.version, resolvedRoute: route}
		for {
			old := cache.entry.Load()
			// Never roll back a newer generation written by a concurrent goroutine.
			if old != nil && old.resolver == r && old.version > generation.version {
				break
			}
			if cache.entry.CompareAndSwap(old, next) {
				break
			}
		}
	}
	return route
}
