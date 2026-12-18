package grain

import (
	"sync"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/ringbuffer"
)

// blockingActor parks in its first Receive until released, so its mailbox fills and overflows.
type blockingActor struct {
	BaseActor
	enter   chan struct{}
	release chan struct{}
	once    sync.Once
}

func (a *blockingActor) Started() {}
func (a *blockingActor) PreStop() {}
func (a *blockingActor) Receive(ctx Context) {
	a.once.Do(func() {
		close(a.enter)
		<-a.release
	})
}

// A PushOverflow must reach the configured DeadLetterHandler with its fields populated.
func TestDeadLetterOnOverflow(t *testing.T) {
	sys := newFakeSys()

	var mu sync.Mutex
	var got []DeadLetter
	sys.config = &config{
		askTimeout: 5 * time.Second,
		deadLetterHandler: func(dl DeadLetter) {
			mu.Lock()
			got = append(got, dl)
			mu.Unlock()
		},
	}

	act := &blockingActor{enter: make(chan struct{}), release: make(chan struct{})}
	p := &processorMailBox{
		system:  sys,
		mailbox: ringbuffer.New[Context](2, 2), // fixed cap 2: no growth, easy overflow

		receiver: act,
	}
	p.actorOptions = newOpts(func() Actor { return act })
	p.selfRef = newDirectActorRef("local", "dl", "test", sys)

	p.receiver._init(p.selfRef)
	p.initializeScheduling()

	p.init() // schedules Started before business messages

	// first real message: the handler blocks inside Receive holding execution permission
	p.send(newContext(p.selfRef, nil, &message.Subscribe{EventName: "block"}, sys.nextSnId(), nil))
	select {
	case <-act.enter:
	case <-time.After(2 * time.Second):
		t.Fatal("actor never entered its handler")
	}

	// the handler holds execution permission: the first sends enqueue, the rest overflow
	const extra = 10
	for i := 0; i < extra; i++ {
		p.send(newContext(p.selfRef, nil, &message.Unsubscribe{EventName: "flood"}, sys.nextSnId(), nil))
	}

	mu.Lock()
	n := len(got)
	var sample DeadLetter
	if n > 0 {
		sample = got[0]
	}
	mu.Unlock()

	if n == 0 {
		t.Fatal("expected at least one dead letter on overflow, got none")
	}
	if sample.Reason != DeadLetterReasonOverflow {
		t.Fatalf("reason=%q want %q", sample.Reason, DeadLetterReasonOverflow)
	}
	if sample.Message == nil || sample.Target == nil {
		t.Fatalf("dead letter missing fields: %+v", sample)
	}

	close(act.release) // let the actor finish
}

// A send to a closed mailbox dead-letters with reason "actor stopped".
func TestDeadLetterOnStopped(t *testing.T) {
	sys := newFakeSys()
	var got []DeadLetter
	sys.config = &config{
		askTimeout:        5 * time.Second,
		deadLetterHandler: func(dl DeadLetter) { got = append(got, dl) },
	}
	p := &processorMailBox{
		system:  sys,
		mailbox: ringbuffer.New[Context](4, 4),

		receiver: &blockingActor{enter: make(chan struct{}), release: make(chan struct{})},
	}
	p.actorOptions = newOpts(func() Actor { return p.receiver })
	p.selfRef = newDirectActorRef("local", "dl2", "test", sys)

	p.mailbox.Close() // simulate a stopped mailbox

	p.send(newContext(p.selfRef, nil, &message.Subscribe{EventName: "x"}, sys.nextSnId(), nil))
	if len(got) != 1 || got[0].Reason != DeadLetterReasonStopped {
		t.Fatalf("want one dead letter with reason %q, got %+v", DeadLetterReasonStopped, got)
	}
}

// A panicking handler must not take down the sender goroutine.
func TestDeadLetterHandlerPanicRecovered(t *testing.T) {
	sys := newFakeSys()
	sys.config = &config{
		askTimeout:        5 * time.Second,
		deadLetterHandler: func(dl DeadLetter) { panic("boom") },
	}
	p := &processorMailBox{
		system:  sys,
		mailbox: ringbuffer.New[Context](4, 4),

		receiver: &blockingActor{enter: make(chan struct{}), release: make(chan struct{})},
	}
	p.actorOptions = newOpts(func() Actor { return p.receiver })
	p.selfRef = newDirectActorRef("local", "dl3", "test", sys)

	p.mailbox.Close()

	// must not panic
	p.send(newContext(p.selfRef, nil, &message.Subscribe{EventName: "x"}, sys.nextSnId(), nil))
}

// slowPreStopActor blocks inside PreStop until released, holding stop() open.
type slowPreStopActor struct {
	BaseActor
	inPreStop chan struct{}
	release   chan struct{}
	once      sync.Once
}

func (a *slowPreStopActor) Started()            {}
func (a *slowPreStopActor) Receive(ctx Context) {}
func (a *slowPreStopActor) PreStop() {
	a.once.Do(func() {
		close(a.inPreStop)
		<-a.release
	})
}

// Once PreStop begins, admission is closed and messages dead-letter immediately.
func TestDeadLetterOnStopWindow(t *testing.T) {
	sys := newFakeSys()
	var mu sync.Mutex
	var got []DeadLetter
	sys.config = &config{
		askTimeout: 5 * time.Second,
		deadLetterHandler: func(dl DeadLetter) {
			mu.Lock()
			got = append(got, dl)
			mu.Unlock()
		},
	}

	act := &slowPreStopActor{inPreStop: make(chan struct{}), release: make(chan struct{})}
	p := newTestProcessor(sys, act, 8)
	p.init()
	time.Sleep(50 * time.Millisecond) // let Started() complete
	p.poison()

	// Wait until PreStop is executing and admission has closed.
	select {
	case <-act.inPreStop:
	case <-time.After(3 * time.Second):
		t.Fatal("PreStop never ran")
	}

	const n = 3
	for range n {
		p.send(newContext(p.self(), nil, &message.Subscribe{EventName: "sent-during-stop"}, sys.nextSnId(), sys))
	}
	close(act.release) // let PreStop finish so stop()'s defers run

	deadline := time.After(3 * time.Second)
	for {
		mu.Lock()
		c := len(got)
		mu.Unlock()
		if c >= n {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("only %d of %d messages sent during the stop window surfaced as "+
				"dead letters — the rest were silently dropped", c, n)
		case <-time.After(10 * time.Millisecond):
		}
	}

	mu.Lock()
	defer mu.Unlock()
	for i, dl := range got {
		if dl.Reason != DeadLetterReasonStopped {
			t.Errorf("dead letter %d: reason = %q, want %q", i, dl.Reason, DeadLetterReasonStopped)
		}
		if dl.Message == nil {
			t.Errorf("dead letter %d: nil Message", i)
		}
	}
}
