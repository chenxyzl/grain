package grain

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/remote"
	"google.golang.org/protobuf/proto"
)

type minimalActor struct {
	BaseActor
	got chan string
}

func (a *minimalActor) Receive(ctx Context) {
	if m, ok := ctx.Message().(*message.Subscribe); ok {
		a.got <- m.EventName
	}
}

// TestBaseActorDefaultLifecycleHooks verifies actors only need to implement Receive when
// Started/PreStop are unnecessary.
func TestBaseActorDefaultLifecycleHooks(t *testing.T) {
	sys := newFakeSys()
	defer sys.stopActors()
	a := &minimalActor{got: make(chan string, 1)}
	ref, err := sys.SpawnNamed(func() Actor { return a }, "minimal")
	if err != nil {
		t.Fatal(err)
	}
	ref.Tell(&message.Subscribe{EventName: "hi"})
	if got := receiveTestValue(t, a.got); got != "hi" {
		t.Fatalf("got %q, want hi", got)
	}
	ref.Poison()
	waitFor(t, func() bool { return sys.registry.lookup(ref.ID()) == nil }, "minimal actor stopped")
}

type failingStartActor struct {
	BaseActor
	preStopped atomic.Bool
	received   atomic.Bool
}

func (a *failingStartActor) Started() error      { return errors.New("load db failed") }
func (a *failingStartActor) PreStop()            { a.preStopped.Store(true) }
func (a *failingStartActor) Receive(ctx Context) { a.received.Store(true) }

// TestStartedReturningErrorSkipsPreStopAndCleansClusterLock verifies graceful Started() error
// aborts activation without running PreStop or leaking cluster locks.
func TestStartedReturningErrorSkipsPreStopAndCleansClusterLock(t *testing.T) {
	var unregisters atomic.Int32
	prov := &callbackTxnProvider{
		onSet:    func(string, string) (bool, error) { return true, nil },
		onRemove: func(string, string) (bool, error) { unregisters.Add(1); return true, nil },
	}
	sys := newClusterLockSystem("10.0.0.1:5000", prov)
	sys.logger.Store(discardLogger())

	act := &failingStartActor{}
	ref := newClusterActorRef("player", "bad-start", sys)
	opts, err := newOpts(func() Actor { return act }, withOptsClusterSelf(ref))
	if err != nil {
		t.Fatal(err)
	}
	p := newTestProcessorWithOpts(sys, act, 8, opts)
	p.send(testEntry(p.self(), nil, &message.Subscribe{}, 0))
	waitFor(t, func() bool { return p.lifecycleIs(actorStopped) }, "failing Started cleanup")
	if act.preStopped.Load() {
		t.Fatal("PreStop must not run when Started() returns an error")
	}
	if act.received.Load() {
		t.Fatal("Receive must not run when Started() returns an error")
	}
	if unregisters.Load() != 1 {
		t.Fatalf("cluster lock unregister count = %d, want 1", unregisters.Load())
	}
	if sys.registry.lookup(ref.ID()) != nil {
		t.Fatal("failed actor remained registered")
	}
}

// TestSystemNodeIDAvailableDuringDraining verifies NodeID() stays consistent with Addr()
// and Members() during PreStop() (systemDraining).
func TestSystemNodeIDAvailableDuringDraining(t *testing.T) {
	sys := newTestSystem(t)
	sys.config.state.NodeId = 42
	observed := make(chan uint64, 1)
	if _, err := sys.SpawnNamed(func() Actor {
		return &schedulerTestActor{
			onStop: func() { observed <- sys.NodeID() },
		}
	}, "node-id-checker"); err != nil {
		t.Fatal(err)
	}
	if err := sys.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := receiveTestValue(t, observed); got != 42 {
		t.Fatalf("NodeID() during PreStop = %d, want 42", got)
	}
	if got := sys.NodeID(); got != 0 {
		t.Fatalf("NodeID() after Stopped = %d, want 0", got)
	}
}

func TestForwardHopLimitStopsRoutingLoop(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	prov := &changingRoutingProvider{}
	prov.set(1, "peer-b:9000")
	sys.clusterProvider = prov

	dead := make(chan DeadLetter, 1)
	sys.config.deadLetterHandler = func(dl DeadLetter) { dead <- dl }

	sender := newActorRefFromAID(formatReplyID(77, "peer-b:9000"), sys)
	replyStream := captureRoute(sys, sys.routing.resolve(sys, sender).stream)

	target := newClusterActorRef("player", "looping", sys)
	body, _ := proto.Marshal(&message.Subscribe{EventName: "ping"})
	sys.recvEnvelope(&remote.Envelope{
		Target:  target.ID(),
		Sender:  sender.ID(),
		MsgName: string(proto.MessageName(&message.Subscribe{})),
		Content: body,
		Hops:    maxForwardHops,
	})

	dl := receiveTestValue(t, dead)
	if dl.Reason != DeadLetterReasonHopLimit {
		t.Fatalf("dead letter reason = %q, want %q", dl.Reason, DeadLetterReasonHopLimit)
	}
	rej := receiveTestValue(t, replyStream.sent)
	errCode, ok := rej.Message().(*message.ErrCode)
	if !ok || !errors.Is(errCode, message.CodeForwardHopLimit) {
		t.Fatalf("expected CodeForwardHopLimit reply, got %#v", rej.Message())
	}
}

func TestInboundNonLocalDirectTargetRejected(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	sender := newActorRefFromAID(formatReplyID(88, "peer-a:9000"), sys)
	replyStream := captureRoute(sys, sys.routing.resolve(sys, sender).stream)
	otherStream := captureRoute(sys, newDirectActorRef(defaultWriteStreamKind, "peer-c:9000", sys.addr, sys))

	body, _ := proto.Marshal(&message.Subscribe{})
	sys.recvEnvelope(&remote.Envelope{
		Target:  newDirectActorRef("local", "x", "peer-c:9000", sys).ID(),
		Sender:  sender.ID(),
		MsgName: string(proto.MessageName(&message.Subscribe{})),
		Content: body,
	})

	rej := receiveTestValue(t, replyStream.sent)
	if errCode, ok := rej.Message().(*message.ErrCode); !ok || !errors.Is(errCode, message.CodeActorNotFound) {
		t.Fatalf("expected CodeActorNotFound rejection, got %#v", rej.Message())
	}
	if len(otherStream.sent) != 0 {
		t.Fatal("non-local direct envelope was forwarded to another node")
	}
}

func TestInboundDecodeErrorFastFailsRemoteAsk(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	sender := newActorRefFromAID(formatReplyID(99, "peer-a:9000"), sys)
	replyStream := captureRoute(sys, sys.routing.resolve(sys, sender).stream)

	sys.recvEnvelope(&remote.Envelope{
		Target:  newDirectActorRef("local", "x", sys.addr, sys).ID(),
		Sender:  sender.ID(),
		MsgName: "unknown.pkg.DoesNotExist",
		Content: []byte("junk"),
	})

	rej := receiveTestValue(t, replyStream.sent)
	errCode, ok := rej.Message().(*message.ErrCode)
	if !ok || !strings.Contains(errCode.Des, "unregistered message type") {
		t.Fatalf("expected fast error reply for unknown msg type, got %#v", rej.Message())
	}
}

type relayActor struct {
	BaseActor
	forwarded atomic.Int64
	stopped   atomic.Bool
}

func (a *relayActor) PreStop()            { a.stopped.Store(true) }
func (a *relayActor) Receive(ctx Context) { a.forwarded.Add(1) }

func TestPoisonInTransitIsForwardedNotInterpreted(t *testing.T) {
	sys := newTestSystem(t)
	r := &relayActor{}
	relayRef, err := sys.SpawnNamed(func() Actor { return r },
		"10.255.255.1:59999", withBuiltinKind(defaultWriteStreamKind))
	if err != nil {
		t.Fatal(err)
	}
	proc := sys.registry.lookup(relayRef.ID())
	if proc == nil {
		t.Fatal("relay not registered")
	}

	remoteGrain := newDirectActorRef("player", "grain-1", "10.255.255.1:59999", sys)
	proc.send(testEntry(remoteGrain, nil, msgPoison, 1))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r.forwarded.Load() > 0 {
			if r.stopped.Load() {
				t.Fatal("relay forwarded the poison but also stopped itself")
			}
			return
		}
		if r.stopped.Load() {
			t.Fatal("relay consumed a poison addressed to a remote grain and stopped itself")
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("neither forwarded nor stopped: forwarded=%d", r.forwarded.Load())
}

func TestPoisonAddressedToSelfStillStops(t *testing.T) {
	sys := newTestSystem(t)
	r := &relayActor{}
	ref, err := sys.SpawnNamed(func() Actor { return r }, "self-poison")
	if err != nil {
		t.Fatal(err)
	}
	sys.tellWithSender(ref, msgPoison, nil, 1)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if sys.registry.lookup(ref.ID()) == nil {
			if got := r.forwarded.Load(); got != 0 {
				t.Fatalf("poison was handed to Receive %d times instead of being interpreted", got)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("actor did not stop on a Poison addressed to itself")
}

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

type startCounter struct {
	BaseActor
	starts atomic.Int64
}

func (a *startCounter) Started() error      { a.starts.Add(1); return nil }
func (a *startCounter) Receive(ctx Context) {}

func TestInboundInitializeIsRefused(t *testing.T) {
	sys := newTestSystem(t)
	c := &startCounter{}
	ref, err := sys.SpawnNamed(func() Actor { return c }, "victim")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return c.starts.Load() == 1 }, "actor to start")

	body, err := proto.Marshal(msgInitialize)
	if err != nil {
		t.Fatal(err)
	}
	sys.recvEnvelope(&remote.Envelope{
		Target:  ref.ID(),
		MsgName: msgNameInitialize,
		Content: body,
		MsgSnId: 999,
	})

	time.Sleep(200 * time.Millisecond)
	if got := c.starts.Load(); got != 1 {
		t.Fatalf("Started() ran %d times; a remote envelope re-activated a live actor", got)
	}
}

func TestInboundPoisonIsStillDelivered(t *testing.T) {
	sys := newTestSystem(t)
	ref, err := sys.SpawnNamed(func() Actor { return &startCounter{} }, "poisonable")
	if err != nil {
		t.Fatal(err)
	}
	body, err := proto.Marshal(msgPoison)
	if err != nil {
		t.Fatal(err)
	}
	sys.recvEnvelope(&remote.Envelope{
		Target:  ref.ID(),
		MsgName: string(proto.MessageName(msgPoison)),
		Content: body,
		MsgSnId: 1000,
	})
	waitFor(t, func() bool { return sys.registry.lookup(ref.ID()) == nil }, "remote poison to stop the actor")
}

func TestTellToMissingActorDeadLetters(t *testing.T) {
	sys := newTestSystem(t)
	got := make(chan DeadLetter, 16)
	sys.config.deadLetterHandler = func(d DeadLetter) { got <- d }

	ref, err := sys.SpawnNamed(func() Actor { return &sink{} }, "gone")
	if err != nil {
		t.Fatal(err)
	}
	sys.Poison(ref)
	waitFor(t, func() bool { return sys.registry.lookup(ref.ID()) == nil }, "actor to deregister")
	for len(got) > 0 {
		<-got
	}

	sys.tellWithSender(ref, &message.Unsubscribe{EventName: "x"}, nil, 7)
	select {
	case d := <-got:
		if d.Reason != DeadLetterReasonNotFound {
			t.Errorf("reason = %q, want %q", d.Reason, DeadLetterReasonNotFound)
		}
		if d.Target == nil || d.Target.ID() != ref.ID() {
			t.Errorf("target = %v, want %v", d.Target, ref)
		}
		if d.MsgSnId != 7 {
			t.Errorf("msgSnId = %d, want 7", d.MsgSnId)
		}
	case <-time.After(time.Second):
		t.Fatal("a Tell to a deregistered actor produced no dead letter")
	}
}

func TestTellToUnhostedKindDeadLetters(t *testing.T) {
	sys := newTestSystem(t)
	got := make(chan DeadLetter, 4)
	sys.config.deadLetterHandler = func(d DeadLetter) { got <- d }

	ref, err := sys.ClusterRef("nosuchkind", "1")
	if err != nil {
		t.Fatal(err)
	}
	sys.tellWithSender(ref, &message.Unsubscribe{EventName: "x"}, nil, 9)
	select {
	case d := <-got:
		if d.Reason != DeadLetterReasonNoOwner {
			t.Errorf("reason = %q, want %q", d.Reason, DeadLetterReasonNoOwner)
		}
	case <-time.After(time.Second):
		t.Fatal("a Tell to an unhosted cluster kind produced no dead letter")
	}
}

func TestGetClusterActorRefRejectsSeparatorsInName(t *testing.T) {
	sys := newTestSystem(t)
	for _, name := range []string{"tenant/42", "a@b", "", "/", "x/"} {
		t.Run("name="+name, func(t *testing.T) {
			if ref, err := sys.ClusterRef("player", name); err == nil || ref != nil || !strings.Contains(err.Error(), "invalid actor name") {
				t.Fatalf("ref=%v err=%v", ref, err)
			}
		})
	}
}

func TestGetClusterActorRefAcceptsOrdinaryNames(t *testing.T) {
	sys := newTestSystem(t)
	for _, name := range []string{"1234567890123456789", "room-abc", "player_1", "tenant.42", "a:b"} {
		ref, err := sys.ClusterRef("player", name)
		if err != nil {
			t.Fatal(err)
		}
		if ref.Kind() != "player" || ref.Name() != name || !ref.isCluster() {
			t.Errorf("name %q: kind=%q name=%q isCluster=%v", name, ref.Kind(), ref.Name(), ref.isCluster())
		}
	}
}

func TestSpawnNamedRejectsSeparatorsInName(t *testing.T) {
	sys := newTestSystem(t)
	for _, name := range []string{"a/b", "a@b", ""} {
		ref, err := sys.SpawnNamed(func() Actor { return &sink{} }, name)
		if !errors.Is(err, ErrInvalidName) {
			t.Errorf("SpawnNamed(%q): err = %v, want ErrInvalidName", name, err)
		}
		if ref != nil {
			t.Errorf("SpawnNamed(%q) returned a ref alongside the error", name)
		}
	}
}

func TestValidateActorName(t *testing.T) {
	for _, name := range []string{"a", "1", "room-1", "a.b", "a:b", "a_b"} {
		if err := validateActorName(name); err != nil {
			t.Errorf("validateActorName(%q) = %v, want nil", name, err)
		}
	}
	for _, name := range []string{"", "/", "@", "a/b", "a@b", "a/b@c"} {
		if err := validateActorName(name); !errors.Is(err, ErrInvalidName) {
			t.Errorf("validateActorName(%q) = %v, want ErrInvalidName", name, err)
		}
	}
}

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

func TestSpawnRejectsInvalidMailboxBeforeProducer(t *testing.T) {
	s := newTestSystem(t)
	if _, err := s.SpawnNamed(func() Actor { t.Fatal("called producer"); return nil }, "bad", WithMailboxSize(-1)); err == nil {
		t.Fatal("invalid mailbox accepted")
	}
}

func TestSpawnNamedRejectsInvalidKindBeforeProducer(t *testing.T) {
	sys := newTestSystem(t)
	for _, kind := range []string{"", "bad/kind", "bad@kind"} {
		_, err := sys.SpawnNamed(func() Actor { t.Fatal("invalid kind invoked producer"); return nil }, "valid", WithKindName(kind))
		if !errors.Is(err, ErrInvalidName) {
			t.Fatalf("kind %q: %v", kind, err)
		}
	}
}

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

func TestActivationFailureContained(t *testing.T) {
	s := newTestSystem(t)
	defer s.stopActors()
	s.logger.Store(discardLogger())
	fail := func() Actor { panic("broken factory") }
	if ref, err := s.SpawnNamed(fail, "bad"); err == nil || ref != nil {
		t.Fatal(ref, err)
	}
	if _, err := s.SpawnNamed(func() Actor { return nil }, "bad"); err == nil || !strings.Contains(err.Error(), "nil actor") {
		t.Fatalf("expected nil actor error, got %v", err)
	}
	s.config.kinds["player"] = kindConfig{producer: fail}
	ref, _ := s.ClusterRef("player", "one")
	dropped := make(chan DeadLetter, 2)
	s.config.deadLetterHandler = func(d DeadLetter) { dropped <- d }
	if _, err := s.ScheduleOnce(ref, 0, &message.Subscribe{}); err != nil {
		t.Fatal(err)
	}
	if d := receiveTestValue(t, dropped); d.Target.ID() != ref.ID() {
		t.Fatal(d)
	}
	if _, err := Ask[*message.Unsubscribe](t.Context(), ref, &message.Subscribe{}); err == nil || !strings.Contains(err.Error(), "activation failed") {
		t.Fatal(err)
	}
	if s.registry.lookup(ref.ID()) != nil {
		t.Fatal("failed instance published")
	}
}

func TestForeignClusterRefBindsLocalActivation(t *testing.T) {
	local, peer := newTestSystem(t), newTestSystem(t)
	defer local.stopActors()
	peer.addr = "peer:1234"
	started := make(chan *schedulerTestActor, 1)
	local.config.kinds["player"] = kindConfig{producer: func() Actor {
		a := &schedulerTestActor{}
		a.onStart = func() { started <- a }
		return a
	}}
	target, err := peer.ClusterRef("player", "one")
	if err != nil {
		t.Fatal(err)
	}
	cancel, err := local.ScheduleOnce(target, 0, &message.Subscribe{})
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	a := receiveTestValue(t, started)
	if a.System() != local || a.Self().ownerSystem() != local || a.Self().ID() != target.ID() || local.registry.lookup(target.ID()) == nil {
		t.Fatal("activation is not owned by its registry's system")
	}
	if target.ownerSystem() != peer {
		t.Fatal("modified caller's reference")
	}
}

func TestFailedStartRemainsRegisteredThroughDeadLetters(t *testing.T) {
	s := newFakeSys()
	s.logger.Store(discardLogger())
	entered, release := make(chan struct{}), make(chan struct{})
	s.config.deadLetterHandler = func(DeadLetter) { close(entered); <-release }
	p := newTestProcessor(s, &schedulerTestActor{onStart: func() { panic("startup failed") }}, 8)
	p.self().Tell(&message.Subscribe{})
	receiveTestValue(t, entered)
	if s.registry.lookup(p.self().ID()) != p {
		t.Error("unregistered during cleanup")
	}
	s.beginShutdown(nil)
	close(release)
	if err := s.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.registry.lookup(p.self().ID()) != nil {
		t.Fatal("failed actor retained")
	}
}

func TestShutdownRejectsProducerFinishingAfterDrain(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	result := make(chan error, 1)
	go func() {
		_, err := sys.SpawnNamed(func() Actor { close(entered); <-release; return &schedulerTestActor{} }, "late")
		result <- err
	}()
	receiveTestValue(t, entered)
	if !sys.stopActors() {
		t.Fatal("empty registry did not drain")
	}
	unblock()
	if err := receiveTestValue(t, result); !errors.Is(err, ErrSystemStopping) {
		t.Fatalf("late spawn: %v", err)
	}
	if sys.registry.lookup(newDirectActorRef(defaultLocalKind, "late", sys.addr, sys).ID()) != nil {
		t.Fatal("late actor published")
	}
}

func TestClosedRegistryRejectsDirectRegistration(t *testing.T) {
	r := newRegistry()
	r.closeRegistration()
	if actual, inserted := r.register("late", &processorMailBox{}); inserted || actual != nil || r.lookup("late") != nil {
		t.Fatal("closed registry admitted a processor")
	}
}

func TestShutdownErrorMatchesSpawnAndAsk(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	target := newDirectActorRef(defaultLocalKind, "late", sys.addr, sys)
	sys.stopActors()
	_, spawnErr := sys.SpawnNamed(func() Actor { return &schedulerTestActor{} }, "late")
	_, askErr := Ask[*message.ErrCode](context.Background(), target, &message.ErrCode{})
	for _, err := range []error{spawnErr, askErr} {
		if !errors.Is(err, ErrSystemStopping) {
			t.Fatalf("unexpected shutdown error: %v", err)
		}
	}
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
	_, _ = a.ScheduleOnce(time.Hour, &message.Subscribe{})
	_, _ = s.ScheduleOnce(p.self(), time.Hour, &message.Subscribe{})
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

func TestTimerAdmissionAfterStop(t *testing.T) {
	s := newFakeSys()
	a := &reentryActor{}
	p := newTestProcessor(s, a, 8)
	p.poison()
	if cancel, err := a.ScheduleOnce(0, &message.Subscribe{}); err == nil || cancel != nil {
		t.Fatal("one shot accepted")
	}
	if cancel, err := a.ScheduleRepeated(0, time.Hour, &message.Subscribe{}); err == nil || cancel != nil {
		t.Fatal("repeat accepted")
	}
	if err := s.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ScheduleOnce(p.self(), 0, &message.Subscribe{}); !errors.Is(err, ErrSystemStopping) {
		t.Fatal(err)
	}
}

func TestRemovalNotificationsAcrossPhases(t *testing.T) {
	r := newRegistry()
	makeProc := func(name string) *processorMailBox {
		p := newStubProcessor(newDirectActorRef(defaultLocalKind, name, "local", nil))
		r.register(p.self().ID(), p)
		return p
	}
	early, late := makeProc("early"), makeProc("late")
	r.closeRegistration()
	first := r.waitForRemoval([]*processorMailBox{early})
	if len(r.finishWait(first)) != 1 {
		t.Fatal("missing timed out process")
	}
	second := r.waitForRemoval([]*processorMailBox{early, late})
	r.remove(early.self().ID(), early)
	r.remove(late.self().ID(), early)
	select {
	case <-second.done:
		t.Fatal("stale removal satisfied waiter")
	default:
	}
	r.remove(late.self().ID(), late)
	receiveTestValue(t, second.done)
	receiveTestValue(t, r.waitForRemoval([]*processorMailBox{late}).done)
}

func TestInboundReplyDecodeErrorFastFailsLocalAsk(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())

	// Unregistered reply type targeting a local pending Ask must wake the waiter immediately.
	w1 := sys.registerAsk(901)
	defer sys.pending.cancelAsk(901, w1)
	sys.recvEnvelope(&remote.Envelope{
		Target:  newReplyRef(901, sys).ID(),
		MsgName: "unknown.pkg.MissingReply",
		Content: []byte{1, 2, 3},
	})
	if errMsg, ok := receiveTestValue(t, w1.ch).(*message.ErrCode); !ok || !strings.Contains(errMsg.Des, "unregistered") {
		t.Fatalf("unregistered reply got %#v, want ErrCode", errMsg)
	}

	// Corrupt protobuf payload targeting a local pending Ask must also wake the waiter immediately.
	w2 := sys.registerAsk(902)
	defer sys.pending.cancelAsk(902, w2)
	sys.recvEnvelope(&remote.Envelope{
		Target:  newReplyRef(902, sys).ID(),
		MsgName: string(proto.MessageName(&message.Subscribe{})),
		Content: []byte{0xff, 0xff, 0xff},
	})
	if errMsg, ok := receiveTestValue(t, w2.ch).(*message.ErrCode); !ok || !strings.Contains(errMsg.Des, "unmarshal") {
		t.Fatalf("corrupt reply got %#v, want ErrCode", errMsg)
	}
}

func TestInboundRejectsInternalWriteStreamAndSystemControls(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	prov := &eventStreamProvider{}
	sys.clusterProvider = prov

	es := newEventStream(1, prov, sys.config.getEventStreamWatchPath(), t.Context())
	esRef, err := sys.SpawnNamed(func() Actor { return es }, eventStreamWatchName, withBuiltinKind(defaultSystemKind))
	if err != nil {
		t.Fatal(err)
	}
	defer sys.stopActors()

	// Remote Poison / Subscribe / Unsubscribe against system/event_stream must be rejected.
	for _, msg := range []proto.Message{msgPoison, &message.Subscribe{EventName: "x"}, &message.Unsubscribe{EventName: "x"}} {
		b, _ := proto.Marshal(msg)
		sys.recvEnvelope(&remote.Envelope{
			Target:  esRef.ID(),
			MsgName: string(proto.MessageName(msg)),
			Content: b,
		})
	}
	// Remote Poison against write_stream must also be rejected.
	wsRef := newDirectActorRef(defaultWriteStreamKind, "10.0.0.2:5000", sys.addr, sys)
	sys.recvEnvelope(&remote.Envelope{
		Target:  wsRef.ID(),
		MsgName: msgNamePoison,
	})
	if sys.registry.lookup(esRef.ID()) == nil {
		t.Fatal("remote control message killed local event_stream")
	}
}

func TestBestEffortRejectRemoteAskDoesNotLeakStreamTable(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	unknownPeer := "10.99.99.99:9999"
	sender := newActorRefFromAID(formatReplyID(123, unknownPeer), sys)
	target := newDirectActorRef(defaultLocalKind, "missing", sys.addr, sys)
	sys.recvEnvelope(&remote.Envelope{
		Target:  target.ID(),
		Sender:  sender.ID(),
		MsgName: "unknown.pkg.Bad",
	})
	if got := sys.routing.lookupStreamRef(unknownPeer); got != nil {
		t.Fatalf("bestEffortRejectRemoteAsk leaked stream entry %v into routing.streams", got)
	}
}

type panickingStartActor struct {
	BaseActor
}

func (a *panickingStartActor) Started() error  { panic("boom in start") }
func (a *panickingStartActor) Receive(Context) {}

type syncLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestStartedFailureSetsStopRequestedAndLogsStartCallKind(t *testing.T) {
	sys := newFakeSys()
	var logBuf syncLogBuf
	sys.logger.Store(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer sys.stopActors()

	ref, err := sys.SpawnNamed(func() Actor { return &panickingStartActor{} }, "panic-start")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		return sys.registry.lookup(ref.ID()) == nil && strings.Contains(logBuf.String(), "actor call panic")
	}, "panicking actor removed and panic logged")
	out := logBuf.String()
	if !strings.Contains(out, "callKind=start") {
		t.Fatalf("expected callKind=start in panic log, got:\n%s", out)
	}
}
