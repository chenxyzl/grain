package grain

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/uuid"
	"google.golang.org/protobuf/proto"
)

func TestConcurrentSpawnSharesOptions(t *testing.T) {
	s := newTestSystem(t)
	defer s.stopActors()
	opts := make([]ActorOption, 1, 2)
	opts[0] = WithMailboxSize(4)
	var group sync.WaitGroup
	for i := range 32 {
		group.Go(func() {
			name := strconv.Itoa(i)
			ref, err := s.SpawnNamed(func() Actor { return &schedulerTestActor{} }, name, opts...)
			if err != nil || ref.Name() != name {
				t.Errorf("want %s, got %v, %v", name, ref, err)
			}
		})
	}
	group.Wait()
	if opts[:2][1] != nil {
		t.Fatal("caller-owned slice was modified")
	}
}

func TestConfigurationRejectsInvalidOptions(t *testing.T) {
	for _, option := range []Option{WithShutdownTimeout(0), WithEtcdLeaseTTL(time.Millisecond), WithKind("bad", nil), WithKind("bad", func() Actor { return &schedulerTestActor{} }, WithMailboxSize(100), WithMailboxMaxSize(1))} {
		if _, err := NewSystem("test", WithEtcdEndpoints("localhost:2379"), option); err == nil {
			t.Fatal("invalid configuration accepted")
		}
	}
	s := newTestSystem(t)
	if _, err := s.SpawnNamed(func() Actor { t.Fatal("called producer"); return nil }, "bad", WithMailboxSize(-1)); err == nil {
		t.Fatal("invalid mailbox accepted")
	}
}

func TestFailedStartReleasesListener(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	// The gRPC listener cannot process etcd requests.
	l.Close()
	s, err := NewSystem("fail", WithEtcdEndpoints(addr), WithGRPCListenAddr(addr), WithEtcdRequestTimeout(100*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Spawn(func() Actor { return &schedulerTestActor{} }); !errors.Is(err, ErrNotStarted) {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err == nil {
		t.Fatal("expected startup error")
	}
	select {
	case <-s.Done():
	default:
		t.Fatal("startup did not finish cleanup")
	}
	l, err = net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
}

func TestConcurrentShutdown(t *testing.T) {
	s := newFakeSys()
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if err := s.Shutdown(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	select {
	case <-s.Done():
	default:
		t.Fatal("shutdown returned early")
	}
	if err := s.Start(t.Context()); !errors.Is(err, ErrSystemStopping) {
		t.Fatal(err)
	}
}

func TestAskCancellationReleasesPending(t *testing.T) {
	s := newFakeSys()
	received := make(chan struct{})
	p := newTestProcessor(s, &schedulerTestActor{onReceive: func(Context) { close(received) }}, 8)
	p.init()
	defer p.poison()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := Ask[proto.Message](ctx, p.self(), &message.Subscribe{}); done <- err }()
	receiveTestValue(t, received)
	cancel()
	if err := receiveTestValue(t, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	s.pending.replies.IterCb(func(_ uint64, _ chan proto.Message) { t.Error("canceled request retained") })
}

func TestTimerOwnershipEndsWithActivation(t *testing.T) {
	s := newFakeSys()
	a := &schedulerTestActor{}
	p := newTestProcessor(s, a, 8)
	p.init()
	if _, err := a.ScheduleRepeated(0, 0, &message.Subscribe{}); !errors.Is(err, ErrInvalidInterval) {
		t.Fatal(err)
	}
	if _, err := a.ScheduleRepeated(time.Hour, time.Hour, &message.Subscribe{}); err != nil {
		t.Fatal(err)
	}
	a.ScheduleOnce(time.Hour, &message.Subscribe{})
	s.ScheduleOnce(p.self(), time.Hour, &message.Subscribe{})
	p.poison()
	waitFor(t, func() bool { return s.registry.lookup(p.self().ID()) == nil }, "actor removed")
	check := func(group *timerGroup, expected int) {
		group.mu.Lock()
		defer group.mu.Unlock()
		if len(group.timers) != expected {
			t.Fatalf("got %d timers, want %d", len(group.timers), expected)
		}
	}
	check(&p.timers, 0)
	check(&s.timers, 1)
	if err := s.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(&s.timers, 0)
}

// Lose the first successful acknowledgement without undoing the real write.
type lostRegistrationReply struct {
	clusterProvider
	attempts int
}

func (p *lostRegistrationReply) setTxn(key, value string) (bool, error) {
	p.attempts++
	ok, err := p.clusterProvider.setTxn(key, value)
	if p.attempts == 1 && ok && err == nil {
		return false, context.DeadlineExceeded
	}
	return ok, err
}

func TestTwoNodeLifecycle(t *testing.T) {
	endpoint := os.Getenv("GRAIN_TEST_ETCD")
	if endpoint == "" {
		t.Skip("set GRAIN_TEST_ETCD to run the integration test")
	}
	cluster := fmt.Sprintf("grain-test-%d", time.Now().UnixNano())
	start := func(opts ...Option) *System {
		s, err := NewSystem(cluster, append([]Option{WithEtcdEndpoints(endpoint), WithGRPCListenAddr("127.0.0.1:0")}, opts...)...)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := s.Shutdown(context.Background()); err != nil {
				t.Error(err)
			}
		})
		return s
	}
	server := start(WithKind("echo", func() Actor {
		return &replier{reply: func() proto.Message { return &message.Unsubscribe{EventName: "ok"} }}
	}))
	client := start()
	if server.NodeID() == client.NodeID() {
		t.Fatal("duplicate node IDs")
	}
	for _, s := range []*System{server, client} {
		ref, err := s.Spawn(func() Actor { return &schedulerTestActor{} })
		if err != nil {
			t.Fatal(err)
		}
		n, err := strconv.ParseUint(ref.Name(), 10, 64)
		if err != nil || uuid.ParseNode(n) != s.NodeID() {
			t.Fatalf("wrong generator for node %d", s.NodeID())
		}
	}
	ref, err := client.ClusterRef("echo", "one")
	if err != nil {
		t.Fatal(err)
	}
	reply, err := Ask[*message.Unsubscribe](t.Context(), ref, &message.Subscribe{})
	if err != nil || reply.EventName != "ok" {
		t.Fatalf("reply %v, err %v", reply, err)
	}
	a, b := server.clusterProvider, client.clusterProvider
	lost := &lostRegistrationReply{clusterProvider: a}
	retryRef, err := server.ClusterRef("echo", "lost-reply")
	if err != nil {
		t.Fatal(err)
	}
	if err := defaultRegisterToCluster(lost, server.config, retryRef); err != nil || lost.attempts != 2 {
		t.Fatalf("attempts=%d, err=%v", lost.attempts, err)
	}
	if err := defaultUnregisterFromCluster(lost, server.config, retryRef); err != nil {
		t.Fatal(err)
	}
	key := "/" + cluster + "/retry"
	for _, provider := range []clusterProvider{a, a, b} {
		ok, err := provider.setTxn(key, "same-address")
		if err != nil || ok != (provider == a) {
			t.Fatalf("registration %v, %v", ok, err)
		}
	}
	if ok, err := b.removeTxn(key, "same-address"); err != nil || ok {
		t.Fatal("foreign lease removed key", err)
	}
	if err := server.SetNodeExtData("probe/nested", "nested"); err != nil {
		t.Fatal(err)
	}
	if err := server.SetNodeExtData("probe_count", "sibling"); err != nil {
		t.Fatal(err)
	}
	if err := server.SetNodeExtData("probe", ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan NodeEvent, 2)
	done := make(chan error, 1)
	go func() { done <- server.WatchNodeExtData(ctx, "probe", func(e NodeEvent) { events <- e }) }()
	if e := receiveTestValue(t, events); e.Type != NodePut || e.Value != "" {
		t.Fatal(e)
	}
	if err := server.RemoveNodeExtData("probe"); err != nil {
		t.Fatal(err)
	}
	if e := receiveTestValue(t, events); e.Type != NodeDelete {
		t.Fatal(e)
	}
	cancel()
	if err := receiveTestValue(t, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestStopRequestAllowsDrainThenInterruptsStream(t *testing.T) {
	sys := newFakeSys()
	sys.config.shutdownTimeout = 100 * time.Millisecond
	stream := newStreamWriterActor("unused", nil, nil)
	p := newTestProcessor(sys, stream, 8)
	// Prevent the drainer from entering Started or PreStop.
	<-p.scheduler.executionGate.executionPermit
	p.poison()
	select {
	case <-stream.ctx.Done():
		t.Error("stream interrupted before drain deadline")
	default:
	}
	select {
	case <-stream.ctx.Done():
	case <-time.After(time.Second):
		t.Error("stream context still live")
	}
	p.scheduler.executionGate.executionPermit <- struct{}{}
	waitFor(t, func() bool { return sys.registry.lookup(p.self().ID()) == nil }, "stream cleanup")
}
