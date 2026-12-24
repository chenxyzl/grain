# v1.4.0 — 架构全面优雅化、零分配热路径、集群安全加固与 63 位 UUID

## 概述

`v1.4.0` 是一次从零审视全仓后的全面演进版本，覆盖 **公共 API 优雅化**、**核心热路径零分配性能优化**、**跨节点路由与集群并发安全加固**，以及 **63 位有符号兼容 UUID 改造**。

本版本包含部分面向长期演进的公开 API 破坏性升级（详见下方「兼容性与迁移指南」），并已通过全量竞态检查与真实 etcd / gRPC 双节点集成验证。

---

## 主要改动

### 一、公共 API 优雅化与 63 位 UUID（Breaking Changes）

- **`*ActorRef` 具体化**：将原先 10 方法的封闭接口 `ActorRef` 改为 nil 安全的具体指针类型 `*ActorRef`，消除热路径接口虚派发与 typed-nil 陷阱。
- **不可变值类型 `grain.Context`**：将 `Context` 由单实现接口改为值类型结构体 `grain.Context`（`Receive(ctx grain.Context)` 签名不变）。同步处理完全在栈上零分配；异步/延迟回复可直接按值保存或传入子协程，无需额外 `Clone()`。
  > 并发注意：`ctx.Message()` 仍共享底层 `proto.Message` 实例（并发修改前请 `proto.Clone`）；异步协程不得无同步访问 Actor 状态或调用可重入的 `BaseActor.Ask`/`AskContext`；本地 Ask 的 `ctx.Sender()` 每次可能构造新 `*ActorRef`，逻辑比较请使用 `ID()`。
- **生命周期钩子增强**：`Actor.Started()` 签名升级为 `Started() error`，支持返回非 nil error 优雅中止激活（跳过 `PreStop()` 并清理集群锁）；`BaseActor` 新增默认空 `Started() error` 与 `PreStop()`，无状态 Actor 只需实现 `Receive(ctx Context)`。
- **配置、资源关闭与哨兵错误收敛**：
  - `ActorOption` 统一返回 `error`（`type ActorOption func(*actorOptions) error`）。
  - `LookupNodeExtData` / `NodeExtData` / `SetNodeExtData` / `RemoveNodeExtData` 补齐首参 `ctx context.Context`。
  - `NewLogger(name, level)` 返回 `(*slog.Logger, io.Closer)`，避免 lumberjack 日志文件句柄泄漏。
  - 新增哨兵错误：`ErrActorStopped`、`ErrMailboxOverflow`、`ErrRemoteUnreachable`、`ErrForwardHopLimit`、`ErrNilTarget`、`ErrNilMessage`（并同步补齐 `internal/message` 对应错误码）。
- **63 位有符号兼容 UUID**：`internal/uuid` 位布局调整为 `1 位符号位 (0) | 42 位时间戳 (139.4 年，至 2164-05) | 9 位 NodeID (0..511，集群可用 1..511) | 12 位序列号 (4096/ms)`，`Generate()` 与 `AskStartID()` 恒满足 `<= math.MaxInt64`，直接兼容 MongoDB、GDScript、Java、SQL `BIGINT` 等仅支持有符号 64 位整型的下游生态。

---

### 二、性能与内存优化

- **调度器与执行许可**：`executionGate` 以 `sync.Mutex` 替代容量 1 的 `chan struct{}`（单 Actor 减少 96B `hchan` 分配）；`mailboxScheduler` 结合 `sync.Pool` 复用 `execution`，无挂起 `Ask` 时在 `drain` 循环内持锁批处理连续消息。
- **零分配本地投递**：邮箱改为值类型 `RingBuffer[mailboxEntry]`，配合值类型 `Context` 与普通 `Tell` 不抢占全局 `System.askId`，实现本地 `Tell` **0 allocs/op**；`RingBuffer` 增加滞回缩容，邮箱关闭排空后直接释放底层数组。
- **`Ask` 热路径池化**：将容量 1 回复 channel 的非阻塞发送移入 32 分片 `pendingShard` 锁内，安全引入 `sync.Pool` 复用等待对象并移除冗余 `replyRef`，本地 `Ask` 内存分配由 `7 allocs / 344B` 降至 `2 allocs / 96B`。
- **事件流与路由优化**：`eventStream` 远端订阅表改为单写者无锁不可变快照（`PublishGlobal` 0 锁 0 分配、退订零泄漏）；`routingResolver` 将 `streams` 提升出 `routingGeneration` 解耦远端 `direct` 发送与成员变更，并改无锁 CAS 路由缓存；`idleController` 改为按需指针分配，单空闲 Actor 堆内存降低 16.4%；`registry` 内联 `maphash.String`。

---

### 三、正确性、并发与集群安全加固

- **跨节点转发跳数与入站防护**：
  - `remote.Envelope` 新增 `uint32 hops` 字段（上限 `maxForwardHops = 4`），防止集群拓扑抖动期转发死循环。
  - 入站校验前置并在目标非本机 `direct` 地址时拒绝二次转发；拦截远端发往 `write_stream` 的信封以及发往 `system`（`event_stream`）的 `Poison`/`Subscribe`/`Unsubscribe` 控制消息。
  - 入站解码失败（未注册消息类型 / `proto.Unmarshal` 失败）统一由 `handleDecodeFailure` 分流：本地回复端点（`target.isAsk()`）直接唤醒等待者；正常运行且发送方属于集群已知成员时按需建立反向写流立即回错，消除首次远程 `Ask` 超时；停机期或非成员地址走 `bestEffortRejectRemoteAsk`，防止陌生地址建流与路由表泄漏。
- **集群 Provider 与事件流一致性**：
  - `providerEtcd` 将版本号与节点快照合并在 `publishNodesLocked()` 一次性原子发布，消除批量更新期间路由锁空转；`start` 在 `KeepAlive` 后立即 `detach()` 并在回滚优先撤销租约；`applyMemberLocked` 改为严格前缀校验。
  - `registerClusterActor` 在不确定结果的 `setTxn` RPC 超时且最终失败或停机打断时，通过租约+地址双条件 `removeTxn` 清理潜在孤儿锁。
  - `eventStream` 过滤指向本机静态地址的旧租约回显，并在远端快照按 `ActorRef.ID()` 去重，防止固定端口快速重启期间重复投递。
- **生命周期、传输与边界细节**：
  - `System.NodeID()` 在 `Draining` 阶段保持可用（与 `Addr()`/`Members()` 一致）。
  - `streamWriteActor.Started()` 建连超时改为双端 `CompareAndSwap` 仲裁；`Receive` 每次 `Send` 分配独立 `Envelope` 与序列化载荷，严格遵循 gRPC `SendMsg` 消息不可变契约（安全兼容 `grpc.EnableTracing`、拦截器与重试）；`deadLetter` 跳过向同一失效对端回弹错误。
  - `drainAllActors` 为 `events` 与 `writers` 提供最小保底预算（`min(shutdownTimeout, 2s)`）。
  - 修正 `idleController.isBusy()` 检查顺序、`Started()` 失败置位 `stopRequested` 与 panic `callKind` 归因、`BaseActor.ScheduleOnce/Repeated` 停机返回 `ErrActorStopped`、`ctx.Reply(nil)` 与 `ctx.Forward(nil)` 一致性处理，以及 `WithGRPCAdvertiseAddr` / `parseCache` 的非法字符校验。

---

### 四、代码精简与工程卫生

- 清理死代码与生产源码中的测试专属残留（`internal/message/event_stream.proto`、`internal/safemap/rwmap.go`、`reply_ref.go`、`actor_wrapper.go`、`context_impl.go` 等），严格符合测试/Mock 隔离规范。
- 移除 `tools/` 下 22MB 平台二进制并更新 `Makefile` 使用系统 `PATH`；修正 `.gitignore` 通配符；清理已过时的历史过程评审文档。
- 将 8 个历史回归测试整合为 5 个子系统测试文件，并补充涵盖真实 gRPC 传输与真实 etcd 的全量回归测试；同步更新 `examples/`、`README.md`、`README_ZH.md`、`docs/` 与 `CHANGELIST.md`。

---

## 验证与基准对比

### 验证命令
- `gofmt -l . && go vet ./... && (cd examples && go vet ./...)` — 通过
- `go build ./... && (cd examples && go build ./...)` — 通过
- `GRAIN_TEST_ETCD=127.0.0.1:2379 go test -race -count=1 ./...` — 全部通过（含真实 etcd 双节点与租约所有权测试）
- `(cd examples && GRAIN_TEST_ETCD=127.0.0.1:2379 go test -race -count=1 ./...)` — 全部通过

### 性能对比（`Intel i7-10700KF`, `linux/amd64`, Go 1.27）

| 基准项 | `v1.3.2` 基线 | `v1.4.0` 实测 | 提升 |
| --- | --- | --- | --- |
| `BenchmarkTellLocal` | `188.9 ns/op`, `76 B/op`, `1 allocs/op` | `153.8 ns/op`, `37 B/op`, `0 allocs/op` | 耗时 **-18.6%**，达成 **0 allocs** |
| `BenchmarkActorDispatch/batch=1` | `623.2 ns/op`, `103 B/op`, `2 allocs/op` | `561.9 ns/op`, `16 B/op`, `1 allocs/op` | 耗时 **-9.8%**，内存 **-84.5%** |
| `BenchmarkActorDispatch/batch=64` | `14120 ns/op`, `4136 B/op`, `66 allocs/op` | `7762 ns/op`, `16 B/op`, `1 allocs/op` | 耗时 **-45.0%**，内存 **-99.6%**，分配 **66 → 1** |
| `BenchmarkAskLocal` | `1253 ns/op`, `344 B/op`, `7 allocs/op` | `96 B/op`, `2 allocs/op` | 内存 **-72.1%**，分配 **7 → 2** |
| `BenchmarkSpawn` | `2101 ns/op`, `1213 B/op`, `13 allocs/op` | `2164 ns/op`, `935 B/op`, `10 allocs/op` | 内存 **-22.9%**，分配 **13 → 10** |
| `BenchmarkIdleActorFootprint` | `928.8 heap-B/actor`, `0 idle-goroutines` | `776.4 heap-B/actor`, `0 idle-goroutines` | 单空闲 Actor 内存 **-16.4%** |
| `BenchmarkRoutingResolver/direct` | `9.246 ns/op`, `0 B/op`, `0 allocs/op` | `3.377 ns/op`, `0 B/op`, `0 allocs/op` | 耗时 **-63.5%** |
| `BenchmarkRoutingResolver/cluster` | `7.752 ns/op`, `0 B/op`, `0 allocs/op` | `6.217 ns/op`, `0 B/op`, `0 allocs/op` | 耗时 **-19.8%** |

---

## 兼容性与迁移指南（从 `v1.3.x` 升级）

1. **`ActorRef` 类型**：将变量、字段、参数与返回值中的 `grain.ActorRef` 替换为 `*grain.ActorRef`（`Spawn`/`SpawnNamed`/`ClusterRef`/`Self()`/`Context.Target()`/`Context.Sender()` 均返回 `*grain.ActorRef`）。
2. **`Context` 类型**：`Receive(ctx grain.Context)` 签名无需修改；如业务代码存在 `ctx == nil` 判断或自定义 `Context` 实现，请移除（`Context` 现为具体值类型结构体，零值安全）。
3. **`Actor.Started()`**：将已有 `Started()` 实现的签名改为 `Started() error`（正常初始化返回 `nil`）；空的 `Started()` / `PreStop()` 可直接删除，由嵌入的 `BaseActor` 默认实现提供。
4. **节点扩展数据 API**：`LookupNodeExtData`、`NodeExtData`、`SetNodeExtData`、`RemoveNodeExtData` 在首位增加 `ctx context.Context`。
5. **`NewLogger`**：接收第二个返回值 `io.Closer`（`logger, logCloser := grain.NewLogger(...)`），并在进程退出时调用 `logCloser.Close()`。
6. **集群节点上限**：`internal/uuid` 改为 63 位有效位后，单集群可用节点 ID 范围为 `1..511`（原为 `1..1023`）；跨版本解析旧持久化 ID 时需注意 `timeShift` 由 `22` 变为 `21`。
7. **跨节点协议**：`remote.Envelope` 新增 `hops` 字段且移除未使用的 `header`/`error` 字段，建议集群各节点统一升级至 `v1.4.0`。

**Full Changelog**: https://github.com/chenxyzl/grain/compare/v1.3.2...v1.4.0
