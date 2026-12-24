package grain

import (
	"sync"
	"sync/atomic"
)

// routingResolver 管理本节点的集群路由代数快照，以及按对端地址持久化的出站写流引用表。
// streams 独立于 routingGeneration 存放，这样集群成员变更时不会重建已有的远端 direct 写流引用。
type routingResolver struct {
	generation atomic.Pointer[routingGeneration] // 最新一代按 Kind 预索引的集群路由快照（读热路径无锁）
	refreshMu  sync.Mutex                        // 仅在版本变化时串行重建下一代快照
	streams    sync.Map                          // 目标节点地址 -> 本节点对应的 write_stream *ActorRef
}

type routingGeneration struct {
	version int64               // 与 providerEtcd.nodesSnapshot 严格绑定的单调版本号
	byKind  map[string][]string // kind -> 托管该 Kind 的全部非空节点地址列表（每代预建一次）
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

// lookupStreamRef 只读查询已有对端写流引用（绝不向 streams 插入新项，供停机/防污染路径使用）。
func (r *routingResolver) lookupStreamRef(address string) *ActorRef {
	if ref, ok := r.streams.Load(address); ok {
		return ref.(*ActorRef)
	}
	return nil
}

// streamRef 获取或懒创建指向 address 的出站写流 *ActorRef（写流 Actor 本身会在首次 sendToRemote 时激活）。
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

// resolve 解析目标的归属节点地址及出站写流引用（若为远端）：
//   - direct 引用不依赖集群成员表，远端 direct 以 version=0 直接缓存在 ActorRef 上；
//   - cluster 引用按最新集群代数做 Rendezvous 哈希，并用无锁 CAS 回填缓存（禁止旧版本覆盖新版本）。
func (r *routingResolver) resolve(sys *System, target *ActorRef) resolvedRoute {
	if target.isDirect() {
		address := target.directAddress()
		if address == "" || address == sys.addr {
			return resolvedRoute{address: address}
		}
		// 快路径：远端 direct 引用不随集群成员变化而迁移，以 version=0 永久缓存。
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
			// 若并发协程已写入更新一代路由，绝不回退覆盖。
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
