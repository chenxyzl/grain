package grain

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"google.golang.org/protobuf/proto"
)

var _ Actor = (*eventStream)(nil)

const eventSyncRetryInterval = time.Second

type eventStream struct {
	startup     context.Context
	stopWatch   context.CancelFunc
	initialized chan error
	BaseActor
	provider          eventRegistry
	nodeId            uint64
	eventStreamPrefix string

	// 远端订阅者索引：仅由 parseWatchEventStream 维护（本机 nodeId 与本机静态地址均排除，
	// 因为 broadcastPublish 直接从 x.sub 本地投递）。PublishGlobal 读取不可变快照 remoteSnapshot，0 锁 0 分配。
	remoteMu       sync.Mutex
	remoteSubs     map[string]map[uint64]*ActorRef
	remoteSnapshot atomic.Pointer[map[string][]*ActorRef]

	// 本地订阅表：eventName -> actorId -> 订阅者引用（仅在 eventStream 串行 Receive 中访问）。
	sub map[string]map[string]*ActorRef

	// 异步 etcd 订阅同步状态：由独立后台协程收敛到 etcd，避免慢/失败的 etcd RPC 阻塞事件发布或打满邮箱。
	syncMu            sync.Mutex
	desiredRegistered map[string]bool     // eventName -> 期望在 etcd 中是否已注册
	pendingEventSync  map[string]struct{} // 尚未与 etcd 收敛一致的事件集合
	syncNotify        chan struct{}       // 容量 1，合并唤醒后台同步协程
	syncCancel        context.CancelFunc  // 非 nil 表示后台同步协程运行中，PreStop 时取消以中断在途 RPC
	syncDone          chan struct{}
}

func newEventStream(nodeId uint64, provider eventRegistry, eventStreamPrefix string, startup context.Context) *eventStream {
	es := &eventStream{
		startup:           startup,
		initialized:       make(chan error, 1),
		nodeId:            nodeId,
		provider:          provider,
		eventStreamPrefix: eventStreamPrefix,
		remoteSubs:        make(map[string]map[uint64]*ActorRef),
		sub:               make(map[string]map[string]*ActorRef),
		desiredRegistered: make(map[string]bool),
		pendingEventSync:  make(map[string]struct{}),
		syncNotify:        make(chan struct{}, 1),
	}
	empty := make(map[string][]*ActorRef)
	es.remoteSnapshot.Store(&empty)
	return es
}

func (x *eventStream) Started() error {
	ctx := x.startup
	x.startup = nil
	err := errors.New("event stream startup interrupted")
	defer func() {
		x.initialized <- err
	}()
	err = x.watchEventStream(ctx)
	if err != nil {
		return err
	}
	x.startSyncWorker()
	return nil
}

func (x *eventStream) PreStop() {
	if x.stopWatch != nil {
		x.stopWatch()
	}
	x.stopSyncWorker()
	x.Logger().Info("eventStream stopped ...")
}

func (x *eventStream) Receive(ctx Context) {
	switch msg := ctx.Message().(type) {
	case *message.Subscribe:
		x.subscribe(msg)
	case *message.Unsubscribe:
		x.unsubscribe(msg)
	case *message.BroadcastPublishProtoWrapper:
		x.broadcastPublish(ctx, msg.Message)
	case proto.Message:
		x.onPublish(ctx, msg)
	}
}

func (x *eventStream) subscribe(msg *message.Subscribe) {
	if msg.EventName == "" || msg.GetActorId() == "" {
		return
	}
	subscribers := x.sub[msg.EventName]
	first := len(subscribers) == 0
	if subscribers == nil {
		subscribers = make(map[string]*ActorRef)
		x.sub[msg.EventName] = subscribers
	}
	subscribers[msg.GetActorId()] = newActorRefFromAID(msg.GetActorId(), x.System())
	if first {
		x.enqueueEventSync(msg.EventName, true)
	}
	x.Logger().Debug("EventStream subscribed", "id", msg.GetActorId(), "eventName", msg.EventName)
}

func (x *eventStream) unsubscribe(msg *message.Unsubscribe) {
	if x.sub[msg.EventName] == nil {
		return
	}
	if _, ok := x.sub[msg.EventName][msg.GetActorId()]; !ok {
		return
	}
	delete(x.sub[msg.EventName], msg.GetActorId())
	x.Logger().Debug("EventStream unsubscribe", "id", msg.GetActorId(), "eventName", msg.EventName)
	if len(x.sub[msg.EventName]) == 0 {
		delete(x.sub, msg.EventName)
		x.enqueueEventSync(msg.EventName, false)
		x.Logger().Debug("EventStream unsubscribe from etcd", "eventName", msg.EventName)
	}
}

func (x *eventStream) broadcastPublish(ctx Context, msg proto.Message) {
	if msg == nil {
		return
	}
	// Deliver to local subscribers directly from x.sub for strict local mailbox ordering,
	// then fan out to remote nodes from the lock-free snapshot (which excludes x.nodeId).
	x.onPublish(ctx, msg)
	for _, actorRef := range x.getRemoteActorsByEvent(msg) {
		x.System().tell(actorRef, msg)
	}
}

func (x *eventStream) onPublish(_ Context, msg proto.Message) {
	eventName := string(proto.MessageName(msg))
	sender := x.System()
	for _, actorRef := range x.sub[eventName] {
		sender.tell(actorRef, msg)
	}
}

func (x *eventStream) watchEventStream(ctx context.Context) error {
	var err error
	x.stopWatch, err = x.provider.watchEventStream(ctx, x.eventStreamPrefix, func(op watchOp, key string, val []byte) {
		if err := x.parseWatchEventStream(op, key, val); err != nil {
			x.Logger().Warn("invalid event subscription", "key", key, "err", err)
		}
	})
	return err
}

func (x *eventStream) parseWatchEventStream(op watchOp, key string, value []byte) error {
	suffix, ok := strings.CutPrefix(key, x.eventStreamPrefix)
	eventName, id, found := strings.Cut(suffix, "/")
	if !ok || !found || eventName == "" {
		return fmt.Errorf("invalid subscription key %q", key)
	}
	nodeId, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid subscription node: %w", err)
	}
	// Local node is always served directly from x.sub; ignore self echoes from etcd watch.
	if nodeId == x.nodeId {
		return nil
	}
	if op == watchDelete {
		x.remoteMu.Lock()
		if nodes, ok := x.remoteSubs[eventName]; ok {
			if _, existed := nodes[nodeId]; existed {
				delete(nodes, nodeId)
				if len(nodes) == 0 {
					delete(x.remoteSubs, eventName)
				}
				x.publishRemoteSnapshotLocked()
			}
		}
		x.remoteMu.Unlock()
		x.Logger().Debug("event stream key delete, success", "key", key)
		return nil
	}
	actorRef := newActorRefFromAID(string(value), x.System())
	if !actorRef.isValid() {
		return fmt.Errorf("invalid eventStream, unparsable actor id %q, key:%v", string(value), key)
	}
	// 固定端口节点在旧租约过期前快速重启时，旧 nodeId 的事件键仍指向本机地址，
	// 此处一并过滤，防止 PublishGlobal 通过远端路径回投自己造成双倍投递。
	if actorRef.ID() == x.Self().ID() || (actorRef.isDirect() && actorRef.directAddress() == x.System().addr) {
		return nil
	}
	x.remoteMu.Lock()
	nodes := x.remoteSubs[eventName]
	if nodes == nil {
		nodes = make(map[uint64]*ActorRef)
		x.remoteSubs[eventName] = nodes
	}
	nodes[nodeId] = actorRef
	x.publishRemoteSnapshotLocked()
	x.remoteMu.Unlock()
	x.Logger().Debug("event stream key add, success", "key", key)
	return nil
}

// publishRemoteSnapshotLocked 构建新的不可变远端订阅快照并原子发布，同时按 ActorRef.ID() 去重
// （防止对端固定端口重启期间新旧两个 nodeId 指向同一地址导致重复扇出）。需持有 remoteMu。
func (x *eventStream) publishRemoteSnapshotLocked() {
	snap := make(map[string][]*ActorRef, len(x.remoteSubs))
	for eventName, nodes := range x.remoteSubs {
		refs := make([]*ActorRef, 0, len(nodes))
		var seen map[string]struct{}
		if len(nodes) > 1 {
			seen = make(map[string]struct{}, len(nodes))
		}
		for _, ref := range nodes {
			if seen != nil {
				id := ref.ID()
				if _, dup := seen[id]; dup {
					continue
				}
				seen[id] = struct{}{}
			}
			refs = append(refs, ref)
		}
		snap[eventName] = refs
	}
	x.remoteSnapshot.Store(&snap)
}

func (x *eventStream) getEventNamePath(eventName string) string {
	return x.eventStreamPrefix + eventName + "/" + strconv.FormatUint(x.nodeId, 10)
}

func (x *eventStream) getRemoteActorsByEvent(event proto.Message) []*ActorRef {
	snap := x.remoteSnapshot.Load()
	if snap == nil {
		return nil
	}
	return (*snap)[string(proto.MessageName(event))]
}

// enqueueEventSync records the latest desired state for event and wakes the background worker.
// Coalesced per event: rapid subscribe/unsubscribe pairs never queue stale commands.
func (x *eventStream) enqueueEventSync(event string, wantRegistered bool) {
	x.syncMu.Lock()
	x.desiredRegistered[event] = wantRegistered
	x.pendingEventSync[event] = struct{}{}
	x.syncMu.Unlock()
	select {
	case x.syncNotify <- struct{}{}:
	default:
	}
}

// syncPendingOnce attempts to reconcile every unconverged event against its CURRENT desired
// state, returning whether any pending items remain (due to failure or concurrent state flip).
func (x *eventStream) syncPendingOnce(ctx context.Context) bool {
	x.syncMu.Lock()
	if len(x.pendingEventSync) == 0 {
		x.syncMu.Unlock()
		return false
	}
	events := make([]string, 0, len(x.pendingEventSync))
	for event := range x.pendingEventSync {
		events = append(events, event)
	}
	x.syncMu.Unlock()

	hasRemaining := false
	for _, event := range events {
		if ctx.Err() != nil {
			return false
		}
		x.syncMu.Lock()
		if _, stillPending := x.pendingEventSync[event]; !stillPending {
			x.syncMu.Unlock()
			continue
		}
		wantRegistered := x.desiredRegistered[event]
		x.syncMu.Unlock()

		// During system shutdown we still allow Unsubscribe deletions triggered from PreStop,
		// but skip retrying/putting new registrations.
		if x.System().isStopping() && wantRegistered {
			x.syncMu.Lock()
			if x.desiredRegistered[event] == wantRegistered {
				delete(x.pendingEventSync, event)
			} else {
				hasRemaining = true
			}
			x.syncMu.Unlock()
			continue
		}

		path := x.getEventNamePath(event)
		var err error
		if wantRegistered {
			err = x.provider.registerEventStream(ctx, path, x.Self().ID())
		} else {
			err = x.provider.unregisterEventStream(ctx, path)
		}
		if err != nil {
			if ctx.Err() != nil {
				return false
			}
			hasRemaining = true
			x.Logger().Error("sync event registration failed", "event", event, "wantRegistered", wantRegistered, "err", err)
			continue
		}

		x.syncMu.Lock()
		if x.desiredRegistered[event] == wantRegistered {
			delete(x.pendingEventSync, event)
			if !wantRegistered {
				delete(x.desiredRegistered, event)
			}
		} else {
			hasRemaining = true
		}
		x.syncMu.Unlock()
	}
	return hasRemaining
}

func (x *eventStream) startSyncWorker() {
	x.syncMu.Lock()
	if x.syncCancel != nil {
		x.syncMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	x.syncCancel = cancel
	done := make(chan struct{})
	x.syncDone = done
	x.syncMu.Unlock()

	go func() {
		defer close(done)
		var retryTimer *time.Timer
		var retryC <-chan time.Time
		stopTimer := func() {
			if retryTimer != nil {
				retryTimer.Stop()
				retryTimer = nil
				retryC = nil
			}
		}
		defer stopTimer()

		for {
			select {
			case <-ctx.Done():
				return
			case <-x.syncNotify:
			case <-retryC:
				stopTimer()
			}
			if ctx.Err() != nil {
				return
			}
			if x.syncPendingOnce(ctx) {
				if x.System().isStopping() {
					stopTimer()
					continue
				}
				if retryTimer == nil {
					retryTimer = time.NewTimer(eventSyncRetryInterval)
					retryC = retryTimer.C
				}
			} else {
				stopTimer()
			}
		}
	}()
}

func (x *eventStream) stopSyncWorker() {
	x.syncMu.Lock()
	cancel := x.syncCancel
	done := x.syncDone
	x.syncCancel = nil
	x.syncDone = nil
	x.syncMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}
