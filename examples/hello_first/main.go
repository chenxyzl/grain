package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"examples/share_actor"
	"examples/testpb"

	"github.com/chenxyzl/grain"
)

func main() {

	system, err := grain.NewSystem("hello_first", grain.WithVersion("0.0.1"), grain.WithEtcdEndpoints("127.0.0.1:2379"))
	if err != nil {
		panic(err)
	}
	if err = system.Start(context.Background()); err != nil {
		panic(err)
	}

	actorRef, err := system.Spawn(func() grain.Actor { return &share_actor.HelloActor{} })
	if err != nil {
		panic(err)
	}
	actorRef.Tell(&testpb.Hello{Name: "hello tell"})
	reply, err := grain.Ask[*testpb.HelloReply](context.Background(), actorRef, &testpb.HelloAsk{Name: "hello ask"})
	if err != nil {
		panic(err)
	}
	system.Logger().Info("reply:", "message", reply)

	signals, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	select {
	case <-signals.Done():
	case <-system.Done():
	}
	if err := system.Shutdown(context.Background()); err != nil {
		panic(err)
	}
}
