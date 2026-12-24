package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"examples/testpb"

	"github.com/chenxyzl/grain"
)

func main() {
	//warning: etcd url
	logger, logCloser := grain.NewLogger("./test.log", slog.LevelInfo)
	defer logCloser.Close()
	system, err := grain.NewSystem("hello_reentry", grain.WithLogger(logger),
		grain.WithVersion("0.0.1"), grain.WithEtcdEndpoints("127.0.0.1:2379"))
	if err != nil {
		panic(err)
	}
	if err = system.Start(context.Background()); err != nil {
		panic(err)
	}
	//b first: HelloActorA's handler asks helloActorB
	helloActorB, err = system.Spawn(func() grain.Actor { return &HelloActorB{} })
	if err != nil {
		panic(err)
	}
	helloActorA, err = system.Spawn(func() grain.Actor { return &HelloActorA{} })
	if err != nil {
		panic(err)
	}
	helloActorA.Tell(&testpb.Hello{Name: "hello tell"})
	helloActorB.Tell(&testpb.Hello{Name: "hello tell"})
	//waiting ctrl+c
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
