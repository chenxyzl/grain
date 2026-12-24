package grain

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/remote"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
)

// recorder records what its handler observed about the incoming context.
type recorder struct {
	BaseActor
	got  chan *ActorRef // the ctx.Sender() as seen by the handler
	nil_ chan bool      // whether ctx.Sender() was nil
}

func (a *recorder) Receive(ctx Context) {
	if _, ok := ctx.Message().(*message.Subscribe); !ok {
		return
	}
	a.nil_ <- ctx.Sender() == nil
	a.got <- ctx.Sender()
}

// TestRecvEnvelopeEmptySenderStaysNil: a remote Tell carries Sender "", which must arrive as a
// nil ctx.Sender() — newActorRefFromAID("") yields a non-nil ref with all-empty fields, making
// `ctx.Sender() != nil` true for every remote Tell.
func TestRecvEnvelopeEmptySenderStaysNil(t *testing.T) {
	sys := newTestSystem(t)
	act := &recorder{got: make(chan *ActorRef, 1), nil_: make(chan bool, 1)}
	ref, err0 := sys.SpawnNamed(func() Actor { return act }, "target")
	if err0 != nil {
		t.Fatal(err0)
	}

	body, err := proto.Marshal(&message.Subscribe{EventName: "e"})
	if err != nil {
		t.Fatal(err)
	}
	sys.recvEnvelope(&remote.Envelope{
		Target:  ref.ID(),
		Sender:  "", // a remote Tell has no sender
		MsgName: string(proto.MessageName(&message.Subscribe{})),
		Content: body,
	})

	select {
	case isNil := <-act.nil_:
		sender := <-act.got
		if !isNil {
			t.Errorf("ctx.Sender() must be nil for a remote Tell with no sender, got %#v "+
				"(kind=%q name=%q) — `if ctx.Sender() != nil` is a false positive",
				sender, sender.Kind(), sender.Name())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the envelope was never delivered")
	}
}

// TestRecvEnvelopeKeepsRealSender guards against over-correcting: a real sender AID survives.
func TestRecvEnvelopeKeepsRealSender(t *testing.T) {
	sys := newTestSystem(t)
	act := &recorder{got: make(chan *ActorRef, 1), nil_: make(chan bool, 1)}
	ref, err0 := sys.SpawnNamed(func() Actor { return act }, "target2")
	if err0 != nil {
		t.Fatal(err0)
	}
	senderRef := newDirectActorRef("local", "peer", "otheraddr", sys)

	body, _ := proto.Marshal(&message.Subscribe{EventName: "e"})
	sys.recvEnvelope(&remote.Envelope{
		Target:  ref.ID(),
		Sender:  senderRef.ID(),
		MsgName: string(proto.MessageName(&message.Subscribe{})),
		Content: body,
	})

	select {
	case isNil := <-act.nil_:
		sender := <-act.got
		if isNil {
			t.Fatal("a real sender AID was dropped")
		}
		if sender.Name() != "peer" || sender.directAddress() != "otheraddr" {
			t.Errorf("sender not reconstructed: name=%q addr=%q", sender.Name(), sender.directAddress())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the envelope was never delivered")
	}
}

// TestRecvEnvelopeRejectsGarbage: a nil envelope or empty target is dropped, not panicked on.
func TestRecvEnvelopeRejectsGarbage(t *testing.T) {
	sys := newTestSystem(t)
	body, _ := proto.Marshal(&message.Subscribe{EventName: "e"})
	name := string(proto.MessageName(&message.Subscribe{}))

	// must not be dereferenced
	sys.recvEnvelope(nil)
	// empty target has nothing to route to
	sys.recvEnvelope(&remote.Envelope{Target: "", MsgName: name, Content: body})
}

// TestSpawnNamedDuplicateReturnsError: a duplicate named spawn returns ErrNameExists rather
// than panicking, and leaves the original registration intact.
func TestSpawnNamedDuplicateReturnsError(t *testing.T) {
	sys := newTestSystem(t)
	producer := func() Actor { return &recorder{got: make(chan *ActorRef, 1), nil_: make(chan bool, 1)} }

	first, err := sys.SpawnNamed(producer, "dup")
	if err != nil {
		t.Fatalf("first spawn failed: %v", err)
	}
	if first == nil {
		t.Fatal("first spawn returned a nil ref")
	}

	second, err := sys.SpawnNamed(producer, "dup")
	if err == nil {
		t.Fatal("a duplicate name must return an error, not succeed")
	}
	if !errors.Is(err, ErrNameExists) {
		t.Errorf("want ErrNameExists, got %v", err)
	}
	if second != nil {
		t.Errorf("a failed spawn must return a nil ref, got %v", second)
	}
	// The original must be untouched and still registered.
	if sys.registry.lookup(first.ID()) == nil {
		t.Error("the failed duplicate spawn evicted the original actor")
	}
}

// TestSpawnGeneratedNameNeverCollides: Spawn uses a uuid, hence its error-free signature.
func TestSpawnGeneratedNameNeverCollides(t *testing.T) {
	sys := newTestSystem(t)
	seen := map[string]bool{}
	for range 50 {
		ref, err := sys.Spawn(func() Actor { return &recorder{got: make(chan *ActorRef, 1), nil_: make(chan bool, 1)} })
		if err != nil {
			t.Fatal(err)
		}
		if ref == nil {
			t.Fatal("Spawn returned nil")
		}
		if seen[ref.ID()] {
			t.Fatalf("Spawn produced a duplicate id: %s", ref.ID())
		}
		seen[ref.ID()] = true
	}
}

func newRealTransportNode(t *testing.T, nodeID uint64) (*System, *remote.RpcService) {
	t.Helper()
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	sys.config.state.NodeId = nodeID
	sys.config.askTimeout = 5 * time.Second
	srv := remote.NewRpcServer(sys.recvEnvelope, "127.0.0.1:0", func(err error) {
		t.Errorf("rpc server fatal on node %d: %v", nodeID, err)
	}, discardLogger())
	if err := srv.Start(); err != nil {
		t.Fatalf("start rpc server: %v", err)
	}
	sys.addr = srv.Addr()
	sys.config.state.Address = srv.Addr()
	sys.rpcService = srv
	t.Cleanup(func() {
		_ = sys.stopActors()
		srv.Stop()
	})
	return sys, srv
}

func sendRawEnvelopeGRPC(t *testing.T, dstAddr string, env *remote.Envelope) {
	t.Helper()
	conn, err := grpc.NewClient(dstAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial %s: %v", dstAddr, err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stream, err := remote.NewRemotingClient(conn).Listen(ctx)
	if err != nil {
		t.Fatalf("listen %s: %v", dstAddr, err)
	}
	if err := stream.Send(env); err != nil {
		t.Fatalf("send envelope: %v", err)
	}
	_ = stream.CloseSend()
	_, _ = stream.Recv()
}

func awaitDecodedError(t *testing.T, sys *System, snId uint64, w *pendingWaiter, wantSubstr string) {
	t.Helper()
	defer sys.pending.cancelAsk(snId, w)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, err := awaitReply[*message.Unsubscribe](ctx, w.ch, 3*time.Second)
	if err == nil {
		t.Fatalf("expected decode error containing %q, got nil", wantSubstr)
	}
	if errors.Is(err, ErrAskTimeout) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("remote decode error timed out instead of failing fast: %v", err)
	}
	if !strings.Contains(err.Error(), wantSubstr) {
		t.Fatalf("got error %q, want substring %q", err.Error(), wantSubstr)
	}
}

func TestRemoteAskDecodeFailureRealTransport(t *testing.T) {
	sysA, _ := newRealTransportNode(t, 1)
	sysB, _ := newRealTransportNode(t, 2)

	members := []nodeState{
		{NodeId: 1, Address: sysA.addr, Kinds: []string{"player"}},
		{NodeId: 2, Address: sysB.addr, Kinds: []string{"player"}},
	}
	sysA.clusterProvider = &fakeProvider{nodes: members}
	sysB.clusterProvider = &fakeProvider{nodes: members}

	targetOnB, err := sysB.SpawnNamed(func() Actor { return &schedulerTestActor{} }, "receiver")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("first-time Ask unregistered type without existing B->A stream", func(t *testing.T) {
		if sysB.routing.lookupStreamRef(sysA.addr) != nil {
			t.Fatal("precondition failed: B->A stream should not exist yet")
		}
		snId := sysA.nextSnId()
		w := sysA.registerAsk(snId)
		sendRawEnvelopeGRPC(t, sysB.addr, &remote.Envelope{
			Target:  targetOnB.ID(),
			Sender:  formatReplyID(snId, sysA.addr),
			MsgSnId: snId,
			MsgName: "unknown.pkg.FirstTimeMissingReq",
			Content: []byte{1, 2, 3},
		})
		awaitDecodedError(t, sysA, snId, w, "unregistered message type")
	})

	t.Run("existing B->A stream corrupt payload fails fast", func(t *testing.T) {
		if sysB.routing.lookupStreamRef(sysA.addr) == nil {
			t.Fatal("expected B->A return stream to exist after first decode rejection")
		}
		snId := sysA.nextSnId()
		w := sysA.registerAsk(snId)
		sendRawEnvelopeGRPC(t, sysB.addr, &remote.Envelope{
			Target:  targetOnB.ID(),
			Sender:  formatReplyID(snId, sysA.addr),
			MsgSnId: snId,
			MsgName: string(proto.MessageName(&message.Subscribe{})),
			Content: []byte{0xff, 0xff, 0xff},
		})
		awaitDecodedError(t, sysA, snId, w, "unmarshal")
	})

	t.Run("first-time Ask corrupt payload on fresh node", func(t *testing.T) {
		sysC, _ := newRealTransportNode(t, 3)
		membersAC := []nodeState{
			{NodeId: 1, Address: sysA.addr, Kinds: []string{"player"}},
			{NodeId: 3, Address: sysC.addr, Kinds: []string{"player"}},
		}
		sysC.clusterProvider = &fakeProvider{nodes: membersAC}
		targetOnC, err := sysC.SpawnNamed(func() Actor { return &schedulerTestActor{} }, "receiver-c")
		if err != nil {
			t.Fatal(err)
		}
		if sysC.routing.lookupStreamRef(sysA.addr) != nil {
			t.Fatal("precondition failed: C->A stream should not exist yet")
		}
		snId := sysA.nextSnId()
		w := sysA.registerAsk(snId)
		sendRawEnvelopeGRPC(t, sysC.addr, &remote.Envelope{
			Target:  targetOnC.ID(),
			Sender:  formatReplyID(snId, sysA.addr),
			MsgSnId: snId,
			MsgName: string(proto.MessageName(&message.Subscribe{})),
			Content: []byte{0xff, 0xff, 0xff},
		})
		awaitDecodedError(t, sysA, snId, w, "unmarshal")
	})

	t.Run("reply decode failure wakes local Ask directly without bouncing", func(t *testing.T) {
		snId := sysA.nextSnId()
		w := sysA.registerAsk(snId)
		sendRawEnvelopeGRPC(t, sysA.addr, &remote.Envelope{
			Target:  formatReplyID(snId, sysA.addr),
			Sender:  targetOnB.ID(),
			MsgSnId: snId,
			MsgName: "unknown.pkg.MissingReply",
			Content: []byte{1, 2, 3},
		})
		awaitDecodedError(t, sysA, snId, w, "unregistered message type")

		snId2 := sysA.nextSnId()
		w2 := sysA.registerAsk(snId2)
		sendRawEnvelopeGRPC(t, sysA.addr, &remote.Envelope{
			Target:  formatReplyID(snId2, sysA.addr),
			Sender:  targetOnB.ID(),
			MsgSnId: snId2,
			MsgName: string(proto.MessageName(&message.Subscribe{})),
			Content: []byte{0xff, 0xff, 0xff},
		})
		awaitDecodedError(t, sysA, snId2, w2, "unmarshal")
	})

	t.Run("untrusted non-member sender never spawns stream or leaks routing table", func(t *testing.T) {
		untrustedAddr := "10.99.99.99:9999"
		sendRawEnvelopeGRPC(t, sysB.addr, &remote.Envelope{
			Target:  targetOnB.ID(),
			Sender:  formatReplyID(444, untrustedAddr),
			MsgSnId: 444,
			MsgName: "unknown.pkg.UntrustedReq",
			Content: []byte{1, 2, 3},
		})
		if got := sysB.routing.lookupStreamRef(untrustedAddr); got != nil {
			t.Fatalf("untrusted sender leaked stream entry into routing.streams: %v", got)
		}
	})

	t.Run("stopping node never spawns return stream or emits secondary dead letter", func(t *testing.T) {
		sysD, _ := newRealTransportNode(t, 4)
		sysD.clusterProvider = &fakeProvider{nodes: []nodeState{
			{NodeId: 1, Address: sysA.addr, Kinds: []string{"player"}},
			{NodeId: 4, Address: sysD.addr, Kinds: []string{"player"}},
		}}
		var deadCount atomic.Int32
		sysD.config.deadLetterHandler = func(DeadLetter) { deadCount.Add(1) }
		targetOnD := newDirectActorRef(defaultLocalKind, "stopping-target", sysD.addr, sysD)
		sysD.lifecycle.setPhase(systemDraining)
		sysD.registry.closeRegistration()

		snId := sysA.nextSnId()
		sendRawEnvelopeGRPC(t, sysD.addr, &remote.Envelope{
			Target:  targetOnD.ID(),
			Sender:  formatReplyID(snId, sysA.addr),
			MsgSnId: snId,
			MsgName: "unknown.pkg.DuringShutdown",
			Content: []byte{1, 2, 3},
		})
		if got := sysD.routing.lookupStreamRef(sysA.addr); got != nil {
			t.Fatalf("stopping node created stream entry: %v", got)
		}
		if got := deadCount.Load(); got != 0 {
			t.Fatalf("dead letters = %d, want 0 during decode failure on stopping node", got)
		}
	})
}
