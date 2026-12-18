package grain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/remote"
	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/proto"
)

func TestReservedKindsOnlyAvailableToFramework(t *testing.T) {
	s := newTestSystem(t)
	defer s.stopActors()
	producer := func() Actor { t.Fatal("reserved kind invoked producer"); return nil }
	for _, kind := range []string{"local", "system", "reply", "write_stream"} {
		t.Run(kind, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if !errors.Is(err, ErrInvalidName) {
					t.Fatalf("expected ErrInvalidName, got %v", err)
				}
			}
			_, err := s.SpawnNamed(producer, "42", WithKindName(kind))
			check(err)
			_, err = s.Spawn(producer, WithKindName(kind), WithKindName("valid"))
			check(err)
			_, err = s.ClusterRef(kind, "42")
			check(err)
			_, err = NewSystem("test", WithEtcdEndpoints("unused"), WithKind(kind, producer))
			check(err)
			_, err = NewSystem("test", WithEtcdEndpoints("unused"), WithKind("valid", producer, WithKindName(kind)))
			check(err)
		})
	}
	ref, err := s.SpawnNamed(func() Actor { return &replier{reply: func() proto.Message { return &message.Unsubscribe{} }} }, "42", WithKindName("player"))
	if err != nil || ref.Kind() != "player" {
		t.Fatal(ref, err)
	}
	if _, err := Ask[*message.Unsubscribe](t.Context(), ref, &message.Subscribe{}); err != nil {
		t.Fatal(err)
	}
}

type startupProvider struct {
	clusterProvider
	entered  chan struct{}
	result   chan error
	released bool
}

func (p *startupProvider) start(_ context.Context, _ func(error), _ func(), _ string, c *config, _ *slog.Logger) error {
	c.state.NodeId = 1
	return nil
}
func (p *startupProvider) stop(revoke bool) { p.released = revoke }
func (p *startupProvider) watchEventStream(ctx context.Context, _ string, _ func(watchOp, string, []byte)) (context.CancelFunc, error) {
	close(p.entered)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case err := <-p.result:
		return nil, err
	}
}

func TestRequiredEventWatchBlocksReadinessAndRollsBack(t *testing.T) {
	s := newSystem(newConfig("test", "1", nil, WithGRPCListenAddr("127.0.0.1:0"), WithLogger(discardLogger())))
	p := &startupProvider{entered: make(chan struct{}), result: make(chan error, 1)}
	s.clusterProvider = p
	result := make(chan error, 1)
	go func() { result <- s.Start(t.Context()) }()
	receiveTestValue(t, p.entered)
	if s.running() {
		t.Error("system ready before event watch")
	}
	failure := errors.New("subscription snapshot unavailable")
	p.result <- failure
	err := receiveTestValue(t, result)
	if !errors.Is(err, failure) || !strings.Contains(err.Error(), "event stream") {
		t.Fatal(err)
	}
	if !p.released || s.running() || !s.isStopping() {
		t.Fatal("incomplete event stream rollback")
	}
	select {
	case <-s.Done():
	default:
		t.Fatal("done not closed")
	}
	l, err := net.Listen("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
}

type watchFixture struct {
	clientv3.KV
	clientv3.Watcher
	snapshots chan *clientv3.GetResponse
	channels  chan chan clientv3.WatchResponse
}

func (w *watchFixture) Get(ctx context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case s := <-w.snapshots:
		if s == nil {
			return nil, errors.New("snapshot failed")
		}
		return s, nil
	}
}
func (w *watchFixture) Watch(ctx context.Context, _ string, _ ...clientv3.OpOption) clientv3.WatchChan {
	ch := make(chan clientv3.WatchResponse, 1)
	ch <- clientv3.WatchResponse{Created: true}
	w.channels <- ch
	return ch
}

func TestEventWatchRecoveryDropsDeletedKeysAndFailsOnSnapshotError(t *testing.T) {
	fixture := &watchFixture{snapshots: make(chan *clientv3.GetResponse, 3), channels: make(chan chan clientv3.WatchResponse, 2)}
	for i, key := range []string{"old", "new"} {
		fixture.snapshots <- &clientv3.GetResponse{Header: &etcdserverpb.ResponseHeader{Revision: int64(i + 1)}, Kvs: []*mvccpb.KeyValue{{Key: []byte(key)}}}
	}
	fixture.snapshots <- nil
	client := clientv3.NewCtxClient(t.Context())
	client.KV = fixture
	client.Watcher = fixture
	fatal := make(chan error, 1)
	p := &providerEtcd{client: client, config: newConfig("test", "v", nil), logger: discardLogger(), fail: func(err error) { fatal <- err }}
	changes := make(chan string, 4)
	stop, err := p.watchEventStream(t.Context(), "/", func(op watchOp, key string, _ []byte) { changes <- fmt.Sprintf("%d:%s", op, key) })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	close(receiveTestValue(t, fixture.channels))
	for _, want := range []string{"0:old", "0:new", "1:old"} {
		if got := receiveTestValue(t, changes); got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	}
	close(receiveTestValue(t, fixture.channels))
	select {
	case err := <-fatal:
		if !strings.Contains(err.Error(), "snapshot failed") {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("watch loss ignored")
	}
}

func TestQueuedWritesReachPeerOnShutdown(t *testing.T) {
	const total = 128
	received := make(chan struct{}, total)
	peer := remote.NewRpcServer(func(*remote.Envelope) { received <- struct{}{} }, "127.0.0.1:0", func(err error) { t.Error(err) }, discardLogger())
	if err := peer.Start(); err != nil {
		t.Fatal(err)
	}
	defer peer.Stop()
	s := newTestSystem(t)
	target := newDirectActorRef("local", "sink", peer.Addr(), s)
	for range total {
		target.Tell(&message.Subscribe{})
	}
	if !s.stopActors() {
		t.Fatal("stream failed to drain")
	}
	if got := len(received); got != total {
		t.Fatalf("received %d/%d messages", got, total)
	}
}

func TestShutdownCancelsStartingSystem(t *testing.T) {
	s := newSystem(newConfig("test", "1", nil, WithGRPCListenAddr("127.0.0.1:0"), WithLogger(discardLogger())))
	p := &startupProvider{entered: make(chan struct{})}
	s.clusterProvider = p
	result := make(chan error, 1)
	go func() { result <- s.Start(t.Context()) }()
	receiveTestValue(t, p.entered)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := receiveTestValue(t, result); !errors.Is(err, ErrSystemStopping) {
		t.Fatal(err)
	}
	if !p.released || s.lifecycle.current() != systemStopped {
		t.Fatal("startup was not rolled back")
	}
	if _, err := s.NodeExtData("k"); !errors.Is(err, ErrSystemStopping) {
		t.Fatal(err)
	}
}

func TestPoisonClosesAdmissionAndDrainsAcceptedMessages(t *testing.T) {
	s := newFakeSys()
	a := &reentryActor{blockStart: true, blockedAt: make(chan string), block: make(chan struct{}), processed: make(chan string, 2)}
	p := newTestProcessor(s, a, 8)
	p.init()
	receiveTestValue(t, a.blockedAt)
	p.self().Tell(&message.Unsubscribe{EventName: "accepted"})
	p.poison()
	p.self().Tell(&message.Unsubscribe{EventName: "late"})
	close(a.block)
	if !s.stopActors() {
		t.Fatal("drain timed out")
	}
	if len(a.processed) != 1 || <-a.processed != "accepted" || !a.stopped.Load() {
		t.Fatal("wrong drain boundary")
	}
}

type drainOrderActor struct {
	BaseActor
	order chan string
}

func (a *drainOrderActor) Started()        {}
func (a *drainOrderActor) Receive(Context) {}
func (a *drainOrderActor) PreStop()        { a.order <- a.Self().Name() }

func TestDrainRespectsServiceDependencies(t *testing.T) {
	s := newFakeSys()
	order := make(chan string, 4)
	for _, item := range []struct {
		name, kind string
		first      bool
	}{
		{"writer", defaultWriteStreamKind, false}, {"events", defaultSystemKind, false}, {"late", defaultLocalKind, false}, {"ordinary", defaultLocalKind, true},
	} {
		if _, err := s.spawnNamed(func() Actor { return &drainOrderActor{order: order} }, item.name, withBuiltinKind(item.kind), WithStopFirst(item.first)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ordinary", "late", "events", "writer"} {
		if got := receiveTestValue(t, order); got != want {
			t.Fatalf("got %s want %s", got, want)
		}
	}
}

func TestDrainInboundRequestsAndReplies(t *testing.T) {
	s := newTestSystem(t)
	target := newDirectActorRef(defaultLocalKind, "target", s.addr, s)
	incoming := captureRoute(s, target)
	sender := newReplyRef(42, "peer:1234", s)
	outgoing := captureRoute(s, s.routing.resolve(s, sender).stream)
	waiting := s.registerAsk(55)
	var dropped []DeadLetter
	s.config.deadLetterHandler = func(d DeadLetter) { dropped = append(dropped, d) }
	s.lifecycle.setPhase(systemDraining)
	s.registry.closeRegistration()
	e := &remote.Envelope{Target: target.ID(), Sender: sender.ID(), MsgName: string(proto.MessageName(&message.Subscribe{}))}
	s.recvEnvelope(e)
	rejection := receiveTestValue(t, outgoing.sent)
	if rejection.Target().ID() != sender.ID() || rejection.Message().(*message.ErrCode).Code != int32(message.CodeSystemStopping) {
		t.Fatal("wrong rejection")
	}
	e.Sender = ""
	s.recvEnvelope(e)
	if len(incoming.sent) != 0 || len(dropped) != 2 || dropped[1].Reason != DeadLetterReasonStopped {
		t.Fatal("wrong admission or dead letter handling")
	}
	e.Target = newReplyRef(55, s.addr, s).ID()
	s.recvEnvelope(e)
	if _, ok := receiveTestValue(t, waiting).(*message.Subscribe); !ok {
		t.Fatal("reply lost")
	}
	if s.registerAsk(77) != nil {
		t.Fatal("new Ask admitted")
	}
}

func TestWriterInterruptedAtSharedDeadline(t *testing.T) {
	s := newFakeSys()
	s.lifecycle.setPhase(systemDraining)
	w := newStreamWriterActor("unused", nil, nil)
	defer w.interrupt()
	opts := newOpts(func() Actor { return w }, withBuiltinKind(defaultWriteStreamKind))
	opts.selfRef = newDirectActorRef(defaultWriteStreamKind, "writer", s.addr, s)
	p := buildProcessor(s, opts)
	// Simulate a drainer stuck inside a transport call.
	p.scheduler.drainStatus.Store(int32(drainRunning))
	s.registry.processes.Set(p.self().ID(), p)
	if s.drainPhase(writers, []process{p}, time.Now()) || w.ctx.Err() == nil {
		t.Fatal("writer outlived shared deadline without cancellation")
	}
}
