package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"examples/pubsub/shared"
	"examples/testpb"

	"github.com/chenxyzl/grain"
)

var _ grain.Actor = (*PlayerActor)(nil)

type PlayerActor struct {
	grain.BaseActor
	times int
}

func (p *PlayerActor) Started() error {
	p.System().Subscribe(p.Self(), &testpb.Hello{})
	p.Logger().Info("Started")
	return nil
}

func (p *PlayerActor) PreStop() {
	p.System().Unsubscribe(p.Self(), &testpb.Hello{})
	p.Logger().Info("PreStop")
}

func (p *PlayerActor) Receive(ctx grain.Context) {
	switch msg := ctx.Message().(type) {
	case *testpb.Hello:
		p.times++
		p.Logger().Info("reev publish msg", "name", msg.Name, "times", p.times)
	case *testpb.HelloAsk:
		ctx.Reply(&testpb.HelloReply{})
		p.Logger().Info("hello replay")
	default:
		panic(fmt.Sprintf("not register msg type, msgType:%v, msg:%v", msg.ProtoReflect().Descriptor().FullName(), msg))
	}
}

func main() {
	logger, logCloser := grain.NewLogger("./test.log", slog.LevelInfo)
	defer logCloser.Close()
	system, err := grain.NewSystem("pubsub_cluster", grain.WithLogger(logger),
		grain.WithVersion("0.0.1"), grain.WithEtcdEndpoints("127.0.0.1:2379"),
		grain.WithAskTimeout(time.Second*100),
		grain.WithKind("player", func() grain.Actor { return &PlayerActor{} }))
	if err != nil {
		panic(err)
	}
	system.Logger().Warn("system starting")
	if err = system.Start(context.Background()); err != nil {
		panic(err)
	}
	system.Logger().Warn("system started successfully")
	// create a cluster actor
	player, err := system.ClusterRef("player", "cluster_player")
	if err != nil {
		panic(err)
	}
	_, err = grain.Ask[*testpb.HelloReply](context.Background(), player, &testpb.HelloAsk{Name: "xxx"})
	if err != nil {
		panic(err)
	}
	//create a local actor
	if _, err := system.SpawnNamed(func() grain.Actor { return &PlayerActor{} }, "local_player"); err != nil {
		panic(err)
	}

	times := 0
	for {
		time.Sleep(time.Second)
		system.PublishLocal(&testpb.Hello{Name: "local:zzzzzz:times:" + strconv.Itoa(times)}) //actor can recv
		system.Logger().Info("publish local", "times", times)
		if times++; times == shared.PublishTimes {
			break
		}
	}

	//run wait
	signals, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	select {
	case <-signals.Done():
	case <-system.Done():
	}
	if err := system.Shutdown(context.Background()); err != nil {
		panic(err)
	}
	system.Logger().Warn("system stopped successfully")
}
