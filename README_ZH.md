# Grain[[英文文档]](https://github.com/chenxyzl/grain/tree/main//README.md)

[框架图](docs/architecture.md) · [模块与生命周期](docs/lifecycle.md)

- 默认分布式actor模型.
- 使用简单. (只依赖etcd)
- 高度可扩展.
- 高性能. (测试运行 examples/benchmark_test/actor_test)
- actor支持请求重入. (actor 在处理消息时可再发起 Ask,即使 a->b->a 回环也不死锁;actor 始终单线程)
- 支持发布订阅(本地和全局)
- 支持schedule

# 环境要求
- Go >= 1.27 (泛型方法 `BaseActor.Ask[T]` 的要求)
- 一个 etcd 集群 (用于成员发现 / 集群寻址)

# 安装
使用 Go 1.27 打开本地仓库。`go.work` 已关联根模块和示例模块。

# 消息 API 速览
- `ref.Tell(msg)` — 向 actor 单向发送（fire-and-forget，具体类型 `*ActorRef` 上的方法，nil 安全）。
- `x.Self()` — 在 actor 内部取自己的 `*ActorRef`。所有「引用」性质的操作都经由它：`x.Self().Tell(m)`、`x.Self().ID()`。`BaseActor` 提供默认的空 `Started() error` 和 `PreStop()` 实现，无状态 actor 只需实现 `Receive(ctx Context)`。
- `ctx.Reply(msg)` — 在 `Receive` 内回复当前请求。`grain.Context` 是值类型：同步处理在栈上零分配，可按值保存或传入子协程做延迟/异步 `Reply`/`ReplyError`/`Forward`。注意 `ctx.Message()` 仍共享原 protobuf 对象（并发修改前请 `proto.Clone`），且异步协程不得无同步访问 Actor 状态或调用可重入的 `BaseActor.Ask`/`AskContext`。本地 Ask 的 `ctx.Sender()` 每次调用可能构造新的 `*ActorRef`，比较逻辑身份请用 `ID()`，多次使用请存局部变量。
- `x.Ask[T](target, msg)` / `x.AskContext[T](ctx, target, msg)` — **可重入**的阻塞式请求/应答,在 `Receive` 内使用
  (`BaseActor` 上的方法)。等待期间 actor 让出执行权,以便处理其它消息(包括回环
  给自己的应答),拿到回复后再恢复——不死锁,且仍单线程。返回
  `(T, error)`。`T` 是期望的应答类型,因无法从入参推导,必须显式写出。传入带 deadline 的 `ctx` 时以该截止时间为准，否则使用 `WithAskTimeout`。
- `grain.Ask[T](ctx, target, msg)` — 供**非 actor** 调用者(如 `main`、客户端)
  使用的阻塞式请求/应答。**不可重入**——不要在 actor 的 `Receive`/`Started` 里调。
  返回 `(T, error)`。若 `ctx` 自带 deadline 则优先遵循并在超时时返回 `context.DeadlineExceeded`；无 deadline 时使用 `WithAskTimeout` 并在超时时返回 `grain.ErrAskTimeout`。

用 `errors.Is` 匹配 `grain.ErrActorNotFound`、`grain.ErrActorStopped`、`grain.ErrAskTimeout`、`grain.ErrMailboxOverflow`、`grain.ErrRemoteUnreachable`、`grain.ErrForwardHopLimit`、`grain.ErrSystemStopping`、`grain.ErrNilTarget`、`grain.ErrNilMessage` 等哨兵错误。业务处理失败时可以调用 `ctx.ReplyError(err)`。外部 Ask 的 context 取消后会释放等待中的请求，已投递的消息仍可能执行。

> ⚠️ **`x.Ask` 只允许在 actor「运行中」时调用** —— 即普通 handler 里。在 `Started()`
> 或 `PreStop()` 里调用会什么都不发送、立即返回 `grain.ErrAskNotRunning` 错误。
> `Started()` 期间重入是关闭的(handler 不能跑在只初始化了一半的状态上),actor 无法
> 回应任何进来的请求;`PreStop()` 里阻塞会重入停止流程。若想启动即发起 Ask,请在
> `Started()` 里自投递一条消息,在处理该消息时再 Ask。`Tell` 在所有阶段都不受限制。
> 详见 docs/reentrancy.md。

## 生命周期

集群名必须非空且不能包含 `/`。`NewSystem` 校验参数并返回 `(*grain.System, error)`。每个实例只启动一次。`Start(ctx)` 的 context 只约束启动。应用自行监听进程信号，调用 `Shutdown(ctx)` 开始关闭。可以并发等待关闭，等待超时后清理仍会继续。`Done()` 在清理结束后关闭，内部故障也会触发关闭。再次调用 `Shutdown` 可获取最终错误。启动期间关闭会取消启动。排空超时时，业务处理函数可能在 `Done()` 关闭后继续执行。详见[模块与生命周期](docs/lifecycle.md)。

`Spawn`、`SpawnNamed` 和 `ClusterRef` 都返回 `(*grain.ActorRef, error)`。Actor 的邮箱容量必须满足 `1 <= initial <= max`。`Started() error` 返回非 nil error 时优雅中止激活且跳过 `PreStop()`。`WatchNodeExtData(ctx, key, handler)` 阻塞并在调用方协程串行回调，使用 `grain.NodePut` 和 `grain.NodeDelete` 区分写入空值和删除。可以取消 context 结束监听。

# 配置项
传给 `NewSystem(clusterName, opts...)`。

| 配置项 | 默认值 | 作用 |
| --- | --- | --- |
| `WithEtcdEndpoints(urls...)` | 必填 | etcd 地址 |
| `WithVersion(v)` | 空字符串 | 节点版本 |
| `WithEtcdRequestTimeout(d)` | `3s` | 单次 etcd 请求超时 |
| `WithKind(name, producer, opts...)` | — | 注册一个集群 actor kind |
| `WithAskTimeout(d)` | `3s` | 阻塞式 `Ask` 等待应答的时长 |
| `WithShutdownTimeout(d)` | `10s` | 普通 Actor 独享一份预算，延迟 Actor、事件流和写流共享第二份预算 |
| `WithGRPCListenAddr(addr)` | `":0"` | 本节点 grpc 监听的 host:port。未配置 `WithGRPCAdvertiseAddr` 时同时决定对端来连的地址: 显式指定的 host 原样对外公布,通配则公布首个内网 IP(没有内网网卡时回落到回环)。默认值表示端口由内核分配,因此同机可以起多个节点 |
| `WithGRPCAdvertiseAddr(addr)` | — | 显式指定向对端公布的 host:port（适用于 NAT / 容器端口映射；端口为 `0` 时自动复用实际监听端口） |
| `WithGRPCServerOptions(...)` | — | 追加本节点入站 gRPC 服务端选项（如 TLS 证书、`MaxRecvMsgSize`、keepalive） |
| `WithEtcdLeaseTTL(d)` | `10s` | 仅接受正整数秒。本节点 member key 所挂 lease 的 TTL —— 即节点崩溃(来不及注销)后对端仍会往这里路由的最坏时间窗 |
| `WithEtcdDialTimeout(d)` | `10s` | etcd 首次连接、以及关停时 revoke lease 的超时 |
| `WithEtcdTLS(cfg)` / `WithEtcdAuth(u, p)` | — | 配置 etcd 客户端 TLS 与账号密码认证 |
| `WithWriteStreamMailboxMaxSize(n)` | `16384` | 单个远程写流 Actor 的邮箱最大容量 |
| `WithClusterRegisterRetry(n, d)` | `3, 100ms` | 集群 Grain 抢占 etcd 激活锁的最大重试次数与初始指数退避 |
| `WithGRPCDialOptions(...)` | insecure creds | **追加**对外 peer 流的 dial 选项 |
| `WithGRPCCallOptions(...)` | — | 追加对外 peer 流的 call 选项 |
| `WithLogger(l)` | `slog.Default()`,在 `Start(ctx)` 时读取 | system、cluster provider 和所有 actor 的日志都由它派生。 |
| `WithDeadLetter(h)` | WARN 日志 | 无法投递消息(mailbox 溢出、发给已停止的 actor)的处理器。跑在发送方 goroutine 上,必须快 |

Actor 选项除 `WithMailboxSize`、`WithMailboxMaxSize`、`WithStopFirst`、`WithKindName` 外，还支持 `WithIdleTimeout(d)` 对长时间空闲的 Actor（尤其是集群 Grain）自动钝化回收（使用单调时钟，遵循并发 `Poison` 语义；钝化会取消当前实例未触发的 `BaseActor` 定时器，跨激活周期请用 `System.ScheduleOnce/ScheduleRepeated`）。运行时可通过 `System.Addr()`、`System.NodeID()`、`Members()`、`ActorCount()`、`PendingAskCount()` 与 `LookupNodeExtData(ctx, subKey)` / `SetNodeExtData(ctx, subKey, val)` / `RemoveNodeExtData(ctx, subKey)` 查询和更新状态。

使用 `logger, logCloser := grain.NewLogger("./game.log", slog.LevelInfo)` 配合 `grain.WithLogger(logger)`（并在退出时 `defer logCloser.Close()`）启用日志轮转，配置仅影响该 System 且不泄漏文件句柄。

本地 Actor 默认使用 `local`，可以通过 `WithKindName("player")` 指定业务 Kind。显式使用 `local`、`system`、`reply`、`write_stream` 会返回 `grain.ErrInvalidName`。集群 Kind 通过 `WithKind` 注册。

`Start` 等待 RPC、集群成员监听和事件订阅监听完成初始化。启动失败会清理资源并返回错误，应用应记录错误并退出。成员监听与事件监听中断后均会自动重新加载快照并重建监听，恢复失败时触发受控关闭。`WatchNodeExtData` 按完整子键匹配，空字符串监听全部子键，回调事件提供 `Key`、`SubKey`、`NodeID` 与 `Value`。

# 例子:

## 快速开始

先启动本地 etcd，然后在 `examples/` 运行 `go run ./hello_first`。完整实现见 [HelloActor](examples/share_actor/hello_actor.go)。集群示例分别运行 [服务端](examples/hello_cluster/server/main.go) 和 [客户端](examples/hello_cluster/client/main.go)。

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

## examples/hello_reentry（请求重入）
注意: 先运行一个etcd

actor 在处理消息时可以 `x.Ask[T]` 另一个 actor。若被调方回头再问自己(a -> b -> a),
不会死锁:`A` 等待期间让出执行权,由后继 drainer 处理 `B` 回发给 `A` 的消息;
应答到达后 `A` 恢复。actor 始终单线程。
``` go
func (x *HelloActorA) Receive(ctx grain.Context) {
switch ctx.Message().(type) {
case *testpb.HelloAskB2A:
// A 正阻塞在 x.Ask(B) 时被 B 回问 —— 重入
ctx.Reply(&testpb.HelloReplyB2A{Name: "HelloReplyB2A"})
}
}

func (x *HelloActorB) Receive(ctx grain.Context) {
switch ctx.Message().(type) {
case *testpb.HelloAskA2B:
// 重入地回问 A,不会死锁
reply, err := x.Ask[*testpb.HelloReplyB2A](helloActorA, &testpb.HelloAskB2A{Name: "HelloAskB2A"})
_ = reply; _ = err
ctx.Reply(&testpb.HelloReplyA2B{Name: "HelloReplyA2B"})
}
}
```
> `x.Ask[T](...)`(`BaseActor` 上的方法,可在 `Receive` 内调用)是可重入形式。
> 调度与执行许可机制的原理见 docs/reentrancy.md。

## examples/pubsub（发布订阅）

`System.Subscribe` 按 Actor ID 订阅，同名同地址的新实例会继承订阅。只希望当前实例接收事件时，在 `PreStop` 中调用 `System.Unsubscribe`。退订通过事件流异步处理。

- 订阅事件  
$system.Subscribe(ref *ActorRef, message proto.Message)
- 发布本地事件  
$system.PublishLocal(message proto.Message)
- 发布集群全局事件  
$system.PublishGlobal(message proto.Message)
- 取消订阅  
$system.Unsubscribe(ref *ActorRef, message proto.Message)

## examples/schedule

Actor 的 `ScheduleOnce` 和 `ScheduleRepeated` 随当前实例停止而取消。通过 `system.ScheduleOnce` / `system.ScheduleRepeated` 安排的任务跟随系统生命周期。两种调度均返回 `(context.CancelFunc, error)`，注册失败时取消函数为 nil。请先检查错误，再使用取消函数。重复调度要求正数间隔。参见 [调度示例](examples/schedule/main.go)。

> ⚠️ **调度的消息是原样投递的,框架不会复制。** `ScheduleRepeated` 每次 tick 交给目标的
> 都是**同一个**实例,调用方自己也还持有它 —— 所以 handler 里写进去的字段下一个 tick
> 依然在;若目标是**远端** actor,并发写还会和 write-stream goroutine 上的 marshal
> 形成 data race。要么调度一个无字段的触发消息、在 handler 里再构造真正的消息,要么
> 修改前先 `proto.Clone`。


## 更多例子
更多例子参考： /examples

## Benchmark
> 需要本地 127.0.0.1:2379 上有一个 etcd(benchmark 的 NewSystem 连这里)。

编译 benchmark 可执行文件(`CGO_ENABLED=0` 得到静态、可交叉编译的二进制)
``` bash
  cd examples/benchmark_test/actor_test
  CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go test -c -o bench-windows-amd64.exe .
```
运行(编出来的测试二进制用 `-test.` 前缀参数;`-test.run=none` 跳过普通测试,只跑 benchmark)
``` cmd
  bench-windows-amd64.exe -test.run=none -test.bench=. -test.benchmem
```
result
``` benchmark result
goos: windows
goarch: amd64
pkg: examples/benchmark_test/actor_test
cpu: Intel(R) Core(TM) i7-10700KF CPU @ 3.80GHz
BenchmarkSendOne-32              4953276               225.0 ns/op            80 B/op          1 allocs/op
BenchmarkSendMore-32            21939768                72.99 ns/op           80 B/op          1 allocs/op
BenchmarkAskOne-32                803352              1523 ns/op             273 B/op          5 allocs/op
BenchmarkAskMore-32              5265314               246.6 ns/op           273 B/op          5 allocs/op
PASS
```
## 按需邮箱调度

普通消息由同一个 drainer 连续执行，邮箱空后退出；只有重入 Ask 才把排空职责交给后继。
没有逐消息调度器/worker 交接，也没有空闲超时配置；drainer 重启不重置 actor 状态或重跑 Started。

`BaseActor.Ask` 从子协程或其他 actor 调用时返回 `grain.ErrAskInvalidContext`；
关闭系统注册入口后新 Ask 返回 `grain.ErrSystemStopping`。进入 PreStop 前关闭入队，期间消息立即进入 stopped 死信路径。

执行身份由每个 actor 保存 owner ID 和执行指针，使用普通 `routine.Goid()` 校验，
不再登记全局作用域表；兼容 pprof.Do，无需 routinex 编译参数。
详见 [重入机制](docs/reentrancy.md)和[测量报告](docs/scheduler-performance.md)。


## 集成测试

使用独立的测试 etcd 运行 `GRAIN_TEST_ETCD=127.0.0.1:2379 go test -race ./...`。在根目录和 `examples/` 分别执行。未设置环境变量时跳过依赖 etcd 的测试。
