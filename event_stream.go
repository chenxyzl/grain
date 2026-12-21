package grain

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/safemap"
	"google.golang.org/protobuf/proto"
)

var _ Actor = (*eventStream)(nil)

type eventStream struct {
	startup     context.Context
	stopWatch   context.CancelFunc
	initialized chan error
	BaseActor
	provider          eventRegistry
	nodeId            uint64
	eventStreamPrefix string
	eventStreamMaps   *safemap.RWMap[string, *safemap.RWMap[uint64, ActorRef]] //eventName:eventStreamId:nodeId-actorId
	// sub maps eventName -> actorId -> that subscriber's ref. The ref is STORED rather than rebuilt
	// per delivery: onPublish used to call newActorRefFromAID for every subscriber on every publish
	// (110ns and 72B each) to reproduce a value that never changes while the subscription lives.
	sub map[string]map[string]ActorRef

	// Async etcd subscription sync state. Kept off the actor's Receive goroutine so slow or
	// failing etcd RPCs never block PublishLocal/PublishGlobal or overflow the actor's mailbox.
	syncMu            sync.Mutex
	desiredRegistered map[string]bool     // event -> wantRegistered
	pendingEventSync  map[string]struct{} // events not yet converged in etcd
	syncNotify        chan struct{}       // cap 1, coalesced wakeup for sync worker
	syncCtx           context.Context
	syncCancel        context.CancelFunc
	syncDone          chan struct{}
	syncStarted       bool
	retryInterval     time.Duration
}

func newEventStream(nodeId uint64, provider eventRegistry, eventStreamPrefix string) *eventStream {
	return &eventStream{
		nodeId:            nodeId,
		provider:          provider,
		eventStreamPrefix: eventStreamPrefix,
		eventStreamMaps:   safemap.NewRWMap[string, *safemap.RWMap[uint64, ActorRef]](),
		sub:               make(map[string]map[string]ActorRef),
		syncNotify:        make(chan struct{}, 1),
		retryInterval:     time.Second,
	}
}

func (x *eventStream) Started() {
	ctx := x.startup
	if ctx == nil {
		ctx = context.Background()
	}
	x.startup = nil
	err := errors.New("event stream startup interrupted")
	defer func() {
		if x.initialized != nil {
			x.initialized <- err
		}
	}()
	err = x.watchEventStream(ctx)
	if err != nil {
		x.executionGate.owner.poison()
		return
	}
	x.startSyncWorker()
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
		x.subscribe(ctx, msg)
	case *message.Unsubscribe:
		x.unsubscribe(ctx, msg)
	case *message.BroadcastPublishProtoWrapper:
		x.broadcastPublish(ctx, msg.Message)
	case proto.Message:
		x.onPublish(ctx, msg)
	}
}

func (x *eventStream) subscribe(_ Context, msg *message.Subscribe) {
	if msg.EventName == "" || msg.GetActorId() == "" {
		return
	}
	subscribers := x.sub[msg.EventName]
	first := len(subscribers) == 0
	if subscribers == nil {
		subscribers = make(map[string]ActorRef)
		x.sub[msg.EventName] = subscribers
	}
	// Update desired state immediately; etcd registration runs asynchronously on the sync worker.
	subscribers[msg.GetActorId()] = newActorRefFromAID(msg.GetActorId(), x.System())
	if first {
		x.enqueueEventSync(msg.EventName, true)
	}
	x.Logger().Debug("EventStream subscribed", "id", msg.GetActorId(), "eventName", msg.EventName)
}

func (x *eventStream) unsubscribe(_ Context, msg *message.Unsubscribe) {
	if x.sub[msg.EventName] == nil {
		return
	}
	if _, ok := x.sub[msg.EventName][msg.GetActorId()]; !ok {
		return
	}
	delete(x.sub[msg.EventName], msg.GetActorId())
	x.Logger().Debug("EventStream unsubscribe", "id", msg.GetActorId(), "eventName", msg.EventName)
	// last subscriber for this event on this node: drop the etcd registration too
	if len(x.sub[msg.EventName]) == 0 {
		delete(x.sub, msg.EventName)
		x.enqueueEventSync(msg.EventName, false)
		x.Logger().Debug("EventStream unsubscribe from etcd: ", "eventName", msg.EventName)
	}
}

func (x *eventStream) broadcastPublish(ctx Context, msg proto.Message) {
	if msg == nil {
		return
	}
	// Deliver to local subscribers directly from x.sub so Subscribe -> PublishGlobal preserves
	// strict local mailbox ordering without waiting on async etcd registration, and exclude
	// x.nodeId from remote broadcast targets so Watch echoes never cause duplicate delivery.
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
	// initial full load + continuous watch, in the provider so this actor stays etcd-free
	var err error
	x.stopWatch, err = x.provider.watchEventStream(ctx, x.eventStreamPrefix, func(op watchOp, key string, val []byte) {
		if err := x.parseWatchEventStream(op, key, val); err != nil {
			x.Logger().Warn("invalid event subscription", "key", key, "err", err)
		}
	})
	return err
}

func (x *eventStream) parseWatchEventStream(op watchOp, key string, value []byte) (err error) {
	suffix, ok := strings.CutPrefix(key, x.eventStreamPrefix)
	eventName, id, found := strings.Cut(suffix, "/")
	if !ok || !found || eventName == "" {
		return fmt.Errorf("invalid subscription key %q", key)
	}
	nodeId, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid subscription node: %w", err)
	}
	if op == watchDelete {
		if actors, ok := x.eventStreamMaps.Get(eventName); ok && actors != nil {
			actors.Delete(nodeId)
		}
		x.Logger().Debug("event stream key delete, success", "key", key)
		return nil
	}
	actorRef := newActorRefFromAID(string(value), x.System())
	// newActorRefFromAID never returns nil: a malformed AID yields a ref with empty fields,
	// so empty kind/name is the only way to detect one.
	if actorRef.Kind() == "" || actorRef.Name() == "" {
		return fmt.Errorf("invalid eventStream, unparsable actor id %q, key:%v", string(value), key)
	}
	// GetOrCreate, not Get/nil-check/Set: this is the provider's watch goroutine and
	// registerEventStream is the sync worker's, so a racing Set would drop one per-event map.
	x.eventStreamMaps.GetOrCreate(eventName, safemap.NewRWMap[uint64, ActorRef]).Set(nodeId, actorRef)
	x.Logger().Debug("event stream key add, success", "key", key)
	return nil
}

func (x *eventStream) getEventNamePath(eventName string) string {
	return x.eventStreamPrefix + eventName + "/" + strconv.FormatUint(x.nodeId, 10)
}

func (x *eventStream) getRemoteActorsByEvent(event proto.Message) []ActorRef {
	eventName := string(proto.MessageName(event))
	actors, b := x.eventStreamMaps.Get(eventName)
	if !b {
		return nil
	}
	var ret []ActorRef
	actors.Range(func(nodeId uint64, ref ActorRef) bool {
		if nodeId != x.nodeId {
			ret = append(ret, ref)
		}
		return true
	})
	return ret
}

// enqueueEventSync records the latest desired state for event and wakes the background worker.
// Coalesced per event: rapid subscribe/unsubscribe pairs never queue stale commands.
func (x *eventStream) enqueueEventSync(event string, wantRegistered bool) {
	x.syncMu.Lock()
	if x.desiredRegistered == nil {
		x.desiredRegistered = make(map[string]bool)
	}
	if x.pendingEventSync == nil {
		x.pendingEventSync = make(map[string]struct{})
	}
	x.desiredRegistered[event] = wantRegistered
	x.pendingEventSync[event] = struct{}{}
	if x.syncNotify == nil {
		x.syncNotify = make(chan struct{}, 1)
	}
	notify := x.syncNotify
	x.syncMu.Unlock()
	select {
	case notify <- struct{}{}:
	default:
	}
}

func (x *eventStream) pendingSyncCount() int {
	x.syncMu.Lock()
	n := len(x.pendingEventSync)
	x.syncMu.Unlock()
	return n
}

// syncPendingOnce attempts to reconcile every unconverged event against its CURRENT desired
// state, returning whether any pending items remain (due to failure or concurrent state flip).
func (x *eventStream) syncPendingOnce(ctx context.Context) bool {
	if ctx == nil {
		ctx = context.Background()
	}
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
			// A failed Put may have committed before its response was lost. Always
			// confirm deletion before forgetting the last subscriber's registration.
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
		matched := x.desiredRegistered[event] == wantRegistered
		if matched {
			delete(x.pendingEventSync, event)
			if !wantRegistered {
				delete(x.desiredRegistered, event)
			}
		} else {
			// Desired state flipped while the RPC was in flight; re-sync on next pass.
			hasRemaining = true
		}
		x.syncMu.Unlock()

		if matched {
			if wantRegistered {
				x.eventStreamMaps.GetOrCreate(event, safemap.NewRWMap[uint64, ActorRef]).Set(x.nodeId, x.Self())
			} else if actors, ok := x.eventStreamMaps.Get(event); ok {
				actors.Delete(x.nodeId)
			}
		}
	}
	return hasRemaining
}

func (x *eventStream) startSyncWorker() {
	x.syncMu.Lock()
	if x.syncStarted {
		x.syncMu.Unlock()
		return
	}
	if x.syncNotify == nil {
		x.syncNotify = make(chan struct{}, 1)
	}
	x.syncStarted = true
	ctx, cancel := context.WithCancel(context.Background())
	x.syncCtx = ctx
	x.syncCancel = cancel
	done := make(chan struct{})
	x.syncDone = done
	notify := x.syncNotify
	interval := x.retryInterval
	if interval <= 0 {
		interval = time.Second
	}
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
			case <-notify:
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
					retryTimer = time.NewTimer(interval)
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
	x.syncStarted = false
	x.syncMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}
