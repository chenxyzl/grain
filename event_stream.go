package grain

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/ringbuffer"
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
	sub              map[string]map[string]ActorRef
	pendingEventSync map[string]struct{}
	cancelRetry      context.CancelFunc
	retryPending     atomic.Bool // queued or executing; shared with the timer callback
}

func newEventStream(nodeId uint64, provider eventRegistry, eventStreamPrefix string) *eventStream {
	return &eventStream{
		nodeId:            nodeId,
		provider:          provider,
		eventStreamPrefix: eventStreamPrefix,
		eventStreamMaps:   safemap.NewRWMap[string, *safemap.RWMap[uint64, ActorRef]](),
		sub:               make(map[string]map[string]ActorRef)}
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
		x.System().Poison(x.Self())
	}
}

func (x *eventStream) PreStop() {
	if x.stopWatch != nil {
		x.stopWatch()
	}
	x.stopRetry()
	x.Logger().Info("eventStream stopped ...")
}

func (x *eventStream) Receive(ctx Context) {
	switch msg := ctx.Message().(type) {
	case *message.RetryEventRegistrations:
		x.retryRegistrations()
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
	subscribers := x.sub[msg.EventName]
	first := len(subscribers) == 0
	if subscribers == nil {
		subscribers = make(map[string]ActorRef)
		x.sub[msg.EventName] = subscribers
	}
	// Update the desired state before synchronizing it with etcd.
	subscribers[msg.GetActorId()] = newActorRefFromAID(msg.GetActorId(), x.System())
	if first {
		x.syncEventRegistration(msg.EventName)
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
		x.syncEventRegistration(msg.EventName)
		x.Logger().Debug("EventStream unsubscribe from etcd: ", "eventName", msg.EventName)
	}
}

func (x *eventStream) broadcastPublish(_ Context, msg proto.Message) {
	actors := x.getActorsByEventFromEventStream(msg)
	for _, actorRef := range actors {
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
	// registerEventStream is the actor's, so a racing Set would drop one per-event map.
	x.eventStreamMaps.GetOrCreate(eventName, safemap.NewRWMap[uint64, ActorRef]).Set(nodeId, actorRef)
	x.Logger().Debug("event stream key add, success", "key", key)
	return nil
}

func (x *eventStream) getEventNamePath(eventName string) string {
	return x.eventStreamPrefix + eventName + "/" + strconv.FormatUint(x.nodeId, 10)
}

// pendingEventSync contains event keys that have not converged, not a queue of
// old Put/Delete commands. The current subscriber table determines the operation.
func (x *eventStream) syncEventRegistration(event string) {
	wantRegistered := len(x.sub[event]) > 0
	path := x.getEventNamePath(event)
	var err error
	if wantRegistered {
		err = x.provider.registerEventStream(path, x.Self().ID())
	} else {
		// A failed Put may have committed before its response was lost. Always
		// confirm deletion before forgetting the last subscriber's registration.
		err = x.provider.unregisterEventStream(path)
	}
	if err != nil {
		if x.pendingEventSync == nil {
			x.pendingEventSync = make(map[string]struct{})
		}
		x.pendingEventSync[event] = struct{}{}
		x.Logger().Error("sync event registration failed", "event", event, "wantRegistered", wantRegistered, "err", err)
	} else {
		delete(x.pendingEventSync, event)
		if wantRegistered {
			x.eventStreamMaps.GetOrCreate(event, safemap.NewRWMap[uint64, ActorRef]).Set(x.nodeId, x.Self())
		} else if actors, ok := x.eventStreamMaps.Get(event); ok {
			actors.Delete(x.nodeId)
		}
	}
	x.updateRetryTimer()
}
func (x *eventStream) getActorsByEventFromEventStream(event proto.Message) []ActorRef {
	eventName := string(proto.MessageName(event))
	actors, b := x.eventStreamMaps.Get(eventName)
	if !b {
		return nil
	}
	var ret []ActorRef
	actors.Range(func(nodeId uint64, ref ActorRef) bool {
		ret = append(ret, ref)
		return true
	})
	return ret
}

// Retry only failed keys, deriving Put/Delete from the current subscriber table.
// A queued old tick therefore cannot replay a stale delete after re-subscription.
func (x *eventStream) retryRegistrations() {
	defer x.retryPending.Store(false)
	for event := range x.pendingEventSync {
		if x.System().isStopping() {
			x.stopRetry()
			return
		}
		x.syncEventRegistration(event)
	}
}
func (x *eventStream) updateRetryTimer() {
	if len(x.pendingEventSync) == 0 {
		x.stopRetry()
		return
	}
	if x.cancelRetry != nil || x.System().isStopping() {
		return
	}
	// Bind this background callback to the current processor, just like the
	// write-stream receiver. A late tick must never reach a replacement actor.
	owner := x.executionGate.owner
	tick := &message.RetryEventRegistrations{}
	x.cancelRetry = startTimer(time.Second, time.Second, func() {
		if x.System().isStopping() || owner.lifecycle.stopRequested.Load() || !x.retryPending.CompareAndSwap(false, true) {
			return
		}
		// A full mailbox must not leave the pending latch set forever. The next
		// timer tick retries admission without dropping a business message.
		if owner.enqueue(newContext(owner.self(), nil, tick, x.System().nextSnId(), x.System())) != ringbuffer.PushOK {
			x.retryPending.Store(false)
		}
	})
}
func (x *eventStream) stopRetry() {
	if x.cancelRetry != nil {
		x.cancelRetry()
		x.cancelRetry = nil
	}
}
