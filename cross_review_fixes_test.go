package grain

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/remote"
	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/proto"
)

// TestClusterRegisterRetryAbortsImmediatelyOnShutdown verifies Claude P1-1:
// shutting down while a cluster actor is sleeping between setTxn retries wakes it
// immediately via stoppingChan (not Done), finishes drain cleanly, and revokes the lease.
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
	sys.config.clusterRegisterAttempts = 5
	sys.config.clusterRegisterBackoff = 10 * time.Second
	sys.config.shutdownTimeout = 500 * time.Millisecond

	ref := newClusterActorRef("player", "retry-abort", sys)
	opts := newOpts(func() Actor { return &schedulerTestActor{} }, withOptsClusterSelf(ref))
	p := buildProcessor(sys, opts)
	sys.registry.register(p.self().ID(), p)
	p.init()

	// Wait until attempt 1 has lost and the actor is sleeping in the 10-second backoff.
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

// TestSubscribeThenPublishGlobalDeliversLocallyEvenWhilePutBlocked verifies Claude P1-2 / Codex C1 / Claude P2-2:
// Subscribe followed immediately by PublishGlobal delivers locally without waiting for async etcd Put,
// Watch echo does not cause duplicate delivery, and Unsubscribe stops further local delivery.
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
	es := newEventStream(1, prov, sys.config.getEventStreamWatchPath())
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

	// Must receive #101 locally EVEN WHILE etcd Put is still blocked!
	if code := receiveTestValue(t, got); code != 101 {
		t.Fatalf("got code %d, want 101", code)
	}
	receiveTestValue(t, prov.putEntered)
	close(prov.releasePut)

	eventPath := es.getEventNamePath(string(proto.MessageName(&message.ErrCode{})))
	waitFor(t, func() bool { return prov.has(eventPath) }, "async Put completion")

	// Simulate etcd Watch echoing back our own node's registration; PublishGlobal must STILL
	// deliver exactly once locally (never duplicated by eventStreamMaps[x.nodeId]).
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

	// After Unsubscribe, PublishGlobal must no longer reach subRef.
	sys.Unsubscribe(subRef, &message.ErrCode{})
	waitFor(t, func() bool { return !prov.has(eventPath) }, "async Delete completion")
	sys.PublishGlobal(&message.ErrCode{Code: 103})
	select {
	case late := <-got:
		t.Fatalf("received event %d after Unsubscribe", late)
	case <-time.After(80 * time.Millisecond):
	}
}

// TestEventStreamStopCancelsBlockedRPCWithoutManualUnblock verifies Claude P1-3 / Codex C2:
// stopping eventStream cancels both in-flight Put and in-flight Delete via ctx propagation,
// exiting cleanly within shutdownTimeout without manual unblock or further retries.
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
			es := newEventStream(1, prov, sys.config.getEventStreamWatchPath())
			es.retryInterval = 20 * time.Millisecond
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

			// Shut down WITHOUT manually unblocking prov: ctx cancellation must abort the RPC.
			if err := sys.Shutdown(t.Context()); err != nil {
				t.Fatalf("Shutdown failed while %s was in flight: %v", tc.name, err)
			}
			if got := prov.calls.Load(); got != 1 {
				t.Fatalf("unexpected retries after shutdown: got %d calls, want 1", got)
			}
		})
	}
}

// TestIdleTimeoutRefreshesBeforeIdleAndSurvivesSuspendedAsk verifies Codex C3 / R2 & Claude R-5:
//  1. A slow handler exceeding idleTimeout refreshes lastActive BEFORE publishing drainIdle,
//     so elapsed time from handler completion to PreStop is at least idleTimeout.
//  2. A reentrant Ask suspended across idleTimeout (controlled deterministically via channels)
//     never runs PreStop before the Ask finishes and waits at least idleTimeout post-completion.
//  3. Messages admitted before shutdown/passivation complete before PreStop executes.
func TestIdleTimeoutRefreshesBeforeIdleAndSurvivesSuspendedAsk(t *testing.T) {
	t.Run("slow handler refreshes activity before parking", func(t *testing.T) {
		sys := newFakeSys()
		sys.logger.Store(discardLogger())
		defer sys.stopActors()

		const idle = 80 * time.Millisecond
		doneAtCh := make(chan time.Time, 1)
		stoppedAtCh := make(chan time.Time, 1)
		ref, err := sys.SpawnNamed(func() Actor {
			return &schedulerTestActor{
				onReceive: func(Context) {
					time.Sleep(idle + 30*time.Millisecond)
					doneAtCh <- time.Now()
				},
				onStop: func() { stoppedAtCh <- time.Now() },
			}
		}, "slow-handler", WithIdleTimeout(idle))
		if err != nil {
			t.Fatal(err)
		}
		proc := sys.registry.lookup(ref.ID()).(*processorMailBox)
		waitFor(t, func() bool { return proc.idleArmed.Load() }, "idle timer armed after Initialize")

		ref.Tell(&message.Subscribe{})
		doneAt := receiveTestValue(t, doneAtCh)
		stoppedAt := receiveTestValue(t, stoppedAtCh)

		if elapsed := stoppedAt.Sub(doneAt); elapsed < idle {
			t.Fatalf("actor passivated too early: elapsed %v < idleTimeout %v", elapsed, idle)
		}
	})

	t.Run("suspended reentrant Ask does not passivate early", func(t *testing.T) {
		sys := newFakeSys()
		sys.logger.Store(discardLogger())
		defer sys.stopActors()

		const idle = 70 * time.Millisecond
		peerEntered := make(chan struct{})
		releasePeer := make(chan struct{})
		slowPeer, err := sys.SpawnNamed(func() Actor {
			return &schedulerTestActor{
				onReceive: func(ctx Context) {
					close(peerEntered)
					<-releasePeer
					ctx.Reply(&message.Unsubscribe{EventName: "done"})
				},
			}
		}, "slow-peer")
		if err != nil {
			t.Fatal(err)
		}

		askDoneAtCh := make(chan time.Time, 1)
		askErrCh := make(chan error, 1)
		stoppedAtCh := make(chan time.Time, 1)
		var a *schedulerTestActor
		a = &schedulerTestActor{
			onReceive: func(ctx Context) {
				_, err := a.Ask[*message.Unsubscribe](slowPeer, &message.Subscribe{})
				askErrCh <- err
				askDoneAtCh <- time.Now()
			},
			onStop: func() { stoppedAtCh <- time.Now() },
		}
		ref, err := sys.SpawnNamed(func() Actor { return a }, "ask-idle", WithIdleTimeout(idle))
		if err != nil {
			t.Fatal(err)
		}
		proc := sys.registry.lookup(ref.ID()).(*processorMailBox)
		waitFor(t, func() bool { return proc.idleArmed.Load() }, "idle timer armed before Ask")

		ref.Tell(&message.Subscribe{})
		receiveTestValue(t, peerEntered)
		// Hold the Ask suspended past idleTimeout to verify passivation does not run early.
		time.Sleep(idle + 40*time.Millisecond)
		select {
		case <-stoppedAtCh:
			t.Fatal("PreStop ran while reentrant Ask was still suspended")
		default:
		}
		close(releasePeer)

		if err := receiveTestValue(t, askErrCh); err != nil {
			t.Fatalf("suspended Ask failed: %v", err)
		}
		askDoneAt := receiveTestValue(t, askDoneAtCh)
		stoppedAt := receiveTestValue(t, stoppedAtCh)

		if elapsed := stoppedAt.Sub(askDoneAt); elapsed < idle {
			t.Fatalf("actor passivated too early after Ask resumed: elapsed %v < idleTimeout %v", elapsed, idle)
		}
	})

	t.Run("admitted message runs before PreStop on passivation", func(t *testing.T) {
		sys := newFakeSys()
		sys.logger.Store(discardLogger())
		defer sys.stopActors()

		var processed atomic.Int32
		var seenAtStop atomic.Int32
		stopped := make(chan struct{})
		ref, err := sys.SpawnNamed(func() Actor {
			return &schedulerTestActor{
				onReceive: func(Context) { processed.Add(1) },
				onStop: func() {
					seenAtStop.Store(processed.Load())
					close(stopped)
				},
			}
		}, "drain-before-idle-stop", WithIdleTimeout(50*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		for range 5 {
			ref.Tell(&message.Subscribe{})
		}
		receiveTestValue(t, stopped)
		if got := seenAtStop.Load(); got != 5 {
			t.Fatalf("PreStop observed %d processed messages, want 5", got)
		}
	})
}

// TestAdvertiseAddrPortValidationTable verifies Codex C4 across IPv4, IPv6, DNS, and invalid ports.
func TestAdvertiseAddrPortValidationTable(t *testing.T) {
	valid := []string{
		"127.0.0.1:9000",
		"203.0.113.10:0",
		"203.0.113.10:65535",
		"[::1]:9000",
		"[2001:db8::1]:0",
		"node-1.cluster.local:8080",
	}
	for _, addr := range valid {
		if _, err := buildConfig("c", WithGRPCAdvertiseAddr(addr)); err != nil {
			t.Errorf("WithGRPCAdvertiseAddr(%q) failed unexpectedly: %v", addr, err)
		}
	}

	invalid := []string{
		"",
		"no-port",
		"0.0.0.0:9000",
		"[::]:9000",
		":9000",
		"127.0.0.1:",
		"127.0.0.1:abc",
		"127.0.0.1:-1",
		"127.0.0.1:+80",
		"127.0.0.1:65536",
		"127.0.0.1:99999",
		"[2001:db8::1]:abc",
	}
	for _, addr := range invalid {
		if _, err := buildConfig("c", WithGRPCAdvertiseAddr(addr)); err == nil {
			t.Errorf("WithGRPCAdvertiseAddr(%q) accepted invalid address", addr)
		}
	}
}

// TestRegisterRetryPropagatesUpdatedMemberRevision verifies Claude P2-6:
// when register() loses an ID race and reloads members, it returns the new snapshot revision.
type losingThenWinningKV struct {
	clientv3.KV
	txnCalls int
}

type fakeRegisterTxn struct {
	kv  *losingThenWinningKV
	ctx context.Context
}

func (f fakeRegisterTxn) If(...clientv3.Cmp) clientv3.Txn  { return f }
func (f fakeRegisterTxn) Then(...clientv3.Op) clientv3.Txn { return f }
func (f fakeRegisterTxn) Else(...clientv3.Op) clientv3.Txn { return f }
func (f fakeRegisterTxn) Commit() (*clientv3.TxnResponse, error) {
	f.kv.txnCalls++
	if f.kv.txnCalls == 1 {
		return &clientv3.TxnResponse{
			Succeeded: false,
			Responses: []*etcdserverpb.ResponseOp{
				{Response: &etcdserverpb.ResponseOp_ResponseRange{ResponseRange: &etcdserverpb.RangeResponse{}}},
			},
		}, nil
	}
	return &clientv3.TxnResponse{Succeeded: true}, nil
}

func (k *losingThenWinningKV) Txn(ctx context.Context) clientv3.Txn {
	return fakeRegisterTxn{kv: k, ctx: ctx}
}
func (k *losingThenWinningKV) Get(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	return &clientv3.GetResponse{
		Header: &etcdserverpb.ResponseHeader{Revision: 42},
		Kvs: []*mvccpb.KeyValue{
			{Key: []byte("/test/member/1"), Value: []byte(`{"NodeId":1,"Address":"10.0.0.1:9000"}`)},
		},
	}, nil
}

func TestRegisterRetryPropagatesUpdatedMemberRevision(t *testing.T) {
	client := clientv3.NewCtxClient(t.Context())
	client.KV = &losingThenWinningKV{}
	p := &providerEtcd{
		client:  client,
		leaseId: 99,
		config:  newConfig("test", "v", nil),
		logger:  discardLogger(),
		nodeMap: map[string]nodeState{},
	}
	rev, err := p.register(t.Context(), "10.0.0.2:9000", 10)
	if err != nil {
		t.Fatalf("register failed: %v", err)
	}
	if rev != 42 {
		t.Fatalf("register returned stale revision %d, want 42", rev)
	}
}

// TestDrainInboundRejectionClosedWriteStreamNoSecondDeadLetter verifies Claude P2-3:
// during teardown, if the return write stream exists in registry but its mailbox is already
// closed, recvEnvelope emits only ONE dead letter (for the rejected request, not the ErrCode).
func TestDrainInboundRejectionClosedWriteStreamNoSecondDeadLetter(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	target := newDirectActorRef(defaultLocalKind, "target", sys.addr, sys)
	sender := newReplyRef(99, "peer:1234", sys)

	// Register a real write-stream mailbox and close its admission.
	streamRef := sys.routing.resolve(sys, sender).stream
	opts := newOpts(func() Actor { return newStreamWriterActor("peer:1234", nil, nil) }, withBuiltinKind(defaultWriteStreamKind))
	opts.selfRef = streamRef
	streamProc := buildProcessor(sys, opts)
	streamProc.closeAdmission()
	sys.registry.processes.Set(streamRef.ID(), streamProc)

	var deadCount atomic.Int32
	sys.config.deadLetterHandler = func(DeadLetter) { deadCount.Add(1) }
	sys.lifecycle.setPhase(systemDraining)
	sys.registry.closeRegistration()

	sys.recvEnvelope(&remote.Envelope{
		Target:  target.ID(),
		Sender:  sender.ID(),
		MsgName: string(proto.MessageName(&message.Subscribe{})),
	})
	if got := deadCount.Load(); got != 1 {
		t.Fatalf("dead letters = %d, want 1 (closed return stream must not emit a second dead letter)", got)
	}
}

// TestExternalAskDeadlineMatrix verifies Codex C5 across all 4 context deadline/cancel modes
// and checks that pending entries are always cleaned up.
func TestExternalAskDeadlineMatrix(t *testing.T) {
	sys := newFakeSys()
	sys.logger.Store(discardLogger())
	sys.config.askTimeout = 60 * time.Millisecond
	defer sys.stopActors()

	neverReply, err := sys.SpawnNamed(func() Actor { return &schedulerTestActor{} }, "silent")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("no deadline uses askTimeout and returns ErrAskTimeout", func(t *testing.T) {
		_, err := Ask[*message.Unsubscribe](context.Background(), neverReply, &message.Subscribe{})
		if !errors.Is(err, ErrAskTimeout) {
			t.Fatalf("got %v, want ErrAskTimeout", err)
		}
	})

	t.Run("shorter deadline returns context.DeadlineExceeded", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		_, err := Ask[*message.Unsubscribe](ctx, neverReply, &message.Subscribe{})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("longer deadline waits past askTimeout and returns context.DeadlineExceeded", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := Ask[*message.Unsubscribe](ctx, neverReply, &message.Subscribe{})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed < 90*time.Millisecond {
			t.Fatalf("longer deadline was truncated at %v", elapsed)
		}
	})

	t.Run("explicit cancel returns context.Canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(20*time.Millisecond, cancel)
		_, err := Ask[*message.Unsubscribe](ctx, neverReply, &message.Subscribe{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	})

	if got := sys.PendingAskCount(); got != 0 {
		t.Fatalf("PendingAskCount = %d, want 0", got)
	}
}
