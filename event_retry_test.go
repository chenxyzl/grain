package grain

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	internalmsg "github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/message"
	"google.golang.org/protobuf/proto"
)

type retryEventProvider struct {
	eventStreamProvider
	failedPut    atomic.Bool
	failedDelete atomic.Bool
	puts         atomic.Int32
	deletes      atomic.Int32
}

func (p *retryEventProvider) registerEventStream(key, value string) error {
	p.puts.Add(1)
	if !p.failedPut.Swap(true) {
		return errors.New("temporary register failure")
	}
	return p.eventStreamProvider.registerEventStream(key, value)
}
func (p *retryEventProvider) unregisterEventStream(key string) error {
	p.deletes.Add(1)
	if !p.failedDelete.Swap(true) {
		return errors.New("temporary unregister failure")
	}
	return p.eventStreamProvider.unregisterEventStream(key)
}

func TestEventRegistrationRetriesWithoutAnotherSubscribe(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	provider := &retryEventProvider{}
	es := newEventStream(1, provider, sys.config.getEventStreamWatchPath()).(*eventStream)
	ref, err := sys.SpawnNamed(func() IActor { return es }, "events")
	if err != nil {
		t.Fatal(err)
	}
	sys.eventStream = ref
	defer sys.Poison(ref)
	sub, err := sys.SpawnNamed(func() IActor { return &schedulerTestActor{} }, "subscriber")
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
	es := newEventStream(1, provider, sys.config.getEventStreamWatchPath()).(*eventStream)
	proc := buildProcessor(sys, newOpts(func() IActor { return es }, withOptsDirectSelf("events", sys.addr, sys)))
	sys.registry.register(proc.self().GetId(), proc)
	// Run transitions directly; any timer tick stays queued until the test finishes.
	proc.scheduler.drainStatus.Store(int32(drainRunning))
	defer es.PreStop()
	subscriber := newDirectActorRef(defaultLocalKind, "subscriber", sys.addr, sys)
	subscribe := &message.Subscribe{ActorId: subscriber.GetId(), EventName: "event"}
	unsubscribe := &message.Unsubscribe{ActorId: subscriber.GetId(), EventName: "event"}
	es.subscribe(nil, subscribe)     // Put fails, retry scheduled
	es.unsubscribe(nil, unsubscribe) // Delete fails, desired state becomes absent
	es.retryRegistrations()
	if provider.has(es.getEventNamePath("event")) {
		t.Fatal("retry re-registered an unsubscribed event")
	}
	if es.cancelRetry != nil {
		t.Fatal("successful retry retained timer")
	}
	es.subscribe(nil, subscribe)
	provider.failedDelete.Store(false)
	es.unsubscribe(nil, unsubscribe) // deletion fails again
	es.subscribe(nil, subscribe)     // successful re-subscription cancels the failed delete
	es.retryRegistrations()          // a tick already queued before cancellation
	if !provider.has(es.getEventNamePath("event")) {
		t.Fatal("stale tick deleted re-subscribed event")
	}
	if len(es.pendingEventSync) != 0 || es.cancelRetry != nil {
		t.Fatal("successful operation retained failed registration")
	}
}

type blockedRetryProvider struct {
	eventStreamProvider
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (p *blockedRetryProvider) registerEventStream(string, string) error {
	if p.calls.Add(1) == 2 {
		close(p.entered)
		<-p.release
	}
	return errors.New("etcd unavailable")
}

func TestSlowEventRetryDoesNotAccumulateAndShutdownStopsRetry(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	provider := &blockedRetryProvider{entered: make(chan struct{}), release: make(chan struct{})}
	unblock := sync.OnceFunc(func() { close(provider.release) })
	defer unblock()
	es := newEventStream(1, provider, sys.config.getEventStreamWatchPath()).(*eventStream)
	ref, err := sys.SpawnNamed(func() IActor { return es }, "slow-retry")
	if err != nil {
		t.Fatal(err)
	}
	defer sys.Poison(ref)
	sys.eventStream = ref
	sub := newDirectActorRef(defaultLocalKind, "subscriber", sys.addr, sys)
	sys.Subscribe(sub, &message.ErrCode{})
	receiveTestValue(t, provider.entered)
	// Keep the retry RPC in progress across two further timer ticks.
	time.Sleep(2200 * time.Millisecond)
	proc := sys.registry.lookup(ref.GetId()).(*processorMailBox)
	if queued := proc.mailbox.Len(); queued != 0 {
		t.Fatalf("slow retry accumulated %d messages", queued)
	}
	stopped := make(chan bool, 1)
	go func() { stopped <- sys.stopActors() }()
	waitFor(t, sys.isDraining, "shutdown admission to close")
	unblock()
	if !receiveTestValue(t, stopped) {
		t.Fatal("retry kept the event stream alive during shutdown")
	}
	if calls := provider.calls.Load(); calls != 2 {
		t.Fatalf("unexpected retry after shutdown: %d calls", calls)
	}
}

func TestEventRetryRecoversFromFullMailbox(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	provider := &retryEventProvider{}
	es := newEventStream(1, provider, sys.config.getEventStreamWatchPath()).(*eventStream)
	proc := buildProcessor(sys, newOpts(func() IActor { return es }, withOptsDirectSelf("full-retry", sys.addr, sys), WithOptsMailboxSize(1), WithOptsMailboxMaxSize(1)))
	sys.registry.register(proc.self().GetId(), proc)
	proc.scheduler.drainStatus.Store(int32(drainRunning)) // leave Initialize filling the mailbox
	defer es.PreStop()
	sub := newDirectActorRef(defaultLocalKind, "subscriber", sys.addr, sys)
	es.subscribe(nil, &message.Subscribe{ActorId: sub.GetId(), EventName: "event"})
	time.Sleep(1200 * time.Millisecond) // first timer tick cannot enter
	if es.retryPending.Load() {
		t.Fatal("overflow left retry marked pending")
	}
	proc.mailbox.Pop()
	waitFor(t, func() bool { return proc.mailbox.Len() == 1 }, "retry admission after capacity becomes available")
	ctx, _ := proc.mailbox.Pop()
	if _, ok := ctx.Message().(*internalmsg.RetryEventRegistrations); !ok {
		t.Fatal("expected retry tick")
	}
	es.Receive(ctx)
	if !provider.has(es.getEventNamePath("event")) {
		t.Fatal("registration never recovered after mailbox overflow")
	}
	if es.retryPending.Load() || es.cancelRetry != nil {
		t.Fatal("successful retry retained pending state or timer")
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

func (p *uncertainEventProvider) registerEventStream(key, value string) error {
	p.puts++
	if p.applyPut {
		_ = p.eventStreamProvider.registerEventStream(key, value)
	}
	return errors.New("Put response unavailable")
}
func (p *uncertainEventProvider) unregisterEventStream(key string) error {
	p.deletes++
	if p.failDelete {
		return errors.New("Delete failed")
	}
	return p.eventStreamProvider.unregisterEventStream(key)
}

func newSerialEventStream(t *testing.T, provider iProvider) (*system, *eventStream) {
	t.Helper()
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	es := newEventStream(1, provider, sys.config.getEventStreamWatchPath()).(*eventStream)
	proc := buildProcessor(sys, newOpts(func() IActor { return es }, withOptsDirectSelf("serial-events", sys.addr, sys)))
	sys.registry.register(proc.self().GetId(), proc)
	// Run actor transitions synchronously. Timer callbacks can only enqueue.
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
			id := newDirectActorRef(defaultLocalKind, "subscriber", sys.addr, sys).GetId()
			es.subscribe(nil, &message.Subscribe{ActorId: id, EventName: "event"})
			if len(es.pendingEventSync) != 1 {
				t.Fatal("failed registration was not tracked")
			}
			es.unsubscribe(nil, &message.Unsubscribe{ActorId: id, EventName: "event"})
			if len(es.sub["event"]) != 0 {
				t.Fatal("canceled subscriber retained")
			}
			if tc.deleteFails {
				if len(es.pendingEventSync) != 1 {
					t.Fatal("failed deletion was forgotten")
				}
				provider.failDelete = false
				es.retryRegistrations()
			}
			if len(es.pendingEventSync) != 0 || es.cancelRetry != nil {
				t.Fatal("successful cancellation retained retry work")
			}
			if provider.has(es.getEventNamePath("event")) {
				t.Fatal("remote subscription survived cancellation")
			}
			puts, deletes := provider.puts, provider.deletes
			es.retryRegistrations() // a tick already queued before cancellation
			if provider.puts != puts || provider.deletes != deletes {
				t.Fatal("stale tick replayed a canceled operation")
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
	first := newDirectActorRef(defaultLocalKind, "first", sys.addr, sys).GetId()
	second := newDirectActorRef(defaultLocalKind, "second", sys.addr, sys).GetId()
	es.subscribe(nil, &message.Subscribe{ActorId: first, EventName: "event"})
	es.subscribe(nil, &message.Subscribe{ActorId: second, EventName: "event"})
	es.unsubscribe(nil, &message.Unsubscribe{ActorId: first, EventName: "event"})
	if len(es.pendingEventSync) != 1 {
		t.Fatal("cancellation discarded retry needed by another subscriber")
	}
	es.retryRegistrations()
	if !provider.has(es.getEventNamePath("event")) || provider.deletes.Load() != 0 {
		t.Fatal("remaining subscriber lost registration")
	}
	if len(es.pendingEventSync) != 0 || es.cancelRetry != nil {
		t.Fatal("successful registration retained retry work")
	}
}
