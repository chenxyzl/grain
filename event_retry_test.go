package grain

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"google.golang.org/protobuf/proto"
)

type retryEventProvider struct {
	eventStreamProvider
	failedPut    atomic.Bool
	failedDelete atomic.Bool
	puts         atomic.Int32
	deletes      atomic.Int32
}

func (p *retryEventProvider) registerEventStream(ctx context.Context, key, value string) error {
	p.puts.Add(1)
	if !p.failedPut.Swap(true) {
		return errors.New("temporary register failure")
	}
	return p.eventStreamProvider.registerEventStream(ctx, key, value)
}
func (p *retryEventProvider) unregisterEventStream(ctx context.Context, key string) error {
	p.deletes.Add(1)
	if !p.failedDelete.Swap(true) {
		return errors.New("temporary unregister failure")
	}
	return p.eventStreamProvider.unregisterEventStream(ctx, key)
}

func TestEventRegistrationRetriesWithoutAnotherSubscribe(t *testing.T) {
	t.Parallel()
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	provider := &retryEventProvider{}
	es := newEventStream(1, provider, sys.config.getEventStreamWatchPath(), t.Context())
	ref, err := sys.SpawnNamed(func() Actor { return es }, "events")
	if err != nil {
		t.Fatal(err)
	}
	sys.eventStream = ref
	defer sys.Poison(ref)
	sub, err := sys.SpawnNamed(func() Actor { return &schedulerTestActor{} }, "subscriber")
	if err != nil {
		t.Fatal(err)
	}
	defer sys.Poison(sub)
	event := &message.ErrCode{}
	path := es.getEventNamePath(string(proto.MessageName(event)))
	sys.Subscribe(sub, event)
	waitFor(t, func() bool { return provider.has(path) }, "failed registration retry")
	sys.Unsubscribe(sub, event)
	waitFor(t, func() bool { return !provider.has(path) }, "failed deletion retry")
	if provider.puts.Load() < 2 || provider.deletes.Load() < 2 {
		t.Fatal("transient failure was not retried")
	}
}

func TestEventRetryUsesCurrentSubscriptionState(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	provider := &retryEventProvider{}
	es := newEventStream(1, provider, sys.config.getEventStreamWatchPath(), t.Context())
	opts, err := newOpts(func() Actor { return es }, withOptsDirectSelf("events", sys.addr, sys))
	if err != nil {
		t.Fatal(err)
	}
	proc, err := buildProcessor(sys, opts)
	if err != nil {
		t.Fatal(err)
	}
	sys.registry.register(proc.self().ID(), proc)
	// Run transitions synchronously without starting the background worker.
	proc.scheduler.drainStatus.Store(int32(drainRunning))
	defer es.PreStop()
	subscriber := newDirectActorRef(defaultLocalKind, "subscriber", sys.addr, sys)
	subscribe := &message.Subscribe{ActorId: subscriber.ID(), EventName: "event"}
	unsubscribe := &message.Unsubscribe{ActorId: subscriber.ID(), EventName: "event"}
	es.subscribe(subscribe)
	es.syncPendingOnce(context.Background()) // Put fails, stays pending
	es.unsubscribe(unsubscribe)              // desired state becomes absent
	es.syncPendingOnce(context.Background()) // Delete fails, stays pending
	es.syncPendingOnce(context.Background()) // Retry executes Delete and succeeds
	if provider.has(es.getEventNamePath("event")) {
		t.Fatal("retry re-registered an unsubscribed event")
	}
	if es.pendingSyncCount() != 0 {
		t.Fatal("successful retry retained pending state")
	}
	es.subscribe(subscribe)
	es.syncPendingOnce(context.Background())
	provider.failedDelete.Store(false)
	es.unsubscribe(unsubscribe)
	es.syncPendingOnce(context.Background()) // deletion fails
	es.subscribe(subscribe)                  // desired state flips back to registered
	es.syncPendingOnce(context.Background()) // succeeds as Put
	es.syncPendingOnce(context.Background()) // redundant pass is a no-op
	if !provider.has(es.getEventNamePath("event")) {
		t.Fatal("stale tick deleted re-subscribed event")
	}
	if es.pendingSyncCount() != 0 {
		t.Fatal("successful operation retained failed registration")
	}
}

type blockedRetryProvider struct {
	eventStreamProvider
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (p *blockedRetryProvider) registerEventStream(ctx context.Context, _ string, _ string) error {
	if p.calls.Add(1) == 2 {
		close(p.entered)
		select {
		case <-p.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return errors.New("etcd unavailable")
}

func TestSlowEventRetryDoesNotAccumulateAndShutdownStopsRetry(t *testing.T) {
	t.Parallel()
	sys := newTestSystem(t)
	sys.clusterProvider = &leaseRecorder{}
	sys.logger.Store(discardLogger())
	provider := &blockedRetryProvider{entered: make(chan struct{}), release: make(chan struct{})}
	unblock := sync.OnceFunc(func() { close(provider.release) })
	defer unblock()
	es := newEventStream(1, provider, sys.config.getEventStreamWatchPath(), t.Context())
	ref, err := sys.SpawnNamed(func() Actor { return es }, "slow-retry")
	if err != nil {
		t.Fatal(err)
	}
	defer sys.Poison(ref)
	sys.eventStream = ref
	seen := make(chan string, 1)
	sub, err := sys.SpawnNamed(func() Actor { return &subscriberActor{seen: seen} }, "subscriber")
	if err != nil {
		t.Fatal(err)
	}
	sys.Subscribe(sub, &message.ErrCode{})
	receiveTestValue(t, provider.entered)
	// Even while etcd sync is blocked, local PublishLocal delivers immediately without blocking!
	sys.PublishLocal(&message.ErrCode{Code: 7, Des: "local"})
	if got := receiveTestValue(t, seen); got != sub.ID() {
		t.Fatalf("local publish blocked by slow etcd sync, got %q", got)
	}
	// Keep the retry RPC in progress without queuing retry ticks on the actor mailbox.
	time.Sleep(100 * time.Millisecond)
	proc := sys.registry.lookup(ref.ID())
	if queued := proc.mailbox.Len(); queued != 0 {
		t.Fatalf("slow retry accumulated %d messages", queued)
	}
	stopped := make(chan bool, 1)
	go func() { stopped <- sys.Shutdown(t.Context()) == nil }()
	waitFor(t, sys.isStopping, "shutdown admission to close")
	unblock()
	if !receiveTestValue(t, stopped) {
		t.Fatal("retry kept the event stream alive during shutdown")
	}
	if calls := provider.calls.Load(); calls != 2 {
		t.Fatalf("unexpected retry after shutdown: %d calls", calls)
	}
}

// uncertainEventProvider can apply a Put but lose its response, as with an RPC
// timeout. The caller cannot safely infer that the remote key is absent.
type uncertainEventProvider struct {
	eventStreamProvider
	applyPut      bool
	failDelete    bool
	puts, deletes int
}

func (p *uncertainEventProvider) registerEventStream(ctx context.Context, key, value string) error {
	p.puts++
	if p.applyPut {
		_ = p.eventStreamProvider.registerEventStream(ctx, key, value)
	}
	return errors.New("Put response unavailable")
}
func (p *uncertainEventProvider) unregisterEventStream(ctx context.Context, key string) error {
	p.deletes++
	if p.failDelete {
		return errors.New("Delete failed")
	}
	return p.eventStreamProvider.unregisterEventStream(ctx, key)
}

func newSerialEventStream(t *testing.T, provider clusterProvider) (*System, *eventStream) {
	t.Helper()
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	es := newEventStream(1, provider, sys.config.getEventStreamWatchPath(), t.Context())
	opts, err := newOpts(func() Actor { return es }, withOptsDirectSelf("serial-events", sys.addr, sys))
	if err != nil {
		t.Fatal(err)
	}
	proc, err := buildProcessor(sys, opts)
	if err != nil {
		t.Fatal(err)
	}
	sys.registry.register(proc.self().ID(), proc)
	// Run actor transitions synchronously.
	proc.scheduler.drainStatus.Store(int32(drainRunning))
	t.Cleanup(es.PreStop)
	return sys, es
}

func TestUnsubscribeReplacesFailedRegistrationWithDeletion(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		putCommitted, deleteFails bool
	}{
		{"Put failed, Delete succeeds", false, false},
		{"Put committed but response lost", true, false},
		{"Delete also fails", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &uncertainEventProvider{applyPut: tc.putCommitted, failDelete: tc.deleteFails}
			sys, es := newSerialEventStream(t, provider)
			id := newDirectActorRef(defaultLocalKind, "subscriber", sys.addr, sys).ID()
			es.subscribe(&message.Subscribe{ActorId: id, EventName: "event"})
			es.syncPendingOnce(context.Background())
			if es.pendingSyncCount() != 1 {
				t.Fatal("failed registration was not tracked")
			}
			es.unsubscribe(&message.Unsubscribe{ActorId: id, EventName: "event"})
			if len(es.sub["event"]) != 0 {
				t.Fatal("canceled subscriber retained")
			}
			es.syncPendingOnce(context.Background())
			if tc.deleteFails {
				if es.pendingSyncCount() != 1 {
					t.Fatal("failed deletion was forgotten")
				}
				provider.failDelete = false
				es.syncPendingOnce(context.Background())
			}
			if es.pendingSyncCount() != 0 {
				t.Fatal("successful cancellation retained retry work")
			}
			if provider.has(es.getEventNamePath("event")) {
				t.Fatal("remote subscription survived cancellation")
			}
			puts, deletes := provider.puts, provider.deletes
			es.syncPendingOnce(context.Background()) // redundant pass after cancellation
			if provider.puts != puts || provider.deletes != deletes {
				t.Fatal("stale pass replayed a canceled operation")
			}
			if provider.puts != 1 {
				t.Fatal("canceled registration was retried as Put")
			}
		})
	}
}

func TestUnsubscribeKeepsRegistrationRetryForRemainingSubscriber(t *testing.T) {
	provider := &retryEventProvider{}
	sys, es := newSerialEventStream(t, provider)
	first := newDirectActorRef(defaultLocalKind, "first", sys.addr, sys).ID()
	second := newDirectActorRef(defaultLocalKind, "second", sys.addr, sys).ID()
	es.subscribe(&message.Subscribe{ActorId: first, EventName: "event"})
	es.syncPendingOnce(context.Background())
	es.subscribe(&message.Subscribe{ActorId: second, EventName: "event"})
	es.unsubscribe(&message.Unsubscribe{ActorId: first, EventName: "event"})
	if es.pendingSyncCount() != 1 {
		t.Fatal("cancellation discarded retry needed by another subscriber")
	}
	es.syncPendingOnce(context.Background())
	if !provider.has(es.getEventNamePath("event")) || provider.deletes.Load() != 0 {
		t.Fatal("remaining subscriber lost registration")
	}
	if es.pendingSyncCount() != 0 {
		t.Fatal("successful registration retained retry work")
	}
}
