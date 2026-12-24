# Grain[[中文文档]](https://github.com/chenxyzl/grain/tree/main//README_ZH.md)

[Architecture diagrams (Chinese)](docs/architecture.md)

- default distributed actor framework.
- easy to use. (only etcd needs to be provided)
- highly scalable.
- fast. (run examples/benchmark_test/actor_test)
- support reentrant ask. (an actor can Ask while handling a message, even in an a->b->a cycle, without deadlock; the actor stays single-threaded)
- support publish/subscribe(local and cluster)
- support schedule

# Requirements
- Go >= 1.27 (required by the generic method `BaseActor.Ask[T]`)
- an etcd cluster (used for member discovery / cluster addressing)

# Install
Use Go 1.27 with a local checkout. The workspace links the library and example modules.

# Messaging APIs at a glance
- `ref.Tell(msg)` — fire-and-forget send to an actor (method on concrete `*ActorRef`; nil-safe).
- `x.Self()` — inside an actor, its own `*ActorRef`. Everything reference-shaped goes
  through it: `x.Self().Tell(m)`, `x.Self().ID()`. `BaseActor` provides default no-op
  `Started() error` and `PreStop()` hooks so stateless actors only need to implement `Receive(ctx Context)`.
- `ctx.Reply(msg)` — reply to the current request (inside `Receive`). `grain.Context`
  is a value type: zero-allocation on synchronous handlers and safe to copy by value
  across goroutines for deferred/async `Reply`/`ReplyError`/`Forward`. `ctx.Message()`
  still shares the underlying protobuf instance (`proto.Clone` before concurrent mutation),
  and async goroutines must not access actor state unsynchronized or call reentrant
  `BaseActor.Ask`/`AskContext`. For local Asks, `ctx.Sender()` may allocate a new `*ActorRef`
  per call — compare identity via `ID()` and cache in a local variable if reused.
- `x.Ask[T](target, msg)` / `x.AskContext[T](ctx, target, msg)` — **reentrant** blocking request/reply, usable from inside
  `Receive` (methods on `BaseActor`). While it waits, the actor yields its turn so
  other messages (including a reply looping back to itself) are processed, then
  resumes — no deadlock, still single-threaded. Returns `(T, error)`.
  `T` is the expected reply type and must be written explicitly, as it cannot be
  inferred from the arguments. When `ctx` has a deadline, it governs the wait; otherwise `WithAskTimeout` applies.
- `grain.Ask[T](ctx, target, msg)` — blocking request/reply for **non-actor**
  callers (e.g. `main`, a client). NOT reentrant — do not call from inside an
  actor's `Receive`/`Started`. Returns `(T, error)`. Honors `ctx`'s deadline when set (returning `context.DeadlineExceeded` on timeout); otherwise applies `WithAskTimeout` (returning `grain.ErrAskTimeout`).

Match failures with `errors.Is` against `grain.ErrActorNotFound`, `grain.ErrActorStopped`, `grain.ErrAskTimeout`, `grain.ErrMailboxOverflow`, `grain.ErrRemoteUnreachable`, `grain.ErrForwardHopLimit`, `grain.ErrSystemStopping`, `grain.ErrNilTarget`, or `grain.ErrNilMessage`. Use `ctx.ReplyError(err)` to reply with an error. Canceling an external Ask stops the wait. A delivered message may still execute.

> ⚠️ **`x.Ask` is only allowed while the actor is running** — from a normal handler.
> From `Started()` or `PreStop()` it sends nothing and returns
> `grain.ErrAskNotRunning` immediately. In `Started()` reentrancy is off (a
> handler must not run against half-initialized state) so the actor cannot answer
> incoming requests; in `PreStop()` blocking would re-enter the stop path. To Ask at
> startup, self-`Tell` from `Started()` and Ask when handling that message. `Tell` is
> unrestricted in every phase. See docs/reentrancy.md.

## Lifecycle

`NewSystem` validates options and returns `(*grain.System, error)`. Start each system once. The context passed to `Start(ctx)` only governs startup. Handle OS signals in the application and call `Shutdown(ctx)`. Multiple callers may wait concurrently. Cleanup continues after a caller times out. The system also initiates shutdown on fatal internal errors. After `Done()` closes, call `Shutdown` to read the final result.

`Spawn`, `SpawnNamed` and `ClusterRef` return `(*grain.ActorRef, error)`. Mailboxes require `1 <= initial <= max`. Return a non-nil error from `Started() error` to abort activation cleanly without calling `PreStop()`. `WatchNodeExtData(ctx, key, handler)` blocks and invokes callbacks serially on the caller's goroutine until cancellation or failure. `grain.NodePut` and `grain.NodeDelete` distinguish empty values from deletions.

# Config options
Passed to `NewSystem(clusterName, opts...)`.

| option | default | what it controls |
| --- | --- | --- |
| `WithEtcdEndpoints(urls...)` | required | etcd endpoints |
| `WithVersion(v)` | empty | node version |
| `WithEtcdRequestTimeout(d)` | `3s` | per-request etcd timeout |
| `WithKind(name, producer, opts...)` | — | registers a cluster actor kind |
| `WithAskTimeout(d)` | `3s` | how long a blocking `Ask` waits for its reply |
| `WithShutdownTimeout(d)` | `10s` | one budget for ordinary actors, another shared by late actors, event stream and writers |
| `WithGRPCListenAddr(addr)` | `":0"` | host:port the node's grpc server binds. When `WithGRPCAdvertiseAddr` is unset, also decides what peers dial: a specific host is advertised as given, a wildcard as the top inner IP (loopback if none). Default means kernel-assigned port, so two nodes can share a host |
| `WithGRPCAdvertiseAddr(addr)` | — | explicit host:port advertised to peers (for NAT / container port mapping; port `0` adopts the bound port) |
| `WithGRPCServerOptions(...)` | — | appends server options for the inbound gRPC server (e.g. TLS credentials, `MaxRecvMsgSize`, keepalive) |
| `WithEtcdLeaseTTL(d)` | `10s` | Positive whole seconds only. TTL of the lease this node's member key hangs off — the worst-case window in which peers keep routing to a node that died without unregistering |
| `WithEtcdDialTimeout(d)` | `10s` | bounds the initial etcd connect and the lease revoke on shutdown |
| `WithEtcdTLS(cfg)` / `WithEtcdAuth(u, p)` | — | configures TLS and username/password authentication for the etcd client |
| `WithWriteStreamMailboxMaxSize(n)` | `16384` | max mailbox capacity per outbound peer `write_stream` actor |
| `WithClusterRegisterRetry(n, d)` | `3, 100ms` | max attempts and initial exponential backoff when acquiring a cluster grain activation lock |
| `WithGRPCDialOptions(...)` | insecure creds | **appends** dial options for outbound peer streams |
| `WithGRPCCallOptions(...)` | — | appends call options for outbound peer streams |
| `WithLogger(l)` | `slog.Default()`, read at `Start(ctx)` | the logger the system, the cluster provider and every actor derive from. |
| `WithDeadLetter(h)` | log at WARN | handler for undeliverable messages (mailbox overflow, send to a stopped actor). Runs on the sender's goroutine — keep it fast |

Actor options include `WithMailboxSize`, `WithMailboxMaxSize`, `WithStopFirst`, `WithKindName`, and `WithIdleTimeout(d)` for automatic idle passivation (measured with a monotonic clock and following normal `Poison` semantics; actor-scoped `BaseActor` timers are canceled on passivation — use `System.ScheduleOnce`/`ScheduleRepeated` for cross-activation timers). Runtime inspection is available via `System.Addr()`, `System.NodeID()`, `Members()`, `ActorCount()`, `PendingAskCount()`, and `LookupNodeExtData(ctx, subKey)` / `SetNodeExtData(ctx, subKey, val)` / `RemoveNodeExtData(ctx, subKey)`.

Use `logger, logCloser := grain.NewLogger("./game.log", slog.LevelInfo)` with `grain.WithLogger(logger)` (and `defer logCloser.Close()`) to rotate logs for one system without leaking file descriptors.

Local actors default to `local`. Use `WithKindName("player")` for a custom kind. Explicitly specifying `local`, `system`, `reply` or `write_stream` returns `grain.ErrInvalidName`. Register cluster kinds with `WithKind`.

`Start` waits for RPC, membership and event subscription watches to initialize. On failure it rolls back resources and returns an error. Applications should report that error and exit. If either the membership or event watch drops, the system reloads its snapshot and re-establishes the watch, shutting down if recovery fails. `WatchNodeExtData` matches a complete subkey (empty key selects all subkeys) and populates `Key`, `SubKey`, `NodeID`, and `Value`.

# Example:

## Quick start

Start etcd locally and run `go run ./hello_first` from `examples/`. See [HelloActor](examples/share_actor/hello_actor.go) for the actor implementation. For the cluster example run the [server](examples/hello_cluster/server/main.go) and [client](examples/hello_cluster/client/main.go) separately.

```go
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
```

## examples/hello_reentry (reentrant ask)
warning: running etcd first

An actor may `x.Ask[T]` another actor while handling a message. If the callee asks
back (a -> b -> a), it does NOT deadlock: while `A` waits, it yields its turn so a
successor drainer processes the message `B` sends back to `A`; once the reply
arrives, `A` resumes. The actor is always single-threaded.
``` go
func (x *HelloActorA) Receive(ctx grain.Context) {
switch ctx.Message().(type) {
case *testpb.HelloAskB2A:
// A is being asked by B while A itself is blocked in x.Ask(B) — reentrancy
ctx.Reply(&testpb.HelloReplyB2A{Name: "HelloReplyB2A"})
}
}

func (x *HelloActorB) Receive(ctx grain.Context) {
switch ctx.Message().(type) {
case *testpb.HelloAskA2B:
// reentrant ask back to A; does not deadlock
reply, err := x.Ask[*testpb.HelloReplyB2A](helloActorA, &testpb.HelloAskB2A{Name: "HelloAskB2A"})
_ = reply; _ = err
ctx.Reply(&testpb.HelloReplyA2B{Name: "HelloReplyA2B"})
}
}
```
> `x.Ask[T](...)` (on `BaseActor`, callable inside `Receive`) is the reentrant form.
> See docs/reentrancy.md for how the scheduler and execution-permission protocol works.

## examples/pubsub

`System.Subscribe` binds to an actor ID. A replacement at the same address inherits subscriptions. Call `System.Unsubscribe` in `PreStop` to request cleanup when the activation stops. The event stream processes this asynchronously.

- subscribe event  
$system.Subscribe(ref *ActorRef, message proto.Message)
- publish local event  
$system.PublishLocal(message proto.Message)
- publish cluster event  
$system.PublishGlobal(message proto.Message)
- unsubscribe event  
$system.Unsubscribe(ref *ActorRef, message proto.Message)

## examples/schedule

Actor schedules end with their activation. Jobs created through `system.ScheduleOnce` / `system.ScheduleRepeated` end with the system. Both scheduling methods return `(context.CancelFunc, error)`. Check the error before using the cancel function, which is nil on failure. Repeated jobs require a positive interval. See the [schedule example](examples/schedule/main.go).

> ⚠️ **The scheduled message is delivered as-is, never copied.** `ScheduleRepeated`
> hands the target the *same* instance on every tick, and the caller keeps its own
> reference — so a field your handler writes is still set on the next tick, and for a
> **remote** target a concurrent write races with the marshal on the write-stream
> goroutine. Either schedule a fieldless trigger and build the real message in the
> handler, or `proto.Clone` before mutating.


## More examples
for more examples, please read grain/examples

## Benchmark
> requires a local etcd on 127.0.0.1:2379 (the benchmark's NewSystem connects there).

build benchmark exec (`CGO_ENABLED=0` for a static, cross-compiled binary)
``` bash
  cd examples/benchmark_test/actor_test
  CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go test -c -o bench-windows-amd64.exe .
```
run (the compiled test binary uses `-test.` prefixed flags; `-test.run=none` skips
normal tests so only benchmarks run)
``` cmd
  bench-windows-amd64.exe -test.run=none -test.bench=. -test.benchmem
```
result
``` benchmark result
goos: windows
goarch: amd64
pkg: examples/benchmark_test/actor_test
cpu: Intel(R) Core(TM) i7-10700KF CPU @ 3.80GHz
BenchmarkSendOne-32             10397324               116.7 ns/op             1 B/op          0 allocs/op
BenchmarkSendMore-32            33731840                33.53 ns/op            1 B/op          0 allocs/op
BenchmarkAskOne-32                987068              1290 ns/op              16 B/op          1 allocs/op
BenchmarkAskMore-32              9222709               133.8 ns/op            16 B/op          0 allocs/op
PASS
```
## On-demand mailbox scheduling

A drainer handles consecutive messages directly and exits when the mailbox is
empty. Only a reentrant Ask hands draining to a successor; there is no separate
per-message scheduler/worker exchange or idle-timeout setting. Actor state and
lifecycle survive drainer restarts.

`BaseActor.Ask` rejects child-goroutine and wrong-actor calls with
`grain.ErrAskInvalidContext`. New Asks after shutdown closes registration
return `grain.ErrSystemStopping`. Admission closes before PreStop, so messages
sent during cleanup immediately become stopped dead letters.

Execution identity uses an actor-local owner ID and execution pointer, validated
with ordinary `routine.Goid()`, without a global scope map. It works inside pprof.Do;
no routinex compiler is required. See [execution semantics](docs/reentrancy.md)
and [scheduler measurements](docs/scheduler-performance.md).


## Integration tests

Run `GRAIN_TEST_ETCD=127.0.0.1:2379 go test -race ./...` against a test instance of etcd from the root and again from `examples/`. Tests requiring etcd skip when the variable is unset.
