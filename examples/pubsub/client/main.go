package main

import (
	"context"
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

func main() {
	logger, logCloser := grain.NewLogger("./test.log", slog.LevelInfo)
	defer logCloser.Close()
	system, err := grain.NewSystem("pubsub_cluster", grain.WithLogger(logger),
		grain.WithVersion("0.0.1"), grain.WithEtcdEndpoints("127.0.0.1:2379"),
		grain.WithAskTimeout(time.Second*100))
	if err != nil {
		panic(err)
	}
	system.Logger().Warn("system starting")
	if err = system.Start(context.Background()); err != nil {
		panic(err)
	}
	system.Logger().Warn("system started successfully")

	times := 0
	for {
		time.Sleep(time.Second)
		system.PublishGlobal(&testpb.Hello{Name: "global:xxxxx:times:" + strconv.Itoa(times)}) //actor can recv
		system.PublishLocal(&testpb.Hello{Name: "global:yyyyy:times:" + strconv.Itoa(times)})  //actor can't recv
		system.Logger().Info("publish global", "times", times)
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
