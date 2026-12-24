package grain

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/chenxyzl/grain/internal/message"
	"google.golang.org/protobuf/proto"
)

func TestBaseActorAskForeignTargetWakesOnAskerShutdown(t *testing.T) {
	sysA := newTestSystem(t)
	sysA.clusterProvider = &leaseRecorder{}
	sysA.logger.Store(discardLogger())
	sysB := newTestSystem(t)
	sysA.config.askTimeout = 30 * time.Second
	sysB.config.askTimeout = 30 * time.Second
	sysB.addr = "peer-b:9000"
	defer sysB.stopActors()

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
	sysA.registry.remove(streamRef.ID(), streamProc.proc)

	if err := sysA.Shutdown(t.Context()); err != nil {
		t.Fatalf("sysA shutdown failed: %v", err)
	}
	if err := receiveTestValue(t, askErr); !errors.Is(err, ErrSystemStopping) {
		t.Fatalf("expected ErrSystemStopping, got %v", err)
	}
}

func TestAskContextHonorsCustomDeadlineAndCancellation(t *testing.T) {
	sys := newFakeSys()
	sys.config.askTimeout = 30 * time.Millisecond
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

	longCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	resp, err := Ask[*message.Unsubscribe](longCtx, slowRef, &message.Subscribe{})
	if err != nil || resp.EventName != "slow-ok" {
		t.Fatalf("Ask with explicit deadline failed: resp=%v err=%v", resp, err)
	}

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

func TestAskCancellationReleasesPending(t *testing.T) {
	s := newFakeSys()
	received := make(chan struct{})
	p := newTestProcessor(s, &schedulerTestActor{onReceive: func(Context) { close(received) }}, 8)
	p.init()
	defer p.poison()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := Ask[proto.Message](ctx, p.self(), &message.Subscribe{}); done <- err }()
	receiveTestValue(t, received)
	cancel()
	if err := receiveTestValue(t, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if s.pending.count() != 0 {
		t.Error("canceled request retained")
	}
}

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

func TestDeliverReplyNeverBlocks(t *testing.T) {
	sys := newTestSystem(t)
	const snId = 42

	w := sys.registerAsk(snId)
	defer sys.pending.cancelAsk(snId, w)
	sys.pending.wakePendingAsks()

	done := make(chan struct{})
	go func() {
		sys.pending.deliverReply(snId, &message.Unsubscribe{EventName: "late-reply"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("deliverReply blocked on a full cap-1 pending channel")
	}
}

type goroutineAsker struct {
	BaseActor
	fired chan error
}

func (a *goroutineAsker) Receive(ctx Context) {
	if _, ok := ctx.Message().(*message.Unsubscribe); !ok {
		return
	}
	go func() {
		_, err := a.Ask[*message.Subscribe](a.Self(), &message.Subscribe{EventName: "x"})
		a.fired <- err
	}()
}

func TestAskFromChildGoroutineIsRejected(t *testing.T) {
	sys := newTestSystem(t)
	actor := &goroutineAsker{fired: make(chan error, 1)}
	ref, err := sys.SpawnNamed(func() Actor { return actor }, "goroutine-asker")
	if err != nil {
		t.Fatal(err)
	}
	ref.Tell(&message.Unsubscribe{})
	select {
	case err := <-actor.fired:
		if !errors.Is(err, ErrAskInvalidContext) {
			t.Fatalf("expected invalid context, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("child Ask did not fail immediately")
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
				w := sys.registerAsk(id)
				if w == nil {
					t.Error("registerAsk returned nil while running")
					return
				}
				sys.pending.deliverReply(id, &message.Unsubscribe{})
				<-w.ch
				sys.pending.cancelAsk(id, w)
			}
		})
	}
	wg.Wait()
	if got := sys.PendingAskCount(); got != 0 {
		t.Fatalf("PendingAskCount = %d, want 0", got)
	}
	var buf bytes.Buffer
	_ = slog.New(slog.NewTextHandler(&buf, nil))
}

// TestContextValueSurvivesAfterReceive verifies that value-type Context stays completely
// independent for async reply from another goroutine even after further messages run.
func TestContextValueSurvivesAfterReceive(t *testing.T) {
	sys := newFakeSys()
	defer sys.stopActors()

	firstReceived := make(chan struct{})
	secondProcessed := make(chan struct{})
	ref, err := sys.SpawnNamed(func() Actor {
		return &schedulerTestActor{
			onReceive: func(ctx Context) {
				req := ctx.Message().(*message.Subscribe)
				if req.EventName == "async" {
					close(firstReceived)
					go func() {
						select {
						case <-secondProcessed:
							ctx.Reply(&message.Unsubscribe{EventName: "async-reply-" + ctx.Message().(*message.Subscribe).EventName})
						case <-time.After(3 * time.Second):
							t.Errorf("timed out waiting for secondProcessed")
						}
					}()
					return
				}
				if req.EventName == "overwrite" {
					close(secondProcessed)
				}
			},
		}
	}, "async-replier")
	if err != nil {
		t.Fatal(err)
	}

	replyCh := make(chan *message.Unsubscribe, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := Ask[*message.Unsubscribe](t.Context(), ref, &message.Subscribe{EventName: "async"})
		if err != nil {
			errCh <- err
			return
		}
		replyCh <- resp
	}()
	// Wait deterministically until Receive has handled "async" before sending "overwrite".
	select {
	case <-firstReceived:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first Receive")
	}
	ref.Tell(&message.Subscribe{EventName: "overwrite"})

	select {
	case err := <-errCh:
		t.Fatalf("async Ask failed: %v", err)
	case resp := <-replyCh:
		if resp.EventName != "async-reply-async" {
			t.Fatalf("got %q, want async-reply-async", resp.EventName)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async reply")
	}
}

func TestNilMessageAndTargetValidation(t *testing.T) {
	sys := newFakeSys()
	defer sys.stopActors()
	ref, err := sys.SpawnNamed(func() Actor { return &schedulerTestActor{} }, "target")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Ask[*message.Unsubscribe](t.Context(), ref, nil); !errors.Is(err, ErrNilMessage) {
		t.Fatalf("Ask(nil msg) = %v, want ErrNilMessage", err)
	}
	if _, err := Ask[*message.Unsubscribe](t.Context(), nil, &message.Subscribe{}); !errors.Is(err, ErrNilTarget) {
		t.Fatalf("Ask(nil target) = %v, want ErrNilTarget", err)
	}
	if _, err := sys.ScheduleOnce(nil, time.Second, &message.Subscribe{}); !errors.Is(err, ErrNilTarget) {
		t.Fatalf("ScheduleOnce(nil target) = %v, want ErrNilTarget", err)
	}
	if _, err := sys.ScheduleOnce(ref, time.Second, nil); !errors.Is(err, ErrNilMessage) {
		t.Fatalf("ScheduleOnce(nil msg) = %v, want ErrNilMessage", err)
	}
	if _, err := sys.ScheduleRepeated(ref, time.Second, time.Second, nil); !errors.Is(err, ErrNilMessage) {
		t.Fatalf("ScheduleRepeated(nil msg) = %v, want ErrNilMessage", err)
	}
}

func TestContextValueConcurrentSenderRaceFree(t *testing.T) {
	sys := newFakeSys()
	defer sys.stopActors()

	ref, err := sys.SpawnNamed(func() Actor {
		return &schedulerTestActor{
			onReceive: func(ctx Context) {
				var wg sync.WaitGroup
				for range 8 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						s := ctx.Sender()
						if s == nil || !s.isAsk() {
							t.Errorf("ctx.Sender() = %v, want ask ref", s)
						}
					}()
				}
				go func() {
					wg.Wait()
					ctx.Reply(&message.Unsubscribe{EventName: "ok"})
				}()
			},
		}
	}, "concurrent-value-sender")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := Ask[*message.Unsubscribe](t.Context(), ref, &message.Subscribe{EventName: "ping"})
	if err != nil || resp.EventName != "ok" {
		t.Fatalf("resp=%v, err=%v", resp, err)
	}
	// Zero-value Context must also be safe to invoke.
	var zero Context
	zero.Reply(&message.Unsubscribe{})
	zero.Reply(nil)
	zero.Forward(ref)
}

func TestReplyNilAndForwardNilOnAsk(t *testing.T) {
	sys := newFakeSys()
	sys.logger.Store(discardLogger())
	defer sys.stopActors()

	ref, err := sys.SpawnNamed(func() Actor {
		return &schedulerTestActor{
			onReceive: func(ctx Context) {
				switch ctx.Message().(*message.Subscribe).EventName {
				case "reply-nil":
					// Must ignore nil reply without consuming the pending Ask waiter.
					ctx.Reply(nil)
					ctx.Reply(&message.Unsubscribe{EventName: "recovered"})
				case "forward-nil":
					ctx.Forward(nil)
				}
			},
		}
	}, "nil-reply-forward")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := Ask[*message.Unsubscribe](t.Context(), ref, &message.Subscribe{EventName: "reply-nil"})
	if err != nil || resp.EventName != "recovered" {
		t.Fatalf("reply-nil: resp=%v, err=%v, want recovered", resp, err)
	}
	if _, err := Ask[*message.Unsubscribe](t.Context(), ref, &message.Subscribe{EventName: "forward-nil"}); !errors.Is(err, ErrNilTarget) {
		t.Fatalf("forward-nil err = %v, want ErrNilTarget", err)
	}
}

func TestBaseActorScheduleAfterStopReturnsErrActorStopped(t *testing.T) {
	sys := newFakeSys()
	a := &schedulerTestActor{}
	p := newTestProcessor(sys, a, 8)
	p.poison()
	if _, err := a.ScheduleOnce(time.Second, &message.Subscribe{}); !errors.Is(err, ErrActorStopped) {
		t.Fatalf("ScheduleOnce err = %v, want ErrActorStopped", err)
	}
	if _, err := a.ScheduleRepeated(time.Second, time.Second, &message.Subscribe{}); !errors.Is(err, ErrActorStopped) {
		t.Fatalf("ScheduleRepeated err = %v, want ErrActorStopped", err)
	}
}
