package grain

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/message"
)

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

	for range 4 {
		time.Sleep(30 * time.Millisecond)
		ref.Tell(&message.Subscribe{})
	}
	select {
	case <-stopped:
		t.Fatal("actor passivated while still receiving messages")
	default:
	}

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("idle actor never passivated")
	}
	waitFor(t, func() bool { return sys.registry.lookup(ref.ID()) == nil }, "idle actor unregistered")
}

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
		proc := sys.registry.lookup(ref.ID())
		waitFor(t, func() bool { return proc.idle.armed.Load() }, "idle timer armed after Initialize")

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
		proc := sys.registry.lookup(ref.ID())
		waitFor(t, func() bool { return proc.idle.armed.Load() }, "idle timer armed before Ask")

		ref.Tell(&message.Subscribe{})
		receiveTestValue(t, peerEntered)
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
