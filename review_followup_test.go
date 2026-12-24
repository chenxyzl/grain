package grain

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/message"
)

func TestActivationFailureContained(t *testing.T) {
	s := newTestSystem(t)
	defer s.stopActors()
	s.logger.Store(discardLogger())
	fail := func() Actor { panic("broken factory") }
	if ref, err := s.SpawnNamed(fail, "bad"); err == nil || ref != nil {
		t.Fatal(ref, err)
	}
	if _, err := s.SpawnNamed(func() Actor { return nil }, "bad"); err == nil {
		t.Fatal("nil actor accepted")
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

func TestSubscriptionKeyBoundary(t *testing.T) {
	if _, err := NewSystem("team/game", WithEtcdEndpoints("unused")); err == nil {
		t.Fatal("accepted path")
	}
	es := newEventStream(1, nil, "/team/game/event_stream/", t.Context())
	s := newFakeSys()
	es._init(newDirectActorRef(defaultSystemKind, "events", s.addr, s))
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
	spawn := func() (ActorRef, chan string) {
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
