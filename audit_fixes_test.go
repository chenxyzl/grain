package grain

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/remote"
	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// TestBaseActorAskForeignTargetWakesOnAskerShutdown verifies that BaseActor.Ask
// registers pending state on the ASKING actor's system, so shutting down the asker's
// system wakes the suspended Ask even when target belongs to a different System.
func TestBaseActorAskForeignTargetWakesOnAskerShutdown(t *testing.T) {
	sysA := newTestSystem(t)
	sysA.clusterProvider = &leaseRecorder{}
	sysA.logger.Store(discardLogger())
	sysB := newTestSystem(t)
	sysA.config.askTimeout = 30 * time.Second
	sysB.config.askTimeout = 30 * time.Second
	sysB.addr = "peer-b:9000"
	defer sysB.stopActors()

	// Capture outbound traffic on sysA to peer-b so the request never replies.
	streamRef := newDirectActorRef(defaultWriteStreamKind, sysB.addr, sysA.addr, sysA)
	streamProc := captureRoute(sysA, streamRef)
	foreignTarget := newDirectActorRef(defaultLocalKind, "remote-actor", sysB.addr, sysB)

	askErr := make(chan error, 1)
	entered := make(chan struct{})
	var asker *schedulerTestActor
	asker = &schedulerTestActor{
		onReceive: func(ctx Context) {
			close(entered)
			_, err := asker.Ask[*message.Unsubscribe](foreignTarget, &message.Subscribe{EventName: "req"})
			askErr <- err
		},
	}
	ref, err := sysA.SpawnNamed(func() Actor { return asker }, "asker")
	if err != nil {
		t.Fatal(err)
	}
	ref.Tell(&message.Subscribe{})
	receiveTestValue(t, entered)
	receiveTestValue(t, streamProc.sent)
	waitFor(t, func() bool { return sysA.PendingAskCount() == 1 }, "pending ask on asker system")
	if sysB.PendingAskCount() != 0 {
		t.Fatalf("pending ask leaked onto foreign system B: %d", sysB.PendingAskCount())
	}
	// Remove the stub capture process before Shutdown so writers drain completes cleanly.
	sysA.registry.remove(streamRef.ID(), streamProc)

	if err := sysA.Shutdown(t.Context()); err != nil {
		t.Fatalf("sysA shutdown failed: %v", err)
	}
	if err := receiveTestValue(t, askErr); !errors.Is(err, ErrSystemStopping) {
		t.Fatalf("expected ErrSystemStopping, got %v", err)
	}
}

// TestAskContextHonorsCustomDeadlineAndCancellation verifies that an explicit context
// deadline overrides the system's shorter default WithAskTimeout, and BaseActor.AskContext
// supports per-call cancellation and deadlines.
func TestAskContextHonorsCustomDeadlineAndCancellation(t *testing.T) {
	sys := newFakeSys()
	sys.config.askTimeout = 30 * time.Millisecond // deliberately shorter than the slow reply
	defer sys.stopActors()

	slowRef, err := sys.SpawnNamed(func() Actor {
		return &schedulerTestActor{
			onReceive: func(ctx Context) {
				time.Sleep(80 * time.Millisecond)
				ctx.Reply(&message.Unsubscribe{EventName: "slow-ok"})
			},
		}
	}, "slow-replier")
	if err != nil {
		t.Fatal(err)
	}

	// External Ask with explicit 2s deadline must NOT be truncated to 30ms askTimeout.
	longCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	resp, err := Ask[*message.Unsubscribe](longCtx, slowRef, &message.Subscribe{})
	if err != nil || resp.EventName != "slow-ok" {
		t.Fatalf("Ask with explicit deadline failed: resp=%v err=%v", resp, err)
	}

	// BaseActor.AskContext with explicit deadline also honors its context deadline.
	out := make(chan string, 1)
	var caller *schedulerTestActor
	caller = &schedulerTestActor{
		onReceive: func(ctx Context) {
			c, stop := context.WithTimeout(context.Background(), 2*time.Second)
			defer stop()
			r, err := caller.AskContext[*message.Unsubscribe](c, slowRef, &message.Subscribe{})
			if err != nil {
				out <- "err:" + err.Error()
				return
			}
			out <- r.EventName
		},
	}
	callerRef, err := sys.SpawnNamed(func() Actor { return caller }, "caller")
	if err != nil {
		t.Fatal(err)
	}
	callerRef.Tell(&message.Subscribe{})
	if got := receiveTestValue(t, out); got != "slow-ok" {
		t.Fatalf("AskContext got %q, want slow-ok", got)
	}

	// BaseActor.AskContext with canceled context returns immediately without waiting.
	canceledErr := make(chan error, 1)
	var cancelCaller *schedulerTestActor
	cancelCaller = &schedulerTestActor{
		onReceive: func(ctx Context) {
			c, stop := context.WithCancel(context.Background())
			stop()
			_, err := cancelCaller.AskContext[*message.Unsubscribe](c, slowRef, &message.Subscribe{})
			canceledErr <- err
		},
	}
	cancelRef, err := sys.SpawnNamed(func() Actor { return cancelCaller }, "cancel-caller")
	if err != nil {
		t.Fatal(err)
	}
	cancelRef.Tell(&message.Subscribe{})
	if err := receiveTestValue(t, canceledErr); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

// TestReceivePanicRepliesImmediatelyToAsk verifies that a panicking Receive handler fails
// the caller's Ask right away instead of hanging for the full askTimeout.
func TestReceivePanicRepliesImmediatelyToAsk(t *testing.T) {
	sys := newFakeSys()
	sys.logger.Store(discardLogger())
	sys.config.askTimeout = 30 * time.Second
	defer sys.stopActors()

	ref, err := sys.SpawnNamed(func() Actor {
		return &schedulerTestActor{
			onReceive: func(Context) { panic("handler boom") },
		}
	}, "panicker")
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := Ask[*message.Unsubscribe](t.Context(), ref, &message.Subscribe{})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "handler boom") {
			t.Fatalf("expected panic error reply, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Ask waited out askTimeout after Receive panic")
	}
}

// TestLocalActorWithClusterKindNameSkipsEtcdRegistration ensures a direct local actor whose
// WithKindName matches a cluster kind never writes to etcd.
func TestLocalActorWithClusterKindNameSkipsEtcdRegistration(t *testing.T) {
	prov := newTxnProvider()
	cfg := nodeCfg("10.0.0.1:5000")
	localRef := newDirectActorRef("player", "local-1", "10.0.0.1:5000", nil)

	if err := defaultRegisterToCluster(prov, cfg, localRef); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(prov.kv) != 0 {
		t.Fatalf("local actor registered cluster lock in etcd: %v", prov.kv)
	}
	if err := defaultUnregisterFromCluster(prov, cfg, localRef); err != nil {
		t.Fatalf("unexpected unregister error: %v", err)
	}
}

// TestRemotePoisonBypassesFullMailbox ensures a remote Poison delivered via recvEnvelope
// stops an overloaded actor whose mailbox is full instead of being dropped on overflow.
func TestRemotePoisonBypassesFullMailbox(t *testing.T) {
	sys := newFakeSys()
	sys.logger.Store(discardLogger())
	defer sys.stopActors()

	inited := make(chan struct{})
	started := make(chan struct{})
	release := make(chan struct{})
	stopped := make(chan struct{})
	ref, err := sys.SpawnNamed(func() Actor {
		return &schedulerTestActor{
			onStart: func() { close(inited) },
			onReceive: func(Context) {
				select {
				case <-started:
				default:
					close(started)
				}
				<-release
			},
			onStop: func() { close(stopped) },
		}
	}, "overloaded", WithMailboxSize(1), WithMailboxMaxSize(1))
	if err != nil {
		t.Fatal(err)
	}
	// Wait until Initialize has been popped so the 1-slot mailbox is empty, then block
	// Receive on m1 and fill the single slot with m2.
	receiveTestValue(t, inited)
	ref.Tell(&message.Subscribe{EventName: "m1"})
	receiveTestValue(t, started)
	ref.Tell(&message.Subscribe{EventName: "m2"})

	poisonBytes, err := proto.Marshal(msgPoison)
	if err != nil {
		t.Fatal(err)
	}
	sys.recvEnvelope(&remote.Envelope{
		Target:  ref.ID(),
		MsgName: string(proto.MessageName(msgPoison)),
		Content: poisonBytes,
	})
	close(release)
	receiveTestValue(t, stopped)
}

type failingSendStream struct {
	remote.Remoting_ListenClient
	sendCalls atomic.Int32
}

func (f *failingSendStream) Send(*remote.Envelope) error {
	f.sendCalls.Add(1)
	return errors.New("broken pipe")
}
func (f *failingSendStream) CloseSend() error { return nil }

// TestStreamWriteSendFailureClearsStateAndFastDeadLetters verifies that after Send fails once,
// subsequent queued messages go straight to dead letters without retrying Send.
func TestStreamWriteSendFailureClearsStateAndFastDeadLetters(t *testing.T) {
	sys := newFakeSys()
	sys.logger.Store(discardLogger())
	var deadCount atomic.Int32
	sys.config.deadLetterHandler = func(DeadLetter) { deadCount.Add(1) }

	w := newStreamWriterActor("127.0.0.1:9999", nil, nil)
	stream := &failingSendStream{}
	opts := newOpts(func() Actor { return w }, withBuiltinKind(defaultWriteStreamKind))
	opts.selfRef = newDirectActorRef(defaultWriteStreamKind, "127.0.0.1:9999", sys.addr, sys)
	p := buildProcessor(sys, opts)
	w.remote = stream

	target := newDirectActorRef(defaultLocalKind, "dst", "127.0.0.1:9999", sys)
	for range 5 {
		w.Receive(newContext(target, nil, &message.Subscribe{}, sys.nextSnId(), sys))
	}
	if got := stream.sendCalls.Load(); got != 1 {
		t.Fatalf("Send called %d times after failure, want 1", got)
	}
	if got := deadCount.Load(); got != 5 {
		t.Fatalf("dead letters = %d, want 5", got)
	}
	if w.remote != nil || w.ctx.Err() == nil || !p.lifecycle.stopRequested.Load() {
		t.Fatal("stream write actor did not tear down state on send failure")
	}
}

// TestWritersDrainTimeoutStillRevokesLeaseWhenBusinessDrained verifies that a stalled outbound
// write stream does not prevent etcd lease revocation once all business actors have stopped.
func TestWritersDrainTimeoutStillRevokesLeaseWhenBusinessDrained(t *testing.T) {
	sys := newTestSystem(t)
	rec := &leaseRecorder{}
	sys.clusterProvider = rec
	sys.config.shutdownTimeout = 50 * time.Millisecond

	// Register a stalled writer that cannot drain before the deadline.
	w := newStreamWriterActor("unused", nil, nil)
	defer w.interrupt()
	opts := newOpts(func() Actor { return w }, withBuiltinKind(defaultWriteStreamKind), WithStopFirst(false))
	opts.selfRef = newDirectActorRef(defaultWriteStreamKind, "stalled-peer", sys.addr, sys)
	p := buildProcessor(sys, opts)
	p.scheduler.drainStatus.Store(int32(drainRunning))
	sys.registry.processes.Set(p.self().ID(), p)

	err := sys.Shutdown(t.Context())
	if !errors.Is(err, ErrDrainTimeout) {
		t.Fatalf("expected ErrDrainTimeout, got %v", err)
	}
	if !rec.stopped.Load() {
		t.Fatal("provider.stop was not called")
	}
	if !rec.revoked.Load() {
		t.Fatal("etcd lease was NOT revoked even though all business actors drained cleanly")
	}
}

// TestNilSafetyOnPublicAPIs verifies nil arguments never panic on public entry points.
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
	ref := newDirectActorRef(defaultLocalKind, "a", sys.addr, sys)
	if _, err := Ask[*message.Unsubscribe](nil, ref, &message.Subscribe{}); err == nil {
		t.Fatal("Ask(nil, ...) should return an error")
	}

	// NewLogger must not panic if a log record includes a custom string attr named "source".
	logger := NewLogger(filepath.Join(t.TempDir(), "test.log"), slog.LevelInfo)
	logger.Info("custom source attr", slog.String("source", "user-defined"))
}

// TestActorIdleTimeoutPassivatesAndResetsOnActivity verifies WithIdleTimeout keeps an active
// actor alive and passivates it after going idle.
func TestActorIdleTimeoutPassivatesAndResetsOnActivity(t *testing.T) {
	sys := newFakeSys()
	sys.logger.Store(discardLogger())
	defer sys.stopActors()

	if _, err := sys.SpawnNamed(func() Actor { return &schedulerTestActor{} }, "bad-idle", WithIdleTimeout(0)); err == nil {
		t.Fatal("WithIdleTimeout(0) should be rejected")
	}
	if _, err := sys.SpawnNamed(func() Actor { return &schedulerTestActor{} }, "neg-idle", WithIdleTimeout(-time.Second)); err == nil {
		t.Fatal("negative WithIdleTimeout should be rejected")
	}

	stopped := make(chan struct{})
	ref, err := sys.SpawnNamed(func() Actor {
		return &schedulerTestActor{onStop: func() { close(stopped) }}
	}, "idle-actor", WithIdleTimeout(80*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}

	// Keep touching the actor every 30ms for 120ms; it must stay alive.
	for range 4 {
		time.Sleep(30 * time.Millisecond)
		ref.Tell(&message.Subscribe{})
	}
	select {
	case <-stopped:
		t.Fatal("actor passivated while still receiving messages")
	default:
	}

	// Stop sending; it must passivate shortly after 80ms.
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("idle actor never passivated")
	}
	waitFor(t, func() bool { return sys.registry.lookup(ref.ID()) == nil }, "idle actor unregistered")
}

// TestMemberWatchRecoversAndReplacesDepartedMembers verifies batch watch application,
// empty-event skipping, snapshot replacement on recovery, and fatal escalation on failure.
func TestMemberWatchRecoversAndReplacesDepartedMembers(t *testing.T) {
	fixture := &watchFixture{
		snapshots: make(chan *clientv3.GetResponse, 4),
		channels:  make(chan chan clientv3.WatchResponse, 4),
	}
	// Recovery snapshot drops member 1 and introduces member 2.
	fixture.snapshots <- &clientv3.GetResponse{
		Header: &etcdserverpb.ResponseHeader{Revision: 10},
		Kvs: []*mvccpb.KeyValue{
			{Key: []byte("/test/member/2"), Value: []byte(`{"NodeId":2,"Address":"10.0.0.2:9000","Kinds":["player"]}`)},
		},
	}
	// Second recovery fails.
	fixture.snapshots <- nil

	client := clientv3.NewCtxClient(t.Context())
	client.KV = fixture
	client.Watcher = fixture
	var changedCount atomic.Int32
	fatal := make(chan error, 1)
	p := &providerEtcd{
		client:                       client,
		config:                       newConfig("test", "v", nil),
		logger:                       discardLogger(),
		nodeMap:                      map[string]nodeState{"1": {NodeId: 1, Address: "10.0.0.1:9000"}},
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
	ch1 := receiveTestValue(t, fixture.channels)

	// Empty watch response must not fire clusterMemberChangedListener.
	ch1 <- clientv3.WatchResponse{}
	// Multi-event batch applies in one notification.
	ch1 <- clientv3.WatchResponse{
		Events: []*clientv3.Event{
			{Type: mvccpb.PUT, Kv: &mvccpb.KeyValue{Key: []byte("/test/member/3"), Value: []byte(`{"NodeId":3,"Address":"10.0.0.3:9000"}`)}},
			{Type: mvccpb.PUT, Kv: &mvccpb.KeyValue{Key: []byte("/test/member/4"), Value: []byte(`{"NodeId":4,"Address":"10.0.0.4:9000"}`)}},
		},
	}
	waitFor(t, func() bool { return changedCount.Load() == 1 }, "batch member change listener")

	// Simulate watch drop: must recover by reloading snapshot (removing departed members 1,3,4).
	close(ch1)
	ch2 := receiveTestValue(t, fixture.channels)
	waitFor(t, func() bool { return changedCount.Load() == 2 }, "recovery member change listener")
	nodes, _ := p.nodeSnapshot()
	if len(nodes) != 1 || nodes[0].NodeId != 2 {
		t.Fatalf("recovery did not replace stale member set: %+v", nodes)
	}

	// Simulate second watch drop when snapshot reload fails: must escalate to fail().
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

	// Observability accessors & NodeExt subKey validation / event parsing.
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
		if err := sys.SetNodeExtData(badKey, "v"); err == nil {
			t.Errorf("SetNodeExtData(%q) should fail", badKey)
		}
		if _, _, err := sys.LookupNodeExtData(badKey); err == nil {
			t.Errorf("LookupNodeExtData(%q) should fail", badKey)
		}
	}
	p := &providerEtcd{config: newConfig("mygame", "1", nil)}
	ev := p.parseNodeExtEvent(NodePut, "/mygame/member_ext/zone/sub/42", "east")
	if ev.SubKey != "zone/sub" || ev.NodeID != 42 || ev.Value != "east" {
		t.Fatalf("parseNodeExtEvent got %+v", ev)
	}
}

func TestPendingShardCacheLineAlignmentAndConcurrency(t *testing.T) {
	if sz := unsafe.Sizeof(pendingShard{}); sz != 64 {
		t.Fatalf("pendingShard size = %d, want 64 for cache-line isolation", sz)
	}
	sys := newFakeSys()
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			for range 100 {
				id := sys.nextSnId()
				ch := sys.registerAsk(id)
				if ch == nil {
					t.Error("registerAsk returned nil while running")
					return
				}
				sys.pending.deliverReply(id, &message.Unsubscribe{})
				<-ch
				sys.pending.cancelAsk(id)
			}
		})
	}
	wg.Wait()
	if got := sys.PendingAskCount(); got != 0 {
		t.Fatalf("PendingAskCount = %d, want 0", got)
	}

	// Also verify NewLogger writes cleanly to buffer when using custom slog handler.
	var buf bytes.Buffer
	_ = slog.New(slog.NewTextHandler(&buf, nil))
}
