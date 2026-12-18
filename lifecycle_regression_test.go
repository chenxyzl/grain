package grain

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/remote"
)

type delayedStreamEnd struct {
	remote.Remoting_ListenClient
	entered chan struct{}
	release chan struct{}
}

func (s *delayedStreamEnd) Recv() (*remote.Envelope, error) {
	close(s.entered)
	<-s.release
	return nil, io.EOF
}

func TestOldStreamCompletionCannotStopReplacement(t *testing.T) {
	sys := newTestSystem(t)
	sys.logger.Store(discardLogger())
	old := &streamWriteActor{}
	opts := newOpts(func() Actor { return old }, withOptsDirectSelf("same-stream", sys.addr, sys))
	oldProc := buildProcessor(sys, opts)
	sys.registry.register(opts.selfRef.ID(), oldProc)
	stream := &delayedStreamEnd{entered: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	go func() { old.watchStream(stream, oldProc); close(done) }()
	receiveTestValue(t, stream.entered)
	// Finish the old activation before its Recv returns.
	oldProc.scheduler.drainStatus.Store(int32(drainStopped))
	sys.registry.remove(opts.selfRef.ID(), oldProc)
	ref, err := sys.SpawnNamed(func() Actor { return &schedulerTestActor{} }, "same-stream")
	if err != nil {
		t.Fatal(err)
	}
	replacement := sys.registry.lookup(ref.ID()).(*processorMailBox)
	defer replacement.poison()
	close(stream.release)
	receiveTestValue(t, done)
	if replacement.lifecycle.stopRequested.Load() {
		t.Fatal("old stream stopped its replacement")
	}
	if !oldProc.lifecycle.stopRequested.Load() {
		t.Fatal("terminal Recv did not target its own instance")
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

func TestSpawnNamedRejectsInvalidKindBeforeProducer(t *testing.T) {
	sys := newTestSystem(t)
	for _, kind := range []string{"", "bad/kind", "bad@kind"} {
		_, err := sys.SpawnNamed(func() Actor { t.Fatal("invalid kind invoked producer"); return nil }, "valid", WithKindName(kind))
		if !errors.Is(err, ErrInvalidName) {
			t.Fatalf("kind %q: %v", kind, err)
		}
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
