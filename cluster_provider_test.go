package grain

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/testutil"
	"github.com/chenxyzl/grain/internal/uuid"
	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type alwaysLoseTxnProvider struct {
	leaseRecorder
	attempts atomic.Int32
	entered  chan struct{}
}

func (p *alwaysLoseTxnProvider) setTxn(string, string) (bool, error) {
	if p.attempts.Add(1) == 1 {
		close(p.entered)
	}
	return false, nil
}

func TestClusterRegisterRetryAbortsImmediatelyOnShutdown(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	prov := &alwaysLoseTxnProvider{entered: make(chan struct{})}
	sys.clusterProvider = prov
	sys.config.state.Address = sys.addr
	sys.config.state.Kinds = []string{"player"}
	sys.config.kinds["player"] = kindConfig{producer: func() Actor { return &schedulerTestActor{} }}
	sys.config.clusterRegisterAttempts = 5
	sys.config.clusterRegisterBackoff = 10 * time.Second
	sys.config.shutdownTimeout = 500 * time.Millisecond

	ref := newClusterActorRef("player", "retry-abort", sys)
	opts, err := newOpts(func() Actor { return &schedulerTestActor{} }, withOptsClusterSelf(ref))
	if err != nil {
		t.Fatal(err)
	}
	p, err := buildProcessor(sys, opts)
	if err != nil {
		t.Fatal(err)
	}
	sys.registry.register(p.self().ID(), p)
	p.init()

	receiveTestValue(t, prov.entered)
	time.Sleep(20 * time.Millisecond)

	start := time.Now()
	if err := sys.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown failed instead of aborting register backoff cleanly: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
		t.Fatalf("Shutdown waited %v instead of aborting 10s backoff immediately", elapsed)
	}
	if !prov.revoked.Load() {
		t.Fatal("lease was not revoked after clean backoff abort")
	}
}

func TestLocalActorWithClusterKindNameSkipsEtcdRegistration(t *testing.T) {
	prov := newTxnProvider()
	sys := newClusterLockSystem("10.0.0.1:5000", prov)
	localRef := newDirectActorRef("player", "local-1", "10.0.0.1:5000", sys)

	if acquired, err := sys.registerClusterActor(localRef); err != nil || acquired {
		t.Fatalf("unexpected result: acquired=%v err=%v", acquired, err)
	}
	if len(prov.kv) != 0 {
		t.Fatalf("local actor registered cluster lock in etcd: %v", prov.kv)
	}
	if err := sys.unregisterClusterActor(localRef); err != nil {
		t.Fatalf("unexpected unregister error: %v", err)
	}
}

func TestMemberWatchRecoversAndReplacesDepartedMembers(t *testing.T) {
	fixture := &testutil.WatchFixture{
		Snapshots: make(chan *clientv3.GetResponse, 4),
		Channels:  make(chan chan clientv3.WatchResponse, 4),
	}
	fixture.Snapshots <- &clientv3.GetResponse{
		Header: &etcdserverpb.ResponseHeader{Revision: 10},
		Kvs: []*mvccpb.KeyValue{
			{Key: []byte("/test/member/2"), Value: []byte(`{"NodeId":2,"Address":"10.0.0.2:9000","Kinds":["player"]}`)},
		},
	}
	fixture.Snapshots <- nil

	client := clientv3.NewCtxClient(t.Context())
	client.KV = fixture
	client.Watcher = fixture
	var changedCount atomic.Int32
	fatal := make(chan error, 1)
	p := &providerEtcd{
		client:                       client,
		config:                       newConfig("test", "v", nil),
		logger:                       discardLogger(),
		nodeMap:                      map[uint64]nodeState{1: {NodeId: 1, Address: "10.0.0.1:9000"}},
		clusterMemberChangedListener: func() { changedCount.Add(1) },
		fail:                         func(err error) { fatal <- err },
	}
	p.publishNodesLocked()
	defer func() {
		p.stopping.Store(true)
		p.workers.Wait()
	}()

	if err := p.watchMembers(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	ch1 := receiveTestValue(t, fixture.Channels)

	ch1 <- clientv3.WatchResponse{}
	ch1 <- clientv3.WatchResponse{
		Events: []*clientv3.Event{
			{Type: mvccpb.PUT, Kv: &mvccpb.KeyValue{Key: []byte("/test/member/3"), Value: []byte(`{"NodeId":3,"Address":"10.0.0.3:9000"}`)}},
			{Type: mvccpb.PUT, Kv: &mvccpb.KeyValue{Key: []byte("/test/member/4"), Value: []byte(`{"NodeId":4,"Address":"10.0.0.4:9000"}`)}},
		},
	}
	waitFor(t, func() bool { return changedCount.Load() == 1 }, "batch member change listener")

	close(ch1)
	ch2 := receiveTestValue(t, fixture.Channels)
	waitFor(t, func() bool { return changedCount.Load() == 2 }, "recovery member change listener")
	nodes, _ := p.nodeSnapshot()
	if len(nodes) != 1 || nodes[0].NodeId != 2 {
		t.Fatalf("recovery did not replace stale member set: %+v", nodes)
	}

	close(ch2)
	select {
	case err := <-fatal:
		if err == nil {
			t.Fatal("expected fatal watch loss error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unrecoverable member watch loss did not escalate")
	}
}

// TestProviderVersionNeverLeadsSnapshot verifies nodesVersion() never advances ahead of
// the paired nodeSnapshot() during batch updates.
func TestProviderVersionNeverLeadsSnapshot(t *testing.T) {
	p := &providerEtcd{
		config:  newConfig("test", "v", nil),
		logger:  discardLogger(),
		nodeMap: map[uint64]nodeState{},
	}
	p.publishNodesLocked()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					v := p.nodesVersion()
					_, snapV := p.nodeSnapshot()
					if snapV < v {
						t.Errorf("nodesVersion %d led nodeSnapshot %d", v, snapV)
						return
					}
				}
			}
		})
	}
	for i := range 200 {
		p.nodeChangeLocker.Lock()
		for j := uint64(1); j <= 10; j++ {
			p.applyMemberLocked(mvccpb.PUT, p.config.getMemberPath(j),
				[]byte(fmt.Sprintf(`{"NodeId":%d,"Address":"10.0.0.%d:%d","Kinds":["player"]}`, j, j, 5000+i)))
		}
		p.publishNodesLocked()
		p.nodeChangeLocker.Unlock()
	}
	close(stop)
	wg.Wait()
}

func TestRegisterRetryPropagatesUpdatedMemberRevision(t *testing.T) {
	client := clientv3.NewCtxClient(t.Context())
	client.KV = &testutil.LosingThenWinningKV{}
	p := &providerEtcd{
		client:  client,
		leaseId: 99,
		config:  newConfig("test", "v", nil),
		logger:  discardLogger(),
		nodeMap: map[uint64]nodeState{},
	}
	rev, err := p.register(t.Context(), "10.0.0.2:9000", 10)
	if err != nil {
		t.Fatalf("register failed: %v", err)
	}
	if rev != 42 {
		t.Fatalf("register returned stale revision %d, want 42", rev)
	}
}

type blockingPutEventProvider struct {
	eventStreamProvider
	putEntered chan struct{}
	releasePut chan struct{}
}

func (p *blockingPutEventProvider) registerEventStream(ctx context.Context, path, val string) error {
	select {
	case <-p.putEntered:
	default:
		close(p.putEntered)
	}
	select {
	case <-p.releasePut:
	case <-ctx.Done():
		return ctx.Err()
	}
	return p.eventStreamProvider.registerEventStream(ctx, path, val)
}

func TestSubscribeThenPublishGlobalDeliversLocallyEvenWhilePutBlocked(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	prov := &blockingPutEventProvider{
		putEntered: make(chan struct{}),
		releasePut: make(chan struct{}),
	}
	es := newEventStream(1, prov, sys.config.getEventStreamWatchPath(), t.Context())
	esRef, err := sys.SpawnNamed(func() Actor { return es }, eventStreamWatchName, withBuiltinKind(defaultSystemKind))
	if err != nil {
		t.Fatal(err)
	}
	defer sys.Poison(esRef)
	sys.eventStream = esRef

	got := make(chan int32, 8)
	subRef, err := sys.SpawnNamed(func() Actor {
		return &schedulerTestActor{
			onReceive: func(ctx Context) {
				if e, ok := ctx.Message().(*message.ErrCode); ok {
					got <- e.Code
				}
			},
		}
	}, "global-sub")
	if err != nil {
		t.Fatal(err)
	}
	defer sys.Poison(subRef)

	sys.Subscribe(subRef, &message.ErrCode{})
	sys.PublishGlobal(&message.ErrCode{Code: 101})

	if code := receiveTestValue(t, got); code != 101 {
		t.Fatalf("got code %d, want 101", code)
	}
	receiveTestValue(t, prov.putEntered)
	close(prov.releasePut)

	eventPath := es.getEventNamePath(string(proto.MessageName(&message.ErrCode{})))
	waitFor(t, func() bool { return prov.has(eventPath) }, "async Put completion")

	if err := es.parseWatchEventStream(watchPut, eventPath, []byte(esRef.ID())); err != nil {
		t.Fatal(err)
	}
	sys.PublishGlobal(&message.ErrCode{Code: 102})
	if code := receiveTestValue(t, got); code != 102 {
		t.Fatalf("got code %d, want 102", code)
	}
	select {
	case dup := <-got:
		t.Fatalf("duplicate local delivery after Watch echo: %d", dup)
	case <-time.After(80 * time.Millisecond):
	}

	sys.Unsubscribe(subRef, &message.ErrCode{})
	waitFor(t, func() bool { return !prov.has(eventPath) }, "async Delete completion")
	sys.PublishGlobal(&message.ErrCode{Code: 103})
	select {
	case late := <-got:
		t.Fatalf("received event %d after Unsubscribe", late)
	case <-time.After(80 * time.Millisecond):
	}
}

// TestEventStreamRemoteSnapshotZeroLeakOnUnsubscribe verifies that deleting the last remote
// subscriber removes the event key from remoteSubs and clears it from the lock-free snapshot.
func TestEventStreamRemoteSnapshotZeroLeakOnUnsubscribe(t *testing.T) {
	sys := newTestSystem(t)
	es := newEventStream(1, nil, "/test/event_stream/", t.Context())
	es._bind(newDirectActorRef(defaultSystemKind, "events", sys.addr, sys), nil)

	ev := &message.ErrCode{}
	evName := string(proto.MessageName(ev))
	remoteKey := "/test/event_stream/" + evName + "/2"
	remoteRef := newDirectActorRef(defaultSystemKind, "events", "10.0.0.2:9000", sys)

	if err := es.parseWatchEventStream(watchPut, remoteKey, []byte(remoteRef.ID())); err != nil {
		t.Fatal(err)
	}
	if refs := es.getRemoteActorsByEvent(ev); len(refs) != 1 || refs[0].ID() != remoteRef.ID() {
		t.Fatalf("remote refs = %v, want [%s]", refs, remoteRef.ID())
	}
	if err := es.parseWatchEventStream(watchDelete, remoteKey, nil); err != nil {
		t.Fatal(err)
	}
	if refs := es.getRemoteActorsByEvent(ev); len(refs) != 0 {
		t.Fatalf("expected 0 remote refs after delete, got %v", refs)
	}
	es.remoteMu.Lock()
	remaining := len(es.remoteSubs)
	es.remoteMu.Unlock()
	if remaining != 0 {
		t.Fatalf("empty event entry leaked in remoteSubs: %d", remaining)
	}
}

type ctxOnlyEventProvider struct {
	eventStreamProvider
	blockDelete bool
	entered     chan struct{}
	calls       atomic.Int32
}

func (p *ctxOnlyEventProvider) registerEventStream(ctx context.Context, path, val string) error {
	if !p.blockDelete {
		p.calls.Add(1)
		select {
		case <-p.entered:
		default:
			close(p.entered)
		}
		<-ctx.Done()
		return ctx.Err()
	}
	return p.eventStreamProvider.registerEventStream(ctx, path, val)
}

func (p *ctxOnlyEventProvider) unregisterEventStream(ctx context.Context, path string) error {
	if p.blockDelete {
		p.calls.Add(1)
		select {
		case <-p.entered:
		default:
			close(p.entered)
		}
		<-ctx.Done()
		return ctx.Err()
	}
	return p.eventStreamProvider.unregisterEventStream(ctx, path)
}

func TestEventStreamStopCancelsBlockedRPCWithoutManualUnblock(t *testing.T) {
	for _, tc := range []struct {
		name        string
		blockDelete bool
	}{
		{"blocked Put", false},
		{"blocked Delete", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := newTestSystem(t)
			sys.clusterProvider = &leaseRecorder{}
			sys.logger.Store(discardLogger())
			sys.config.shutdownTimeout = 500 * time.Millisecond

			prov := &ctxOnlyEventProvider{blockDelete: tc.blockDelete, entered: make(chan struct{})}
			es := newEventStream(1, prov, sys.config.getEventStreamWatchPath(), t.Context())
			esRef, err := sys.SpawnNamed(func() Actor { return es }, eventStreamWatchName, withBuiltinKind(defaultSystemKind), WithStopFirst(false))
			if err != nil {
				t.Fatal(err)
			}
			sys.eventStream = esRef
			sub := newDirectActorRef(defaultLocalKind, "sub", sys.addr, sys)
			sys.Subscribe(sub, &message.ErrCode{})
			if tc.blockDelete {
				path := es.getEventNamePath(string(proto.MessageName(&message.ErrCode{})))
				waitFor(t, func() bool { return prov.has(path) }, "initial Put before Delete")
				sys.Unsubscribe(sub, &message.ErrCode{})
			}
			receiveTestValue(t, prov.entered)

			if err := sys.Shutdown(t.Context()); err != nil {
				t.Fatalf("Shutdown failed while %s was in flight: %v", tc.name, err)
			}
			if got := prov.calls.Load(); got != 1 {
				t.Fatalf("unexpected retries after shutdown: got %d calls, want 1", got)
			}
		})
	}
}

func TestSubscriptionKeyBoundary(t *testing.T) {
	if _, err := NewSystem("team/game", WithEtcdEndpoints("unused")); err == nil {
		t.Fatal("accepted path")
	}
	es := newEventStream(1, nil, "/team/game/event_stream/", t.Context())
	s := newFakeSys()
	es._bind(newDirectActorRef(defaultSystemKind, "events", s.addr, s), nil)
	if err := es.parseWatchEventStream(watchDelete, es.getEventNamePath("test.Event"), nil); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"/wrong/event_stream/test.Event/1", es.eventStreamPrefix + "test.Event/1/2", es.eventStreamPrefix + "/1"} {
		if es.parseWatchEventStream(watchDelete, key, nil) == nil {
			t.Fatal(key)
		}
	}
}

func TestAddressSubscriptionSurvivesReplacement(t *testing.T) {
	s := newTestSystem(t)
	defer s.stopActors()
	provider := &eventStreamProvider{}
	es := newEventStream(1, provider, s.config.getEventStreamWatchPath(), t.Context())
	ref, err := s.SpawnNamed(func() Actor { return es }, eventStreamWatchName, withBuiltinKind(defaultSystemKind))
	if err != nil {
		t.Fatal(err)
	}
	s.eventStream = ref
	spawn := func() (*ActorRef, chan string) {
		seen := make(chan string, 1)
		sub, err := s.SpawnNamed(func() Actor { return &subscriberActor{seen: seen} }, "subscriber")
		if err != nil {
			t.Fatal(err)
		}
		return sub, seen
	}
	old, _ := spawn()
	event := &message.ErrCode{}
	key := es.getEventNamePath(string(event.ProtoReflect().Descriptor().FullName()))
	s.Subscribe(old, event)
	waitFor(t, func() bool { return provider.has(key) }, "subscription")
	s.Poison(old)
	waitFor(t, func() bool { return s.registry.lookup(old.ID()) == nil }, "old actor stop")
	replacement, seen := spawn()
	s.PublishLocal(event)
	if receiveTestValue(t, seen) != replacement.ID() {
		t.Fatal("replacement did not receive event")
	}
	s.Unsubscribe(replacement, event)
	waitFor(t, func() bool { return !provider.has(key) }, "explicit unsubscribe")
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
	if _, err := s.NodeExtData(t.Context(), "k"); !errors.Is(err, ErrSystemStopping) {
		t.Fatal(err)
	}
}

func TestEventWatchRecoveryDropsDeletedKeysAndFailsOnSnapshotError(t *testing.T) {
	fixture := &testutil.WatchFixture{Snapshots: make(chan *clientv3.GetResponse, 3), Channels: make(chan chan clientv3.WatchResponse, 2)}
	for i, key := range []string{"old", "new"} {
		fixture.Snapshots <- &clientv3.GetResponse{Header: &etcdserverpb.ResponseHeader{Revision: int64(i + 1)}, Kvs: []*mvccpb.KeyValue{{Key: []byte(key)}}}
	}
	fixture.Snapshots <- nil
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
	close(receiveTestValue(t, fixture.Channels))
	for _, want := range []string{"0:old", "0:new", "1:old"} {
		if got := receiveTestValue(t, changes); got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	}
	close(receiveTestValue(t, fixture.Channels))
	select {
	case err := <-fatal:
		if !strings.Contains(err.Error(), "snapshot failed") {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("watch loss ignored")
	}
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

func TestNilSafetyOnPublicAPIs(t *testing.T) {
	sys := newFakeSys()
	sys.logger.Store(discardLogger())
	defer sys.stopActors()

	sys.Poison(nil)
	sys.Subscribe(nil, nil)
	sys.Unsubscribe(nil, nil)
	sys.PublishLocal(nil)
	sys.PublishGlobal(nil)

	if err := sys.Start(nil); err == nil {
		t.Fatal("Start(nil) should return an error")
	}
	if err := sys.Shutdown(nil); err == nil {
		t.Fatal("Shutdown(nil) should return an error")
	}
	if err := sys.WatchNodeExtData(nil, "", func(NodeEvent) {}); err == nil {
		t.Fatal("WatchNodeExtData(nil, ...) should return an error")
	}
	if _, _, err := sys.LookupNodeExtData(nil, "k"); err == nil {
		t.Fatal("LookupNodeExtData(nil, ...) should return an error")
	}
	if err := sys.SetNodeExtData(nil, "k", "v"); err == nil {
		t.Fatal("SetNodeExtData(nil, ...) should return an error")
	}
	if err := sys.RemoveNodeExtData(nil, "k"); err == nil {
		t.Fatal("RemoveNodeExtData(nil, ...) should return an error")
	}
	ref := newDirectActorRef(defaultLocalKind, "a", sys.addr, sys)
	if _, err := Ask[*message.Unsubscribe](nil, ref, &message.Subscribe{}); err == nil {
		t.Fatal("Ask(nil, ...) should return an error")
	}

	logger, closer := NewLogger(filepath.Join(t.TempDir(), "test.log"), slog.LevelInfo)
	logger.Info("custom source attr", slog.String("source", "user-defined"))
	if err := closer.Close(); err != nil {
		t.Fatalf("logger closer failed: %v", err)
	}
}

func TestConfigNewOptionsAndObservability(t *testing.T) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	cfg, err := buildConfig("cluster",
		WithEtcdEndpoints("127.0.0.1:2379"),
		WithGRPCAdvertiseAddr("203.0.113.10:19000"),
		WithGRPCServerOptions(grpc.MaxRecvMsgSize(16<<20)),
		WithEtcdTLS(tlsCfg),
		WithEtcdAuth("user", "pass"),
		WithWriteStreamMailboxMaxSize(32768),
		WithClusterRegisterRetry(5, 50*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("valid options rejected: %v", err)
	}
	if cfg.grpcAdvertiseAddr != "203.0.113.10:19000" || len(cfg.serverOptions) != 1 ||
		cfg.etcdTLS != tlsCfg || cfg.etcdUsername != "user" || cfg.etcdPassword != "pass" ||
		cfg.writeStreamMailboxMaxSize != 32768 || cfg.clusterRegisterAttempts != 5 ||
		cfg.clusterRegisterBackoff != 50*time.Millisecond {
		t.Fatalf("options not stored as expected: %+v", cfg)
	}

	for _, bad := range []Option{
		WithGRPCAdvertiseAddr(""),
		WithGRPCAdvertiseAddr("no-port"),
		WithGRPCAdvertiseAddr("0.0.0.0:9000"),
		WithGRPCAdvertiseAddr(":9000"),
		WithWriteStreamMailboxMaxSize(4),
		WithClusterRegisterRetry(0, time.Millisecond),
		WithClusterRegisterRetry(1, 0),
	} {
		if _, err := buildConfig("cluster", bad); err == nil {
			t.Fatal("invalid option accepted")
		}
	}

	sys := newTestSystem(t)
	defer sys.stopActors()
	if sys.Addr() != sys.addr {
		t.Fatalf("Addr() = %q, want %q", sys.Addr(), sys.addr)
	}
	if members := sys.Members(); len(members) != 1 || members[0].Address != sys.addr {
		t.Fatalf("unexpected Members(): %+v", members)
	}
	if _, err := sys.SpawnNamed(func() Actor { return &schedulerTestActor{} }, "obs-1"); err != nil {
		t.Fatal(err)
	}
	if sys.ActorCount() < 1 {
		t.Fatalf("ActorCount() = %d, want >= 1", sys.ActorCount())
	}
	for _, badKey := range []string{"", "/leading", "trailing/", "double//slash"} {
		if err := sys.SetNodeExtData(t.Context(), badKey, "v"); err == nil {
			t.Errorf("SetNodeExtData(%q) should fail", badKey)
		}
		if _, _, err := sys.LookupNodeExtData(t.Context(), badKey); err == nil {
			t.Errorf("LookupNodeExtData(%q) should fail", badKey)
		}
	}
	p := &providerEtcd{config: newConfig("mygame", "1", nil)}
	ev := p.parseNodeExtEvent(NodePut, "/mygame/member_ext/zone/sub/42", "east")
	if ev.SubKey != "zone/sub" || ev.NodeID != 42 || ev.Value != "east" {
		t.Fatalf("parseNodeExtEvent got %+v", ev)
	}
}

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
	server.clusterProvider = lost
	if acquired, err := server.registerClusterActor(retryRef); err != nil || !acquired || lost.attempts != 2 {
		server.clusterProvider = a
		t.Fatalf("acquired=%v, attempts=%d, err=%v", acquired, lost.attempts, err)
	}
	if err := server.unregisterClusterActor(retryRef); err != nil {
		server.clusterProvider = a
		t.Fatal(err)
	}
	server.clusterProvider = a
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
	if err := server.SetNodeExtData(t.Context(), "probe/nested", "nested"); err != nil {
		t.Fatal(err)
	}
	if err := server.SetNodeExtData(t.Context(), "probe_count", "sibling"); err != nil {
		t.Fatal(err)
	}
	if err := server.SetNodeExtData(t.Context(), "probe", ""); err != nil {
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
	if err := server.RemoveNodeExtData(t.Context(), "probe"); err != nil {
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

func TestExpiredLeaseCannotRemoveReplacementData(t *testing.T) {
	endpoint := os.Getenv("GRAIN_TEST_ETCD")
	if endpoint == "" {
		t.Skip("set GRAIN_TEST_ETCD to run integration test")
	}
	c, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := newConfig(fmt.Sprintf("ownership-%d", time.Now().UnixNano()), "1", nil)
	cfg.state.NodeId = 1
	newOwner := func() *providerEtcd {
		lease, err := c.Grant(ctx, 30)
		if err != nil {
			t.Fatal(err)
		}
		return &providerEtcd{client: c, config: cfg, leaseId: lease.ID}
	}
	event := cfg.getEventStreamWatchPath() + "test.Event/1"
	write := func(p *providerEtcd, v string) {
		if err := p.registerEventStream(ctx, event, v); err != nil {
			t.Fatal(err)
		}
		if err := p.setNodeExtData(ctx, "k", v); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(p *providerEtcd) {
		if err := p.unregisterEventStream(ctx, event); err != nil {
			t.Fatal(err)
		}
		if err := p.removeNodeExtData(ctx, "k"); err != nil {
			t.Fatal(err)
		}
	}
	old := newOwner()
	write(old, "old")
	if _, err := c.Revoke(ctx, old.leaseId); err != nil {
		t.Fatal(err)
	}
	current := newOwner()
	defer c.Revoke(ctx, current.leaseId)
	write(current, "new")
	remove(old)
	keys := []string{event, cfg.getMemberExtDataPath("k", 1)}
	for _, k := range keys {
		r, err := c.Get(ctx, k)
		if err != nil || len(r.Kvs) != 1 || string(r.Kvs[0].Value) != "new" {
			t.Errorf("replacement data lost at %s: %v", k, err)
		}
	}
	remove(current)
	for _, k := range keys {
		r, err := c.Get(ctx, k)
		if err != nil || r.Count != 0 {
			t.Errorf("owner cleanup failed at %s: %v", k, err)
		}
	}
}

func TestClusterRegisterUncertainTimeoutCleansOrphanLock(t *testing.T) {
	var removes atomic.Int32
	prov := &callbackTxnProvider{
		onSet: func(string, string) (bool, error) {
			return false, errors.New("rpc timeout after etcd commit")
		},
		onRemove: func(string, string) (bool, error) {
			removes.Add(1)
			return true, nil
		},
	}
	sys := newClusterLockSystem("10.0.0.1:5000", prov)
	sys.config.clusterRegisterAttempts = 1
	ref, err := sys.ClusterRef("player", "orphan")
	if err != nil {
		t.Fatal(err)
	}
	if acquired, err := sys.registerClusterActor(ref); acquired || err == nil {
		t.Fatalf("acquired=%v err=%v, want failure", acquired, err)
	}
	if got := removes.Load(); got != 1 {
		t.Fatalf("removeTxn calls = %d, want 1 to clean uncertain orphan lock", got)
	}
}

func TestEventStreamDeduplicatesRestartedStaticAddress(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	prov := &eventStreamProvider{}
	sys.clusterProvider = prov

	es := newEventStream(2, prov, sys.config.getEventStreamWatchPath(), t.Context())
	esRef, err := sys.SpawnNamed(func() Actor { return es }, eventStreamWatchName, withBuiltinKind(defaultSystemKind))
	if err != nil {
		t.Fatal(err)
	}
	defer sys.stopActors()

	eventName := string(proto.MessageName(&message.Subscribe{}))
	// Stale lease from old nodeId=1 pointing to THIS node's static address must be ignored.
	staleSelfKey := sys.config.getEventStreamWatchPath() + eventName + "/1"
	if err := es.parseWatchEventStream(watchPut, staleSelfKey, []byte(esRef.ID())); err != nil {
		t.Fatal(err)
	}
	if got := len(es.getRemoteActorsByEvent(&message.Subscribe{})); got != 0 {
		t.Fatalf("stale self address leaked into remote snapshot: got %d, want 0", got)
	}

	// Peer restarted on same static address: old nodeId=10 and new nodeId=11 must deduplicate to 1 ref.
	peerRef := newDirectActorRef(defaultSystemKind, eventStreamWatchName, "10.0.0.9:9000", sys)
	if err := es.parseWatchEventStream(watchPut, sys.config.getEventStreamWatchPath()+eventName+"/10", []byte(peerRef.ID())); err != nil {
		t.Fatal(err)
	}
	if err := es.parseWatchEventStream(watchPut, sys.config.getEventStreamWatchPath()+eventName+"/11", []byte(peerRef.ID())); err != nil {
		t.Fatal(err)
	}
	if got := len(es.getRemoteActorsByEvent(&message.Subscribe{})); got != 1 {
		t.Fatalf("duplicate peer static address produced %d remote refs, want 1", got)
	}
}

func TestApplyMemberRejectsNestedInvalidPrefix(t *testing.T) {
	p := &providerEtcd{config: newConfig("mygame", "0.0.1", nil), logger: discardLogger(), nodeMap: make(map[uint64]nodeState)}
	validBody := []byte(`{"NodeId":2,"Address":"10.0.0.2:5000"}`)
	p.applyMemberLocked(mvccpb.PUT, "/mygame/member/1/2", validBody)
	p.applyMemberLocked(mvccpb.PUT, "/other/member/2", validBody)
	if len(p.nodeMap) != 0 {
		t.Fatalf("invalid member keys populated nodeMap: %+v", p.nodeMap)
	}
	p.applyMemberLocked(mvccpb.PUT, "/mygame/member/2", validBody)
	if _, ok := p.nodeMap[2]; !ok {
		t.Fatal("valid member key was not stored")
	}
}

func TestWithGRPCAdvertiseAddrAndParseCacheRejectAtInKindOrHost(t *testing.T) {
	for _, bad := range []string{"user@10.0.0.1:9000", "a/b:9000"} {
		if _, err := NewSystem("c", WithEtcdEndpoints("127.0.0.1:2379"), WithGRPCAdvertiseAddr(bad)); err == nil {
			t.Fatalf("WithGRPCAdvertiseAddr(%q) should fail", bad)
		}
	}
	for _, aid := range []string{"cluster/a@b/name", "direct/a@b/name@10.0.0.1:1", "cl@ster/player/1"} {
		if typ, _, _, _ := parseCache(aid); typ != "" {
			t.Fatalf("parseCache(%q) unexpectedly succeeded with typ=%q", aid, typ)
		}
	}
}
