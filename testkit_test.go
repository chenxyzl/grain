package grain

import (
	"bytes"
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/ringbuffer"
	"github.com/chenxyzl/grain/internal/testutil"
	"github.com/chenxyzl/grain/internal/uuid"
	"google.golang.org/protobuf/proto"
)

func discardLogger() *slog.Logger                             { return testutil.DiscardLogger() }
func newBufLogger(buf *bytes.Buffer, tag string) *slog.Logger { return testutil.BufLogger(buf, tag) }
func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	testutil.WaitFor(t, cond, what)
}
func receiveTestValue[T any](t *testing.T, values <-chan T) T {
	t.Helper()
	return testutil.Receive(t, values)
}

// White-box test-only helpers on internal types (kept strictly in *_test.go, never in production code).

func (l *systemLifecycle) setPhase(next systemPhase) {
	l.mu.Lock()
	l.setPhaseLocked(next)
	l.mu.Unlock()
}

func (x *System) stopActors() bool {
	_, allDrained := x.drainAllActors()
	return allDrained
}

func (p *pendingRequests) has(snId uint64) bool {
	s := p.shard(snId)
	s.mu.Lock()
	_, ok := s.replies[snId]
	s.mu.Unlock()
	return ok
}

func (x *eventStream) pendingSyncCount() int {
	x.syncMu.Lock()
	n := len(x.pendingEventSync)
	x.syncMu.Unlock()
	return n
}

func startTimer(initial, interval time.Duration, fn func()) context.CancelFunc {
	if interval <= 0 {
		panic(ErrInvalidInterval)
	}
	cancel, _ := new(timerGroup).schedule(initial, interval, fn)
	return cancel
}

func fnv32aTwo(a, b string) uint32 {
	return fnv32aAdd(fnv32aStart(a), b)
}

func resolveClusterAddress(clusterNodes []nodeState, kind string, name string) string {
	gen := newRoutingGeneration(1, clusterNodes)
	return resolveAddressFromAddrs(gen.byKind[kind], name)
}

func newContext(target *ActorRef, sender *ActorRef, message proto.Message, msgSnId uint64, system *System) Context {
	return Context{
		mailboxEntry: mailboxEntry{
			target:  target,
			sender:  sender,
			msgSnId: msgSnId,
			message: message,
		},
		system: system,
	}
}

func (x *System) tellWithSender(target *ActorRef, msg proto.Message, sender *ActorRef, msgSnId uint64) {
	x.tellEnvelope(mailboxEntry{target: target, sender: sender, msgSnId: msgSnId, message: msg})
}

func testEntry(target, sender *ActorRef, msg proto.Message, snId uint64) mailboxEntry {
	return mailboxEntry{target: target, sender: sender, msgSnId: snId, message: msg}
}

func withOptsDirectSelf(name string, address string, system *System) ActorOption {
	return func(opts *actorOptions) error {
		opts.selfRef = newDirectActorRef(opts.kind, name, address, system)
		return nil
	}
}

func withOptsClusterSelf(actorRef *ActorRef) ActorOption {
	return func(opts *actorOptions) error {
		opts.selfRef = actorRef
		opts.kind = opts.selfRef.Kind()
		return nil
	}
}

func newStubProcessor(ref *ActorRef) *processorMailBox {
	return &processorMailBox{actorOptions: actorOptions{selfRef: ref}}
}

// captureActor records every delivered Context without opening a network stream.
type captureActor struct {
	BaseActor
	sent chan Context
}

func (a *captureActor) Receive(ctx Context) { a.sent <- ctx }

type capturedRoute struct {
	proc *processorMailBox
	sent chan Context
}

func captureRoute(sys *System, ref *ActorRef) *capturedRoute {
	sent := make(chan Context, 8)
	act := &captureActor{sent: sent}
	opts, err := newOpts(func() Actor { return act })
	if err != nil {
		panic(err)
	}
	opts.selfRef = ref
	opts.kind = ref.Kind()
	proc := &processorMailBox{
		actorOptions: opts,
		system:       sys,
		mailbox:      ringbuffer.New[mailboxEntry](8, 4096),
		receiver:     act,
	}
	proc.initializeScheduling()
	sys.registry.processes.Set(ref.ID(), proc)
	proc.init()
	return &capturedRoute{proc: proc, sent: sent}
}

// fakeProvider implements node-set queries and no-op stop for unit tests without etcd.
type fakeProvider struct {
	clusterProvider
	nodes []nodeState
}

func (f *fakeProvider) nodeSnapshot() ([]nodeState, int64) { return f.nodes, 1 }
func (f *fakeProvider) nodesVersion() int64                { return 1 }
func (f *fakeProvider) setTxn(string, string) (bool, error) {
	return true, nil
}
func (f *fakeProvider) removeTxn(string, string) (bool, error) {
	return true, nil
}
func (f *fakeProvider) stop(bool) {}

// newTestSystem builds a real *System on a fakeProvider: envelope and routing paths, no etcd.
func newTestSystem(t *testing.T) *System { return newTestSystemTB(t) }

// newTestSystemTB is the testing.TB form, so benchmarks can use it too.
func newTestSystemTB(t testing.TB) *System {
	t.Helper()
	ids, _ := uuid.NewUUID(1)
	sys := newSystem(newConfig("test", "0.0.1", []string{"127.0.0.1:2379"}))
	sys.addr = "10.10.108.145:50685"
	sys.ids = ids
	sys.lifecycle.setPhase(systemRunning)
	sys.clusterProvider = &fakeProvider{
		nodes: []nodeState{{NodeId: 1, Address: sys.addr, Kinds: []string{"player"}}},
	}
	return sys
}

func newFakeSys() *System {
	s := newSystem(newConfig("test", "1", nil, WithAskTimeout(5*time.Second)))
	s.lifecycle.setPhase(systemRunning)
	s.addr = "test"
	s.clusterProvider = &fakeProvider{}
	return s
}

// txnProvider implements create-only setTxn and compare-and-delete removeTxn.
type txnProvider struct {
	fakeProvider
	mu sync.Mutex
	kv map[string]string
}

func newTxnProvider() *txnProvider { return &txnProvider{kv: map[string]string{}} }

func (f *txnProvider) setTxn(key, val string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.kv[key]; exists {
		return false, nil
	}
	f.kv[key] = val
	return true, nil
}

func (f *txnProvider) removeTxn(key, val string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cur, exists := f.kv[key]; !exists || cur != val {
		return false, nil
	}
	delete(f.kv, key)
	return true, nil
}

// callbackTxnProvider lets tests observe or fail cluster lock registration/unregistration
// through the real clusterProvider boundary.
type callbackTxnProvider struct {
	fakeProvider
	onSet    func(key, val string) (bool, error)
	onRemove func(key, val string) (bool, error)
}

func (p *callbackTxnProvider) setTxn(key, val string) (bool, error) {
	if p.onSet != nil {
		return p.onSet(key, val)
	}
	return true, nil
}

func (p *callbackTxnProvider) removeTxn(key, val string) (bool, error) {
	if p.onRemove != nil {
		return p.onRemove(key, val)
	}
	return true, nil
}

// leaseRecorder records whether stop() was asked to revoke the lease.
type leaseRecorder struct {
	fakeProvider
	stopped atomic.Bool
	revoked atomic.Bool
}

func (r *leaseRecorder) stop(revokeLease bool) {
	r.revoked.Store(revokeLease)
	r.stopped.Store(true)
}

// eventStreamProvider stubs the subscription-registry calls eventStream makes.
type eventStreamProvider struct {
	fakeProvider
	mu   sync.Mutex
	keys map[string]string
}

func (p *eventStreamProvider) registerEventStream(ctx context.Context, path string, val string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.keys == nil {
		p.keys = map[string]string{}
	}
	p.keys[path] = val
	return nil
}

func (p *eventStreamProvider) unregisterEventStream(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.keys, path)
	return nil
}

func (p *eventStreamProvider) watchEventStream(context.Context, string, func(watchOp, string, []byte)) (context.CancelFunc, error) {
	return nil, nil
}

func (p *eventStreamProvider) has(path string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.keys[path]
	return ok
}
