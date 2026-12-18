package grain

import (
	"errors"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/ringbuffer"
)

var errFakeRegister = errors.New("fake: etcd said no")

// newTestProcessorWithOpts is newTestProcessor with caller-supplied actorOptions, so a test can
// inject its own registerToCluster / unRegisterFromCluster and a cluster self-ref.
func newTestProcessorWithOpts(sys *System, r Actor, mailbox int, opts actorOptions) *processorMailBox {
	p := &processorMailBox{
		system:  sys,
		mailbox: ringbuffer.New[Context](int64(mailbox), int64(mailbox)*1024),

		receiver: r,
	}
	p.actorOptions = opts

	p.receiver._init(opts.selfRef)
	p.initializeScheduling()

	sys.registry.processes.Set(opts.selfRef.ID(), p)
	return p
}

func (x *processorMailBox) lifecycleIs(want actorLifecycle) bool {
	// Observe under the permit without publishing test code as an actor execution.
	<-x.scheduler.executionGate.executionPermit
	defer func() { x.scheduler.executionGate.executionPermit <- struct{}{} }()
	return x.lifecycle.lifecycleState == want
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting: %s", what)
}

// txnProvider implements only the two txn primitives with etcd's real semantics: setTxn is
// create-only, removeTxn is compare-value-then-delete. Anything else hits the nil clusterProvider.
type txnProvider struct {
	clusterProvider
	kv map[string]string
}

func newTxnProvider() *txnProvider { return &txnProvider{kv: map[string]string{}} }

func (f *txnProvider) setTxn(key, val string) (bool, error) {
	if _, exists := f.kv[key]; exists {
		return false, nil
	}
	f.kv[key] = val
	return true, nil
}

func (f *txnProvider) removeTxn(key, val string) (bool, error) {
	if cur, exists := f.kv[key]; !exists || cur != val {
		return false, nil
	}
	delete(f.kv, key)
	return true, nil
}

// nodeCfg is a config as it looks on a node hosting kind "player" at addr.
func nodeCfg(addr string) *config {
	c := newConfig("c", "v", nil)
	c.state.Address = addr
	c.state.Kinds = []string{"player"}
	return c
}

// Single activation: the create-only txn means two nodes racing the same grain cannot both win.
func TestGrainRegistrationIsExclusive(t *testing.T) {
	prov := newTxnProvider()
	nodeA, nodeB := nodeCfg("10.0.0.1:5000"), nodeCfg("10.0.0.2:5000")
	ref := newClusterActorRef("player", "123", nil)

	if err := defaultRegisterToCluster(prov, nodeA, ref); err != nil {
		t.Fatalf("node A must win the registration: %v", err)
	}
	if err := defaultRegisterToCluster(prov, nodeB, ref); err == nil {
		t.Fatal("node B must LOSE while A holds the grain — this txn is the only thing " +
			"keeping a cluster grain single-activation")
	}
}

// The lock value must be the owning node's address, since removeTxn compares against it. A
// cluster ref has no "@addr", so anything ref-derived is "" on every node and matches always.
func TestGrainLockValueIdentifiesTheOwner(t *testing.T) {
	prov := newTxnProvider()
	nodeA := nodeCfg("10.0.0.1:5000")
	ref := newClusterActorRef("player", "123", nil)

	if err := defaultRegisterToCluster(prov, nodeA, ref); err != nil {
		t.Fatalf("register: %v", err)
	}
	if got := prov.kv[nodeA.getActorRegisterName(ref)]; got != "10.0.0.1:5000" {
		t.Errorf("lock value = %q, want the owning node's address; %q would make "+
			"removeTxn's compare-and-delete match any node", got, "")
	}
}

// A node that lost the race must never delete the winner's lock; otherwise the grain is
// unlocked in etcd while still hosted, and a second activation runs the same grain twice.
func TestLoserCannotDeleteWinnersGrainLock(t *testing.T) {
	prov := newTxnProvider()
	nodeA, nodeB := nodeCfg("10.0.0.1:5000"), nodeCfg("10.0.0.2:5000")
	ref := newClusterActorRef("player", "123", nil)
	key := nodeA.getActorRegisterName(ref)

	if err := defaultRegisterToCluster(prov, nodeA, ref); err != nil {
		t.Fatalf("node A register: %v", err)
	}
	if err := defaultRegisterToCluster(prov, nodeB, ref); err == nil {
		t.Fatal("node B should have lost the race")
	}
	// even if the loser attempts an unregister, the value mismatch must refuse the delete
	_ = defaultUnregisterFromCluster(prov, nodeB, ref)

	if _, held := prov.kv[key]; !held {
		t.Fatalf("node B deleted node A's grain lock (%q is gone). A still hosts the "+
			"actor, so the grain is now unlocked and a second activation elsewhere "+
			"would succeed — the same grain would run twice", key)
	}
	// and the owner can still release its own lock
	if err := defaultUnregisterFromCluster(prov, nodeA, ref); err != nil {
		t.Errorf("the owning node must still be able to unregister: %v", err)
	}
	if _, held := prov.kv[key]; held {
		t.Error("owner's unregister did not release the lock")
	}
}

// A failed registration must not unregister: `registered` gates stop()'s unregister the way
// lifeStarted gates PreStop, so a transient etcd error cannot release a lock never held.
func TestFailedRegistrationSkipsUnregister(t *testing.T) {
	sys := newFakeSys()
	sys.config = nodeCfg("10.0.0.1:5000")

	var unregisterCalls int
	ref := newClusterActorRef("player", "123", sys)
	opts := newOpts(func() Actor { return &replier{} }, withOptsClusterSelf(ref))
	opts.registerToCluster = func(activationRegistry, *config, ActorRef) error {
		return errFakeRegister
	}
	opts.unRegisterFromCluster = func(activationRegistry, *config, ActorRef) error {
		unregisterCalls++
		return nil
	}

	p := newTestProcessorWithOpts(sys, &replier{}, 8, opts)
	p.init()
	waitFor(t, func() bool { return p.lifecycleIs(actorStopped) },
		"a failed cluster registration must stop the actor")

	if unregisterCalls != 0 {
		t.Errorf("unregister ran %d times after a FAILED registration; it must not touch "+
			"a lock this actor never acquired", unregisterCalls)
	}
}

// The gate must not suppress the unregister on the normal path, or every stopped grain leaves
// a stale lock until the node's lease expires.
func TestSuccessfulRegistrationDoesUnregister(t *testing.T) {
	sys := newFakeSys()
	sys.config = nodeCfg("10.0.0.1:5000")

	var unregisterCalls int
	ref := newClusterActorRef("player", "456", sys)
	opts := newOpts(func() Actor { return &replier{} }, withOptsClusterSelf(ref))
	opts.registerToCluster = func(activationRegistry, *config, ActorRef) error { return nil }
	opts.unRegisterFromCluster = func(activationRegistry, *config, ActorRef) error {
		unregisterCalls++
		return nil
	}

	p := newTestProcessorWithOpts(sys, &replier{}, 8, opts)
	p.init()
	p.poison()
	waitFor(t, func() bool { return p.lifecycleIs(actorStopped) }, "poison must stop the actor")

	if unregisterCalls != 1 {
		t.Errorf("unregister ran %d times, want exactly 1 on the normal stop path",
			unregisterCalls)
	}
}
