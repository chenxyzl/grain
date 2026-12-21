package grain

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/message"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func TestForeignClusterRefBindsLocalActivation(t *testing.T) {
	local, peer := newTestSystem(t), newTestSystem(t)
	defer local.stopActors()
	peer.addr = "peer:1234"
	started := make(chan *schedulerTestActor, 1)
	local.config.kinds["player"] = kindConfig{producer: func() Actor {
		a := &schedulerTestActor{}
		a.onStart = func() { started <- a }
		return a
	}}
	target, err := peer.ClusterRef("player", "one")
	if err != nil {
		t.Fatal(err)
	}
	cancel, err := local.ScheduleOnce(target, 0, &message.Subscribe{})
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	a := receiveTestValue(t, started)
	if a.System() != local || a.Self().ownerSystem() != local || a.Self().ID() != target.ID() || local.registry.lookup(target.ID()) == nil {
		t.Fatal("activation is not owned by its registry's system")
	}
	if target.ownerSystem() != peer {
		t.Fatal("modified caller's reference")
	}
}

func TestFailedStartRemainsRegisteredThroughDeadLetters(t *testing.T) {
	s := newFakeSys()
	s.logger.Store(discardLogger())
	entered, release := make(chan struct{}), make(chan struct{})
	s.config.deadLetterHandler = func(DeadLetter) { close(entered); <-release }
	p := newTestProcessor(s, &schedulerTestActor{onStart: func() { panic("startup failed") }}, 8)
	p.self().Tell(&message.Subscribe{})
	receiveTestValue(t, entered)
	if s.registry.lookup(p.self().ID()) != p {
		t.Error("unregistered during cleanup")
	}
	s.beginShutdown(nil)
	close(release)
	if err := s.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.registry.lookup(p.self().ID()) != nil {
		t.Fatal("failed actor retained")
	}
}

func TestExpiredLeaseCannotRemoveReplacementData(t *testing.T) {
	endpoint := os.Getenv("GRAIN_TEST_ETCD")
	if endpoint == "" {
		t.Skip("set GRAIN_TEST_ETCD to run integration test")
	}
	c, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := newConfig(fmt.Sprintf("ownership-%d", time.Now().UnixNano()), "1", nil)
	cfg.state.NodeId = 1
	newOwner := func() *providerEtcd {
		lease, err := c.Grant(ctx, 30)
		if err != nil {
			t.Fatal(err)
		}
		return &providerEtcd{client: c, config: cfg, leaseId: lease.ID}
	}
	event := cfg.getEventStreamWatchPath() + "test.Event/1"
	write := func(p *providerEtcd, v string) {
		if err := p.registerEventStream(ctx, event, v); err != nil {
			t.Fatal(err)
		}
		if err := p.setNodeExtData("k", v); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(p *providerEtcd) {
		if err := p.unregisterEventStream(ctx, event); err != nil {
			t.Fatal(err)
		}
		if err := p.removeNodeExtData("k"); err != nil {
			t.Fatal(err)
		}
	}
	old := newOwner()
	write(old, "old")
	if _, err := c.Revoke(ctx, old.leaseId); err != nil {
		t.Fatal(err)
	}
	current := newOwner()
	defer c.Revoke(ctx, current.leaseId)
	write(current, "new")
	remove(old)
	keys := []string{event, cfg.getMemberExtDataPath("k", 1)}
	for _, k := range keys {
		r, err := c.Get(ctx, k)
		if err != nil || len(r.Kvs) != 1 || string(r.Kvs[0].Value) != "new" {
			t.Errorf("replacement data lost at %s: %v", k, err)
		}
	}
	remove(current)
	for _, k := range keys {
		r, err := c.Get(ctx, k)
		if err != nil || r.Count != 0 {
			t.Errorf("owner cleanup failed at %s: %v", k, err)
		}
	}
}
