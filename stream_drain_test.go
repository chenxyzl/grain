package grain

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/remote"
	"github.com/chenxyzl/grain/internal/testutil"
	"google.golang.org/protobuf/proto"
)

func TestStreamWriteSendFailureClearsStateAndFastDeadLetters(t *testing.T) {
	sys := newFakeSys()
	sys.logger.Store(discardLogger())
	var deadCount atomic.Int32
	sys.config.deadLetterHandler = func(DeadLetter) { deadCount.Add(1) }

	w := newStreamWriterActor("127.0.0.1:9999", nil, nil)
	stream := &testutil.FailingSendStream{Err: errors.New("broken pipe")}
	opts, err := newOpts(func() Actor { return w }, withBuiltinKind(defaultWriteStreamKind))
	if err != nil {
		t.Fatal(err)
	}
	opts.selfRef = newDirectActorRef(defaultWriteStreamKind, "127.0.0.1:9999", sys.addr, sys)
	p, err := buildProcessor(sys, opts)
	if err != nil {
		t.Fatal(err)
	}
	p.scheduler.drainStatus.Store(int32(drainRunning))
	w.remote = stream

	target := newDirectActorRef(defaultLocalKind, "dst", "127.0.0.1:9999", sys)
	for range 5 {
		w.Receive(newContext(target, nil, &message.Subscribe{}, sys.nextSnId(), sys))
	}
	if got := stream.Sends.Load(); got != 1 {
		t.Fatalf("Send called %d times after failure, want 1", got)
	}
	if got := deadCount.Load(); got != 5 {
		t.Fatalf("dead letters = %d, want 5", got)
	}
	if w.remote != nil || w.ctx.Err() == nil || !p.lifecycle.stopRequested.Load() {
		t.Fatal("stream write actor did not tear down state on send failure")
	}
}

func TestStreamWriteWithNoStreamDeadLetters(t *testing.T) {
	sys := newTestSystem(t)
	got := make(chan DeadLetter, 4)
	sys.config.deadLetterHandler = func(d DeadLetter) { got <- d }

	peer := "10.255.255.1:59999"
	w := newStreamWriterActor(peer, nil, nil)
	defer w.interrupt()
	opts, err := newOpts(func() Actor { return w }, withBuiltinKind(defaultWriteStreamKind))
	if err != nil {
		t.Fatal(err)
	}
	opts.selfRef = newDirectActorRef(defaultWriteStreamKind, peer, sys.addr, sys)
	if _, err := buildProcessor(sys, opts); err != nil {
		t.Fatal(err)
	}

	target := newDirectActorRef("player", "g1", peer, sys)
	w.Receive(newContext(target, nil, &message.Unsubscribe{EventName: "x"}, 11, sys))

	select {
	case d := <-got:
		if d.Reason != DeadLetterReasonUnreachable {
			t.Errorf("reason = %q, want %q", d.Reason, DeadLetterReasonUnreachable)
		}
	case <-time.After(time.Second):
		t.Fatal("a send over an unopened stream produced no dead letter")
	}
}

func TestOldStreamCompletionCannotStopReplacement(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	old := newStreamWriterActor("same-stream", nil, nil)
	opts, err := newOpts(func() Actor { return old }, withOptsDirectSelf("same-stream", sys.addr, sys))
	if err != nil {
		t.Fatal(err)
	}
	oldProc, err := buildProcessor(sys, opts)
	if err != nil {
		t.Fatal(err)
	}
	sys.registry.register(opts.selfRef.ID(), oldProc)
	stream := &testutil.DelayedStreamEnd{Entered: make(chan struct{}), Release: make(chan struct{})}
	done := make(chan struct{})
	go func() { old.watchStream(stream, oldProc); close(done) }()
	receiveTestValue(t, stream.Entered)
	oldProc.scheduler.drainStatus.Store(int32(drainStopped))
	sys.registry.remove(opts.selfRef.ID(), oldProc)
	ref, err := sys.SpawnNamed(func() Actor { return &schedulerTestActor{} }, "same-stream")
	if err != nil {
		t.Fatal(err)
	}
	replacement := sys.registry.lookup(ref.ID())
	defer replacement.poison()
	close(stream.Release)
	receiveTestValue(t, done)
	if replacement.lifecycle.stopRequested.Load() {
		t.Fatal("old stream stopped its replacement")
	}
	if !oldProc.lifecycle.stopRequested.Load() {
		t.Fatal("terminal Recv did not target its own instance")
	}
}

func TestRemoteSendAfterShutdownDoesNotCreateStream(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	dead := make(chan DeadLetter, 1)
	sys.config.deadLetterHandler = func(letter DeadLetter) { dead <- letter }
	if !sys.stopActors() {
		t.Fatal("empty system did not stop")
	}
	target := newDirectActorRef(defaultLocalKind, "remote", "127.0.0.1:9999", sys)
	target.Tell(&message.Subscribe{})
	if got := receiveTestValue(t, dead); got.Reason != DeadLetterReasonStopped {
		t.Fatalf("wrong failure: %v", got.Reason)
	}
	route := sys.routing.resolve(sys, target)
	if sys.registry.lookup(route.stream.ID()) != nil {
		t.Fatal("remote send created a stream after shutdown")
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

func TestStopRequestAllowsDrainThenInterruptsStream(t *testing.T) {
	sys := newFakeSys()
	sys.config.shutdownTimeout = 100 * time.Millisecond
	stream := newStreamWriterActor("unused", nil, nil)
	p := newTestProcessor(sys, stream, 8)
	p.scheduler.executionGate.mu.Lock()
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
	p.scheduler.executionGate.mu.Unlock()
	waitFor(t, func() bool { return sys.registry.lookup(p.self().ID()) == nil }, "stream cleanup")
}

func TestWritersDrainTimeoutStillRevokesLeaseWhenBusinessDrained(t *testing.T) {
	sys := newTestSystem(t)
	rec := &leaseRecorder{}
	sys.clusterProvider = rec
	sys.config.shutdownTimeout = 50 * time.Millisecond

	w := newStreamWriterActor("unused", nil, nil)
	defer w.interrupt()
	opts, err := newOpts(func() Actor { return w }, withBuiltinKind(defaultWriteStreamKind), WithStopFirst(false))
	if err != nil {
		t.Fatal(err)
	}
	opts.selfRef = newDirectActorRef(defaultWriteStreamKind, "stalled-peer", sys.addr, sys)
	p, err := buildProcessor(sys, opts)
	if err != nil {
		t.Fatal(err)
	}
	p.scheduler.drainStatus.Store(int32(drainRunning))
	sys.registry.processes.Set(p.self().ID(), p)

	err = sys.Shutdown(t.Context())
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

type wedgedActor struct {
	BaseActor
	release chan struct{}
}

func (a *wedgedActor) Receive(ctx Context) { <-a.release }

func TestLeaseNotRevokedWhenActorsDoNotDrain(t *testing.T) {
	sys := newTestSystem(t)
	rec := &leaseRecorder{}
	sys.clusterProvider = rec
	sys.config.shutdownTimeout = time.Second

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	ref, err := sys.SpawnNamed(func() Actor { return &wedgedActor{release: release} }, "wedged")
	if err != nil {
		t.Fatal(err)
	}
	sys.tellWithSender(ref, &message.Unsubscribe{EventName: "wedge"}, nil, 1)

	if drained := sys.stopActors(); drained {
		t.Fatal("stopActors reported success while an actor was still inside Receive")
	}
	_ = sys.Shutdown(t.Context())
	if !rec.stopped.Load() {
		t.Fatal("provider.stop was never called")
	}
	if rec.revoked.Load() {
		t.Fatal("lease was revoked even though actors are still running")
	}
}

func TestLeaseRevokedOnCleanDrain(t *testing.T) {
	sys := newTestSystem(t)
	rec := &leaseRecorder{}
	sys.clusterProvider = rec
	sys.config.shutdownTimeout = 5 * time.Second

	if _, err := sys.SpawnNamed(func() Actor { return &sink{} }, "tidy"); err != nil {
		t.Fatal(err)
	}
	_ = sys.Shutdown(t.Context())

	if !rec.stopped.Load() {
		t.Fatal("provider.stop was never called")
	}
	if !rec.revoked.Load() {
		t.Fatal("actors drained cleanly but the lease was not revoked")
	}
}

type drainOrderActor struct {
	BaseActor
	order chan string
}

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
	sender := newActorRefFromAID(formatReplyID(42, "peer:1234"), s)
	outgoing := captureRoute(s, s.routing.resolve(s, sender).stream)
	waiting := s.registerAsk(55)
	defer s.pending.cancelAsk(55, waiting)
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
	e.Target = newReplyRef(55, s).ID()
	s.recvEnvelope(e)
	if _, ok := receiveTestValue(t, waiting.ch).(*message.Subscribe); !ok {
		t.Fatal("reply lost")
	}
	if s.registerAsk(77) != nil {
		t.Fatal("new Ask admitted")
	}
}

func TestDrainInboundRejectionClosedWriteStreamNoSecondDeadLetter(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	target := newDirectActorRef(defaultLocalKind, "target", sys.addr, sys)
	sender := newActorRefFromAID(formatReplyID(99, "peer:1234"), sys)

	streamRef := sys.routing.resolve(sys, sender).stream
	opts, err := newOpts(func() Actor { return newStreamWriterActor("peer:1234", nil, nil) }, withBuiltinKind(defaultWriteStreamKind))
	if err != nil {
		t.Fatal(err)
	}
	opts.selfRef = streamRef
	streamProc, err := buildProcessor(sys, opts)
	if err != nil {
		t.Fatal(err)
	}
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

func TestWriterInterruptedAtSharedDeadline(t *testing.T) {
	s := newFakeSys()
	s.lifecycle.setPhase(systemDraining)
	w := newStreamWriterActor("unused", nil, nil)
	defer w.interrupt()
	opts, err := newOpts(func() Actor { return w }, withBuiltinKind(defaultWriteStreamKind))
	if err != nil {
		t.Fatal(err)
	}
	opts.selfRef = newDirectActorRef(defaultWriteStreamKind, "writer", s.addr, s)
	p, err := buildProcessor(s, opts)
	if err != nil {
		t.Fatal(err)
	}
	p.scheduler.drainStatus.Store(int32(drainRunning))
	s.registry.processes.Set(p.self().ID(), p)
	if s.drainPhase(writers, []*processorMailBox{p}, time.Now()) || w.ctx.Err() == nil {
		t.Fatal("writer outlived shared deadline without cancellation")
	}
}

type recordingSendStream struct {
	remote.Remoting_ListenClient
	sent []*remote.Envelope
}

func (s *recordingSendStream) Send(e *remote.Envelope) error {
	s.sent = append(s.sent, e)
	return nil
}

func TestStreamWriteAllocatesDistinctEnvelopePerSend(t *testing.T) {
	sys := newFakeSys()
	sys.logger.Store(discardLogger())

	w := newStreamWriterActor("127.0.0.1:9999", nil, nil)
	stream := &recordingSendStream{}
	opts, err := newOpts(func() Actor { return w }, withBuiltinKind(defaultWriteStreamKind))
	if err != nil {
		t.Fatal(err)
	}
	opts.selfRef = newDirectActorRef(defaultWriteStreamKind, "127.0.0.1:9999", sys.addr, sys)
	if _, err := buildProcessor(sys, opts); err != nil {
		t.Fatal(err)
	}
	w.remote = stream

	target := newDirectActorRef(defaultLocalKind, "dst", "127.0.0.1:9999", sys)
	w.Receive(newContext(target, nil, &message.Subscribe{EventName: "first-event"}, 1, sys))
	w.Receive(newContext(target, nil, &message.Subscribe{EventName: "second-event"}, 2, sys))
	if len(stream.sent) != 2 {
		t.Fatalf("sent %d envelopes, want 2", len(stream.sent))
	}
	if stream.sent[0] == stream.sent[1] {
		t.Fatal("streamWriteActor reused the same *remote.Envelope across Send calls")
	}
	var decoded message.Subscribe
	if err := proto.Unmarshal(stream.sent[0].Content, &decoded); err != nil || decoded.EventName != "first-event" {
		t.Fatalf("first envelope corrupted after second Send: decoded=%q err=%v", decoded.EventName, err)
	}
}

func TestStreamWriteDeadLetterDoesNotLoopBackToSamePeer(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	var deadCount atomic.Int32
	sys.config.deadLetterHandler = func(DeadLetter) { deadCount.Add(1) }

	peer := "10.0.0.99:9999"
	w := newStreamWriterActor(peer, nil, nil)
	defer w.interrupt()
	opts, err := newOpts(func() Actor { return w }, withBuiltinKind(defaultWriteStreamKind))
	if err != nil {
		t.Fatal(err)
	}
	opts.selfRef = newDirectActorRef(defaultWriteStreamKind, peer, sys.addr, sys)
	if _, err := buildProcessor(sys, opts); err != nil {
		t.Fatal(err)
	}
	// Remote Ask originated from the exact same failed peer.
	sender := newActorRefFromAID(formatReplyID(77, peer), sys)
	target := newDirectActorRef(defaultLocalKind, "dst", peer, sys)
	w.Receive(newContext(target, sender, &message.Subscribe{}, 77, sys))

	if got := deadCount.Load(); got != 1 {
		t.Fatalf("dead letters = %d, want 1 (must not bounce ErrCode back to the same failed peer)", got)
	}
	if sys.registry.lookup(opts.selfRef.ID()) != nil {
		t.Fatal("failed dead-letter path re-spawned stream writer for the dead peer")
	}
}
