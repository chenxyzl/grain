package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"examples/share_actor"

	"github.com/chenxyzl/grain"
)

func main() {
	logger, logCloser := grain.NewLogger("./test.log", slog.LevelInfo)
	defer logCloser.Close()
	system, err := grain.NewSystem("hello_cluster", grain.WithLogger(logger),
		grain.WithVersion("0.0.1"), grain.WithEtcdEndpoints("127.0.0.1:2379"),
		grain.WithKind("player", func() grain.Actor { return &share_actor.HelloActor{} }))
	if err != nil {
		panic(err)
	}
	system.Logger().Warn("system starting")
	if err = system.Start(context.Background()); err != nil {
		panic(err)
	}
	system.Logger().Warn("system started successfully")
	//wait ctrl+c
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
