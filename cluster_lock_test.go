package grain

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/chenxyzl/grain/internal/ringbuffer"
)

var errFakeRegister = errors.New("fake: etcd said no")

func newTestProcessorWithOpts(sys *System, r Actor, mailbox int, opts actorOptions) *processorMailBox {
	p := &processorMailBox{
		system:   sys,
		mailbox:  ringbuffer.New[Context](int64(mailbox), int64(mailbox)*1024),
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

// nodeCfg is a config as it looks on a node hosting kind "player" at addr.
func nodeCfg(addr string) *config {
	c := newConfig("c", "v", nil)
	c.state.Address = addr
	c.state.Kinds = []string{"player"}
	return c
}

func newClusterLockSystem(addr string, prov clusterProvider) *System {
	s := newFakeSys()
	s.config = nodeCfg(addr)
	s.addr = addr
	s.clusterProvider = prov
	return s
}

// Single activation: the create-only txn means two nodes racing the same grain cannot both win.
func TestGrainRegistrationIsExclusive(t *testing.T) {
	prov := newTxnProvider()
	sysA := newClusterLockSystem("10.0.0.1:5000", prov)
	sysB := newClusterLockSystem("10.0.0.2:5000", prov)
	refA := newClusterActorRef("player", "123", sysA)
	refB := newClusterActorRef("player", "123", sysB)

	if acquired, err := sysA.registerClusterActor(refA); err != nil || !acquired {
		t.Fatalf("node A must win the registration: acquired=%v err=%v", acquired, err)
	}
	if acquired, err := sysB.registerClusterActor(refB); err == nil || acquired {
		t.Fatal("node B must LOSE while A holds the grain — this txn is the only thing " +
			"keeping a cluster grain single-activation")
	}
}

// The lock value must be the owning node's address, since removeTxn compares against it. A
// cluster ref has no "@addr", so anything ref-derived is "" on every node and matches always.
func TestGrainLockValueIdentifiesTheOwner(t *testing.T) {
	prov := newTxnProvider()
	sysA := newClusterLockSystem("10.0.0.1:5000", prov)
	ref := newClusterActorRef("player", "123", sysA)

	if acquired, err := sysA.registerClusterActor(ref); err != nil || !acquired {
		t.Fatalf("register: acquired=%v err=%v", acquired, err)
	}
	if got := prov.kv[sysA.config.getActorRegisterName(ref)]; got != "10.0.0.1:5000" {
		t.Errorf("lock value = %q, want the owning node's address; %q would make "+
			"removeTxn's compare-and-delete match any node", got, "")
	}
}

// A node that lost the race must never delete the winner's lock; otherwise the grain is
// unlocked in etcd while still hosted, and a second activation runs the same grain twice.
func TestLoserCannotDeleteWinnersGrainLock(t *testing.T) {
	prov := newTxnProvider()
	sysA := newClusterLockSystem("10.0.0.1:5000", prov)
	sysB := newClusterLockSystem("10.0.0.2:5000", prov)
	refA := newClusterActorRef("player", "123", sysA)
	refB := newClusterActorRef("player", "123", sysB)
	key := sysA.config.getActorRegisterName(refA)

	if _, err := sysA.registerClusterActor(refA); err != nil {
		t.Fatalf("node A register: %v", err)
	}
	if _, err := sysB.registerClusterActor(refB); err == nil {
		t.Fatal("node B should have lost the race")
	}
	// even if the loser attempts an unregister, the value mismatch must refuse the delete
	_ = sysB.unregisterClusterActor(refB)

	if _, held := prov.kv[key]; !held {
		t.Fatalf("node B deleted node A's grain lock (%q is gone). A still hosts the "+
			"actor, so the grain is now unlocked and a second activation elsewhere "+
			"would succeed — the same grain would run twice", key)
	}
	// and the owner can still release its own lock
	if err := sysA.unregisterClusterActor(refA); err != nil {
		t.Errorf("the owning node must still be able to unregister: %v", err)
	}
	if _, held := prov.kv[key]; held {
		t.Error("owner's unregister did not release the lock")
	}
}

// A failed registration must not unregister: `clusterRegistrationOwned` gates stop()'s unregister
// the way actorStarted gates PreStop, so a transient etcd error cannot release a lock never held.
func TestFailedRegistrationSkipsUnregister(t *testing.T) {
	var unregisterCalls atomic.Int32
	prov := &callbackTxnProvider{
		onSet: func(string, string) (bool, error) { return false, errFakeRegister },
		onRemove: func(string, string) (bool, error) {
			unregisterCalls.Add(1)
			return true, nil
		},
	}
	sys := newClusterLockSystem("10.0.0.1:5000", prov)
	sys.config.clusterRegisterAttempts = 1
	sys.logger.Store(discardLogger())

	ref := newClusterActorRef("player", "123", sys)
	opts := newOpts(func() Actor { return &replier{} }, withOptsClusterSelf(ref))

	p := newTestProcessorWithOpts(sys, &replier{}, 8, opts)
	p.init()
	waitFor(t, func() bool { return p.lifecycleIs(actorStopped) },
		"a failed cluster registration must stop the actor")

	if got := unregisterCalls.Load(); got != 0 {
		t.Errorf("unregister ran %d times after a FAILED registration; it must not touch "+
			"a lock this actor never acquired", got)
	}
}

// The gate must not suppress the unregister on the normal path, or every stopped grain leaves
// a stale lock until the node's lease expires.
func TestSuccessfulRegistrationDoesUnregister(t *testing.T) {
	var unregisterCalls atomic.Int32
	prov := &callbackTxnProvider{
		onSet: func(string, string) (bool, error) { return true, nil },
		onRemove: func(string, string) (bool, error) {
			unregisterCalls.Add(1)
			return true, nil
		},
	}
	sys := newClusterLockSystem("10.0.0.1:5000", prov)

	ref := newClusterActorRef("player", "456", sys)
	opts := newOpts(func() Actor { return &replier{} }, withOptsClusterSelf(ref))

	p := newTestProcessorWithOpts(sys, &replier{}, 8, opts)
	p.init()
	p.poison()
	waitFor(t, func() bool { return p.lifecycleIs(actorStopped) }, "poison must stop the actor")

	if got := unregisterCalls.Load(); got != 1 {
		t.Errorf("unregister ran %d times, want exactly 1 on the normal stop path", got)
	}
}
