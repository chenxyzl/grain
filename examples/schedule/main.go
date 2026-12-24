package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"examples/testpb"

	"github.com/chenxyzl/grain"
)

var (
	testSystem = TestSystem{}
	body       = "123456789_123456789_123456789_123456789_123456789_123456789_123456789_123456789_123456789_123456789_"
	askTimeout = time.Second * 100
	aRef       *grain.ActorRef
)

type TestSystem struct {
	system *grain.System
}

type HelloGoActorA struct {
	grain.BaseActor
	times   int
	cancel1 context.CancelFunc
	cancel2 context.CancelFunc
	cancel3 context.CancelFunc
	cancel4 context.CancelFunc
}

func (x *HelloGoActorA) Started() error {
	x.Logger().Info("Started")
	var err error
	x.cancel1, err = x.ScheduleOnce(time.Second, &testpb.Hello{Name: "once1 delay"})
	if err != nil {
		return err
	}
	x.cancel2, err = x.ScheduleOnce(time.Second*2, &testpb.Hello{Name: "once2 delay"})
	if err != nil {
		return err
	}
	x.cancel3, err = x.ScheduleRepeated(time.Second, time.Second, &testpb.Hello{Name: "repeated3 delay"})
	if err != nil {
		return err
	}
	x.cancel4, err = x.ScheduleRepeated(time.Second*2, time.Second, &testpb.Hello{Name: "repeated4 delay"})
	if err != nil {
		return err
	}
	return nil
}

func (x *HelloGoActorA) PreStop() {
	x.Logger().Info("PreStop")
	x.cancel1()
	x.cancel2()
	x.cancel3()
	x.cancel4()
}
func (x *HelloGoActorA) Receive(context grain.Context) {
	switch msg := context.Message().(type) {
	case *testpb.Hello:
		{
			x.times++
			_ = msg
			x.Logger().Info(fmt.Sprintf("recv: %v", msg.GetName()))
			if x.times > 5 {
				x.cancel2()
				x.Logger().Info("stop cancel2")
				x.cancel4()
				x.Logger().Info("stop cancel4")
			}
			if x.times > 20 {
				x.cancel1()
				x.Logger().Info("stop cancel1")
				x.cancel3()
				x.Logger().Info("stop cancel3")
			}
		}
	case *testpb.HelloAsk:
		{
			x.Logger().Info("recv HelloAsk")
			context.Reply(&testpb.HelloReply{Name: "reply HelloAsk"})
		}
	default:
		x.Logger().Error("unknown msg")
	}
}

func main() {
	var err error
	logger, logCloser := grain.NewLogger("./test.log", slog.LevelInfo)
	defer logCloser.Close()
	testSystem.system, err = grain.NewSystem("schedule", grain.WithLogger(logger),
		grain.WithVersion("0.0.1"), grain.WithEtcdEndpoints("127.0.0.1:2379"),
		grain.WithAskTimeout(askTimeout),
		grain.WithKind("hello", func() grain.Actor { return &HelloGoActorA{} }))
	if err != nil {
		panic(err)
	}
	testSystem.system.Logger().Warn("system starting")
	if err = testSystem.system.Start(context.Background()); err != nil {
		panic(err)
	}
	testSystem.system.Logger().Warn("system started successfully")

	n := runtime.NumCPU()
	runtime.GOMAXPROCS(n * 2)

	aRef, err = testSystem.system.Spawn(func() grain.Actor { return &HelloGoActorA{} })
	if err != nil {
		panic(err)
	}

	r1, err := grain.Ask[*testpb.HelloReply](context.Background(), aRef, &testpb.HelloAsk{Name: body})
	if r1 == nil || err != nil {
		panic("x")
	}
	systemScheduleFunc, err := testSystem.system.ScheduleRepeated(aRef, 0, time.Second, &testpb.Hello{Name: "repeated system delay"})
	if err != nil {
		panic(err)
	}
	time.Sleep(time.Second * 5)
	systemScheduleFunc()
	signals, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	select {
	case <-signals.Done():
	case <-testSystem.system.Done():
	}
	if err := testSystem.system.Shutdown(context.Background()); err != nil {
		panic(err)
	}
}
