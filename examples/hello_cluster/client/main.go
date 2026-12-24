package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"examples/testpb"

	"github.com/chenxyzl/grain"
)

func main() {
	logger, logCloser := grain.NewLogger("./test.log", slog.LevelInfo)
	defer logCloser.Close()
	system, err := grain.NewSystem("hello_cluster", grain.WithLogger(logger),
		grain.WithVersion("0.0.1"), grain.WithEtcdEndpoints("127.0.0.1:2379"),
		grain.WithAskTimeout(time.Second*1))
	if err != nil {
		panic(err)
	}
	system.Logger().Warn("system starting")
	if err = system.Start(context.Background()); err != nil {
		panic(err)
	}
	system.Logger().Warn("system started successfully")
	actorRef, err := system.ClusterRef("player", "123456")
	if err != nil {
		panic(err)
	}

	c := time.NewTicker(3 * time.Second)
	go func() {
		times := 0
		for {
			select {
			case <-system.Done():
				return
			case <-c.C:
			}
			times++
			actorRef.Tell(&testpb.Hello{Name: "hello tell, times:" + strconv.Itoa(times)})
			system.Logger().Info("ask: ", "target", actorRef)
			reply, err := grain.Ask[*testpb.HelloReply](context.Background(), actorRef, &testpb.HelloAsk{Name: "xxx, times:" + strconv.Itoa(times)})
			if err != nil {
				system.Logger().Error(err.Error())
			}
			system.Logger().Info("reply:", "message", reply)
		}
	}()

	//wait ctrl+c
	defer c.Stop()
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
