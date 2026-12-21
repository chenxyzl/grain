# Grain 框架全量 Review 问题报告与修复报告（2026-12-21）

本文档汇总了对 `github.com/chenxyzl/grain` 框架的完整代码审查结论（正确性、完整性、性能、代码优雅度与工程卫生）以及对应的修复设计、改动清单、回归测试与基准数据，供交叉复审（Cross-Review）使用。

- **环境**：Go `1.27.0` (`linux/amd64`)，CPU `Intel(R) Core(TM) i7-10700KF @ 3.80GHz`
- **范围**：根包 `grain` 全部核心源码、`internal/` 各子包、`docs/`、`examples/`
- **变更规模**：45 files changed, +1706 / -605（含 `audit_fixes_test.go` +557 行，移除 `examples/hello_cluster/client/__debug_bin2863776866` 约 23.5MB 调试二进制）

---

## 一、框架基线评价（保留与肯定的核心设计）

本次修复完全保留以下核心架构与不变量，未做破坏性改动：

1. **按需排空 drainer + `executionGate` 重入模型**（`processor_scheduler.go`、`execution.go`、`execution_gate.go`）：
   - 普通消息由单个 drainer 连续处理，仅在 `BaseActor.Ask` / `AskContext` 挂起时将排空职责交班给后继 drainer；
   - 通过 `executionGate` 将执行许可与 `routine.Goid()` 身份绑定，兼容 `pprof.Do`，`panic`/`runtime.Goexit` 时不泄漏许可与 `unfinishedCalls` 计数。
2. **租约防脑裂与条件事务**（`provider_lease.go`、`provider_etcd.go`、`system_drain.go`）：
   - etcd 删除统一用 `LeaseValue` 条件事务防止节点 ID 复用后旧节点误删新数据；
   - 业务 Actor 排空超时时不提前 revoke etcd lease，避免单激活集群 Grain 被对端双活。
3. **无锁不可变节点快照与分代路由缓存**（`provider_member.go`、`routing_resolver.go`、`addr_hash.go`）：
   - `nodesSnapshot` 不可变发布，`routingResolver` 保证单次解析的归属地址与出站写流来自同一代快照。

---

## 二、问题报告与对应修复明细

### A. 正确性与并发隐患（P0）

#### P0-1：跨 System 的 `BaseActor.Ask` 挂错等待表，停机时无法唤醒
- **发现位置**：`request_helper.go` (`askImpl`)
- **原始问题**：`askImpl` 固定通过 `sys := target.ownerSystem()` 登记 pending 请求。当 System A 中的 Actor 对一个来自 System B 的 `ActorRef`（框架文档明确支持跨 System 引用传递/转发）调用 `x.Ask(targetFromB, req)` 时：
  1. pending 等待条目挂在 System B 而非 System A；
  2. System A 执行 `Shutdown` 时，`sysA.pending.wakePendingAsks()` 唤醒不了该挂起调用，导致 System A 排空等待 `askTimeout` 甚至触发 `ErrDrainTimeout`；
  3. System A 已进入停止阶段时，仍能在 System B 上发起新 Ask。
- **修复方案**：
  - `request_helper.go` 中当 `asker != nil` 时优先取 `sys := asker.ownerSystem()`，仅外部 `grain.Ask`（`asker == nil`）回落到 `target.ownerSystem()`，并对 `sys == nil` 返回错误。
- **回归测试**：`audit_fixes_test.go` — `TestBaseActorAskForeignTargetWakesOnAskerShutdown`。

#### P0-2：本地 Direct Actor 使用与集群同名的 `WithKindName` 时误触发 etcd 锁
- **发现位置**：`kind_opts.go` (`defaultRegisterToCluster` / `defaultUnregisterFromCluster`)
- **原始问题**：仅判断 `slices.Contains(config.state.Kinds, ref.Kind())`，未校验 `ref.isCluster()`。当节点通过 `WithKind("player", ...)` 注册集群 Kind，同时又用 `SpawnNamed(..., WithKindName("player"))` 创建本地 Actor 时，本地 Actor 每次启停都会对 `/cluster/direct/player/...` 发起 etcd `setTxn`/`removeTxn`。
- **修复方案**：
  - 两处均增加 `!ref.isCluster()` 短路判断；
  - 同步在重试循环中检查 `ref.ownerSystem().isStopping()` 与 `<-sys.Done()`，系统进入停机时提前中止抢锁等待。
- **回归测试**：`audit_fixes_test.go` — `TestLocalActorWithClusterKindNameSkipsEtcdRegistration`。

#### P0-3：`Receive` 发生 `panic` 时上游 `Ask` 干等到超时
- **发现位置**：`execution.go` (`invoke` / `recoverPanic`)
- **原始问题**：`Receive(ctx)` 在调用 `ctx.Reply` 前发生 panic 时，框架仅恢复并打日志，未向等待中的 Ask 回复错误，导致上游干等完整 `askTimeout`（默认 3s）后得到误导性的 `ErrAskTimeout`。
- **修复方案**：
  - `execution.go` 新增 `recoverInvokePanic(ctx)`：当 `call.callKind == callReceive` 且 `ctx.Sender() != nil && ctx.Sender().isAsk()` 时，立即调用 `ctx.ReplyError(fmt.Errorf("actor panic: %v", failure))`。
  - 若业务在 panic 前已调用 `ctx.Reply`，`deliverReply` 是一次性删除投递，二次回复无副作用。
- **回归测试**：`audit_fixes_test.go` — `TestReceivePanicRepliesImmediatelyToAsk`。

#### P0-4：远程 `Poison` 走普通邮箱入队，在目标满邮箱时被丢弃
- **发现位置**：`system_delivery.go` (`tellWithSender` / `sendToLocal`)
- **原始问题**：本地 `System.Poison` 直接触发非阻塞原子门闩 `proc.poison()`，但远程投递的 `*message.Poison` 经 `recvEnvelope → tellWithSender → sendToLocal` 后会调用 `proc.send(...)` 进入邮箱；若目标 Actor 过载满邮箱，远程 `Poison` 会触发 `DeadLetterReasonOverflow` 丢失。
- **修复方案**：
  - 在 `tellWithSender` 集群本地快路径与 `sendToLocal` 命中已存在 `proc` 时，若 `msg` 为 `*message.Poison`，直接调用 `proc.poison()` 返回。
  - 因为同一对端 gRPC 流保序，先到的业务消息已在目标邮箱中，而 `poison()` 关闭新入队后仍会排空已入队消息再执行 `PreStop`，语义更一致且永不因满邮箱失效。
- **回归测试**：`audit_fixes_test.go` — `TestRemotePoisonBypassesFullMailbox`。

#### P0-5：`streamWriteActor` 发送失败未清空状态，且对端黑洞拖死租约撤销
- **发现位置**：`stream_write.go` (`Started` / `PreStop` / `sendToRemote`)、`system_drain.go` (`stopActors`)、`system_life.go` (`cleanup`)
- **原始问题**：
  1. `sendToRemote` 失败时关闭了 `x.conn` 并 `Poison(x.Self())`，但未将 `x.remote`/`x.conn` 置 `nil`，也未调用 `x.interrupt()`。邮箱内剩余已缓冲消息继续执行 `proto.Marshal`、对死流重复 `Send`、重复 `conn.Close()`；
  2. `PreStop` 在 `CloseSend()` 后无上限阻塞在 `<-x.ctx.Done()`；若单个远端黑洞不回 EOF，导致 `writers` 阶段耗尽第二份预算，`stopActors()` 返回 `false`，进而让本节点在**所有业务 Actor 均已安全退出**的情况下仍拒绝撤销 etcd lease。
- **修复方案**：
  1. `sendToRemote` 失败时立即 `x.remote = nil`、`x.interrupt()`、关闭并清空 `x.conn = nil`，直接调用 `x.executionGate.owner.poison()`（`Started()` 失败处同步改为 `owner.poison()`），剩余排队消息走 `if x.remote == nil` 快速进死信；
  2. `PreStop` 等待对端 EOF 增加上限 `min(shutdownTimeout, 2*time.Second)`，超时主动 `x.interrupt()`；
  3. `system_drain.go` 拆分 `drainAllActors() (businessDrained, allDrained bool)`：`cleanup()` 用 `businessDrained` 决定是否 `clusterProvider.stop(revokeLease)`，用 `allDrained` 决定是否追加 `ErrDrainTimeout`。
- **回归测试**：`audit_fixes_test.go` — `TestStreamWriteSendFailureClearsStateAndFastDeadLetters`、`TestWritersDrainTimeoutStillRevokesLeaseWhenBusinessDrained`。

#### P0-6：多处公开 API 缺少 `nil` 防护、日志类型断言与启动错误覆盖
- **发现位置**：`system_delivery.go`、`system_eventstream.go`、`request_helper.go`、`system_life.go`、`provider_node_data.go`、`log.go`、`system_envelope.go`
- **原始问题**：
  1. `System.Poison(nil)`、`Subscribe(nil, ...)`、`Unsubscribe(nil, ...)` panic；`Subscribe(ref, nil)` 会以空事件名写入 `/cluster/event_stream//<nodeId>` 污染集群；
  2. `Ask(nil, ...)`、`Start(nil)`、`Shutdown(nil)`、`WatchNodeExtData(nil, ...)` 在 `ctx == nil` 时 panic；
  3. `log.go` 中 `ReplaceAttr` 对 `a.Value.Any().(*slog.Source)` 未做 ok 断言，业务自定义名为 `"source"` 的 string attr 会触发 panic；
  4. `system_life.go` 中 `commitStart` 无条件用 `context.Cause(startup)` 覆盖 `startServices` 返回的具体错误；
  5. `system_envelope.go` 停机期拒收远端 Ask 时调用 `sender.Tell(...)`，当回程写流已关闭时会再产生一条针对框架内部 `ErrCode` 的额外死信。
- **修复方案**：
  - 全部补齐 nil 校验与空 `proto.MessageName` 过滤；
  - `log.go` 改为 `if s, ok := a.Value.Any().(*slog.Source); ok && s != nil`；
  - `commitStart` 仅在 `err == nil || errors.Is(cause, ErrSystemStopping)` 时用 `cause` 覆盖；
  - `recvEnvelope` 停机拒收分支仅在本地已存在目标回程写流（`x.registry.lookup(route.stream.ID()) != nil`）时发送停机错误。
- **回归测试**：`audit_fixes_test.go` — `TestNilSafetyOnPublicAPIs`。

---

### B. 完整性与生产就绪度补齐（P1）

#### P1-1：补齐 gRPC 服务端选项、独立 Advertise 地址与 etcd 安全配置
- **问题**：
  - `WithGRPCDialOptions` 支持客户端 TLS，但 `internal/remote/stream_server.go` 写死 `grpc.NewServer()`，服务端无法配 TLS / `MaxRecvMsgSize` / keepalive；
  - NAT / 容器端口映射场景缺少独立 advertise 地址；
  - `providerEtcd` 仅传 `Endpoints` 和 `DialTimeout`，不支持 etcd TLS 与账号密码认证；
  - 写流 Actor 聚合整节点对某对端的全部跨节点流量，邮箱上限固定 4096 且不可配。
- **修复方案**：
  - `internal/remote/stream_server.go`：嵌入 `UnimplementedRemotingServer`（移除手写 `mustEmbedUnimplementedRemotingServer`），`NewRpcServer` 尾部追加 variadic `serverOptions ...grpc.ServerOption`，新增 `SetAdvertiseAddr(addr string)`（支持 `host:0` 自动采用实际监听端口）；
  - `config.go` / `config_with.go` / `system_life.go` / `provider_etcd.go` / `system_delivery.go` 新增：
    - `WithGRPCAdvertiseAddr(addr string)`（拒绝空串与通配 host）
    - `WithGRPCServerOptions(opts ...grpc.ServerOption)`
    - `WithEtcdTLS(tlsConfig *tls.Config)`
    - `WithEtcdAuth(username, password string)`
    - `WithWriteStreamMailboxMaxSize(size int)`（默认提升为 `16384`，初始容量仍为 `8`，按需扩容零额外空闲开销）
    - `WithClusterRegisterRetry(attempts int, initialBackoff time.Duration)`（默认 `3, 100ms`）
- **回归测试**：`audit_fixes_test.go` (`TestConfigNewOptionsAndObservability`)、`internal/remote/stream_server_test.go` (`TestStartExplicitAdvertiseAddrAndServerOptions`)。

#### P1-2：`BaseActor.AskContext[T]` 与外部 `grain.Ask` deadline 语义
- **问题**：
  - `BaseActor.Ask[T]` 无 `context.Context` 入参，Actor 内部无法按单次调用控制取消或超时；
  - 外部 `grain.Ask[T](ctx, target, req)` 即使传入长于 `WithAskTimeout` 的 deadline，仍会被 `sys.config.askTimeout` 截断。
- **修复方案**：
  - `baseactor.go` 新增 `BaseActor.AskContext[T](ctx context.Context, target ActorRef, msg proto.Message) (T, error)`，`Ask[T]` 委托调用 `AskContext[T](context.Background(), ...)`；
  - `request_helper.go` 中 `awaitReply` 检查 `_, hasDeadline := ctx.Deadline()`：若调用方已显式设定 deadline 则遵循 `ctx`（且省去从 `askTimerPool` 借/还 timer），否则应用 `sys.config.askTimeout`。
- **回归测试**：`audit_fixes_test.go` — `TestAskContextHonorsCustomDeadlineAndCancellation`。

#### P1-3：Actor 空闲钝化（`WithIdleTimeout`）
- **问题**：集群 Grain 按需激活后如无节点变动或手工 `Poison`，会常驻内存和 etcd 锁直到进程退出。
- **修复方案**：
  - `kind_opts_with.go` 新增 `WithIdleTimeout(d time.Duration)`（`d <= 0` 在配置校验阶段报错）；
  - `processor_mailbox.go` 与 `processor_scheduler.go`：仅在 `idleTimeout > 0` 时启用；在 drainer 退出归位到 `drainIdle` 且 `unfinishedCalls == 0`（含交班后最后一个挂起 Ask 结束）时调用 `touchIdle()`：
    - 仅更新 `lastActive` 原子时间戳，若 timer 已挂载不加锁也不 `Reset`；
    - `onIdleTimer` 触发时检查 `drainStatus == drainIdle && unfinishedCalls == 0 && mailbox.Len() == 0 && elapsed >= idleTimeout`，忙或未满时间则重新 `Reset`，满足空闲条件则调用 `p.poison()`；
    - `closeAdmission()` 统一停止并清理 `idleTimer`。
- **回归测试**：`audit_fixes_test.go` — `TestActorIdleTimeoutPassivatesAndResetsOnActivity`。

#### P1-4：`provider_member.go` 批处理、快照清理与 Watch 断线自愈
- **问题**：
  1. `loadMembers()` 重试时未清空旧 `nodeMap`，离线成员残留；
  2. `watchMembers` 对每个 `v.Events` 单独加锁重建整份 `nodesSnapshot`，且空事件响应也会触发 `clusterMemberChangedListener()` 扫描整个注册表；
  3. 成员 Watch 一旦中断或遇到 etcd 压缩直接杀停节点（原代码留有 `TODO`），未像 `eventWatch` 那样自动重载恢复。
- **修复方案**：
  - `loadMembers()` 重建全新 `nodeMap`（空结果时同样递增 `localProviderVersion`）；
  - `watchMembers` 忽略空 `v.Events`，单次加锁应用整批事件并仅 `publishNodesLocked()` 一次；
  - Watch 关闭或报错时，在非主动停机条件下自动执行 `loadMembers()` → `openWatch(..., nextRev)` → `clusterMemberChangedListener()`，仅在快照重载或重建 Watch 失败时调用 `stopSystemOnWatchLoss()`。
- **回归测试**：`audit_fixes_test.go` — `TestMemberWatchRecoversAndReplacesDepartedMembers`。

#### P1-5：`eventStream` etcd 同步异步化，消除对本地发布的阻塞
- **问题**：`eventStream` 是单 Actor，原先在 `Receive` 里同步执行 etcd `registerEventStream`/`unregisterEventStream` 与重试循环；etcd 慢请求或不可用时，纯本地 `PublishLocal` 也会被阻塞数秒甚至打满 4096 邮箱丢消息。
- **修复方案**：
  - `event_stream.go` 引入 `eventStream` 独占的后台同步协程（`startSyncWorker` / `stopSyncWorker`），与 Actor 之间通过 `syncMu` 保护的 `desiredRegistered` / `pendingEventSync` 及容量 1 的合并唤醒通道 `syncNotify` 通信；
  - `subscribe` / `unsubscribe` 更新内存表后仅 `enqueueEventSync` 即立即返回，不阻塞 `PublishLocal` / `PublishGlobal`；
  - 同步协程每次执行前重读最新 `desiredRegistered`，快速翻转（订阅→退订或退订→重订阅）不会重放过时命令；失败按 `retryInterval`（默认 1s）重试；停机期仍允许执行 `PreStop` 触发的退订删除并跳过新注册，`PreStop` 中取消并等待同步协程退出。
- **回归测试**：`event_retry_test.go`（更新并新增阻塞 etcd 期间验证 `PublishLocal` 立即送达的断言）。

#### P1-6：运行时可观测性与 `NodeExtData` 增强
- **问题**：缺少系统地址、成员列表、活跃 Actor 数、挂起 Ask 数查询接口；`NodeExtData` 无法区分 key 不存在与空字符串 `""`；`NodeEvent.Key` 只暴露底层 etcd 路径且未校验 `subKey`。
- **修复方案**：
  - `system.go` 新增 `NodeInfo`、`System.Addr()`、`System.Members()`、`System.ActorCount()`、`System.PendingAskCount()`、`System.LookupNodeExtData(subKey) (val string, found bool, err error)`；
  - `provider_node_data.go` 新增 `validateNodeExtSubKey`（拒绝空串、首尾 `/`、`//`；`WatchNodeExtData` 允许空串表示全量），`NodeEvent` 新增 `SubKey` 与 `NodeID` 字段（保留 `Key` 兼容旧调用）。
- **回归测试**：`audit_fixes_test.go` — `TestConfigNewOptionsAndObservability`。

---

### C. 性能优化与代码清理（P2）

#### P2-1：`pendingRequests` 消除全局 `sync.RWMutex` 与分片伪共享
- **改动**：`system_ask.go` 将 `safemap.ConcurrentMap + 全局 sync.RWMutex` 替换为 32 个独立 `pendingShard`（每个分片 `sync.Mutex + closed bool + map + [40]byte` 精确对齐 64B cache line），`snId & 31` 直接定位分片。
- **收益**：消除多核下全局 `RWMutex` `readerCount` 缓存行争用，每次 Ask 从 2 次锁操作降为 1 次分片锁，并保持与 `wakePendingAsks` 相同的关闭线性化语义。
- **单测校验**：`TestPendingShardCacheLineAlignmentAndConcurrency` 断言 `unsafe.Sizeof(pendingShard{}) == 64`。

#### P2-2：`internal/safemap/concurrentmap.go` 对齐优化与死代码清理
- **改动**：
  - 分片改为单次分配的 `*[ShardCount]ConcurrentMapShared[K, V]` 值数组，每分片 padding 至 64B；
  - `intFnv32` 8 字节循环替换为无循环 64-bit 乘法混洗 `intShardHash`；
  - 删除仓库内零调用的约 160 行 `orcaman/concurrent-map` 遗留方法（如启动 64 goroutine 的 `IterBuffered/snapshot/fanIn`、启动 33 goroutine 的 `Keys`、`MarshalJSON` 等）。

#### P2-3：`routingGeneration` 按 Kind 预建地址索引、`actor_wrapper` 免重复解析、`uuid` 自旋礼让
- **改动**：
  - `routing_resolver.go` + `addr_hash.go`：构建 `routingGeneration` 时一次性按 `kind -> []string`（仅非空地址）预建索引，冷解析调用 `resolveAddressFromAddrs` 跳过不托管该 kind 的节点与 `slices.Contains`；
  - `actor_wrapper.go`：合并 12 行的 `actor_ext.go`，`newDirectActorRef`/`newClusterActorRef` 直接填充 `cacheParse` 避免重新解析刚拼接的字符串；
  - `internal/uuid/uuid.go`：同毫秒耗尽 4096 序号等待时增加 `runtime.Gosched()` 避免单核满载忙等。

#### P2-4：仓库卫生与小文件整理
- 合并 `internal/message/msg_wrapper.def.go` 与 `msg_wrapper.ext.go` 为 `internal/message/msg_wrapper.go`；
- 移除误提交的调试二进制 `examples/hello_cluster/client/__debug_bin2863776866` 及根目录空目录 `al/`、`message/`；
- `.gitignore` 增加 `__debug_bin*`；
- 更新 `CHANGELIST.md`、`README.md`、`README_ZH.md`。

---

## 三、验证结果与基准对比

### 1. 测试与静态检查
以下命令均在修复后执行并通过（退出码 0）：

```bash
go build ./...
go vet ./...
go test -race -count=1 ./...
cd examples && go build ./... && go test ./...
go test -race -count=5 -run 'Test(BaseActorAsk|AskContext|ReceivePanic|RemotePoison|ActorIdleTimeout|MemberWatch|PendingShard|SlowEventRetry)' .
```

> 注：未配置 `GRAIN_TEST_ETCD` 环境变量，依赖真实 etcd 实例的集成测试按既有约定跳过；所有 mock/fixture 单测与并发竞态测试全部运行通过。

### 2. 基准对比（单轮 200ms 快速实测，i7-10700KF, `GOMAXPROCS=16`）

| Benchmark | 修复前 | 修复后 | 分配 |
| --- | ---: | ---: | --- |
| `BenchmarkRingBufferPushPop-16` | 23.43 ns/op | 22.95 ns/op | 0 B/op, 0 allocs |
| `BenchmarkAskLocal-16` | 1393 ns/op | 1296 ns/op | 360 B/op, 7 allocs |
| `BenchmarkActorDispatch/batch=1-16` | 669.7 ns/op | 647.9 ns/op | 120 B/op, 3 allocs |
| `BenchmarkActorDispatch/batch=64-16` | 14857 ns/op | 14840 ns/op | 5160 B/op, 66 allocs |
| `BenchmarkActorReentrantCycle-16` | 10719 ns/op | 9642 ns/op | 1042 B/op, 22 allocs |
| `BenchmarkStreamRouting/cached-reference-16` | 96.54 ns/op (docs 基线) | 79.61 ns/op | 80 B/op, 1 alloc |
| `BenchmarkRoutingResolver/direct-16` | 9.414 ns/op (docs 基线) | 8.777 ns/op | 0 B/op, 0 allocs |
| `BenchmarkRoutingResolver/cluster-16` | 7.709 ns/op (docs 基线) | 7.786 ns/op | 0 B/op, 0 allocs |

---

## 四、建议复审模型重点检查的边界点（Cross-Review Checklist）

为了便于另一位审阅者高效找出可能遗漏的边角问题，建议重点核查以下 7 处：

1. **`pendingRequests` 分片关闭线性化（`system_ask.go`）**：
   - `registerAsk` 仅锁单分片，`wakePendingAsks` 依次遍历 32 个分片置 `s.closed = true` 并收集 `replies`。请核查：在 `wakePendingAsks` 进行到分片 `k` 时，分片 `k+1` 上仍可能新注册一个 Ask，随后在遍历到分片 `k+1` 时该 Ask 一定会被收集并立即唤醒——是否存在任何逃逸窗口或死锁？
2. **`WithIdleTimeout` 与并发 `Tell` / 重入 `Ask` 竞态（`processor_mailbox.go`, `processor_scheduler.go`）**：
   - `onIdleTimer` 在未持有 `executionPermit` 的情况下依次读取 `drainStatus`、`unfinishedCalls`、`mailbox.Len()` 和 `lastActive`，然后调用 `p.poison()`。请核查：在检查通过到 `p.poison()` 之间若恰有新消息入队，行为是否等价于外部并发 `Poison`（即 `closeAdmission()` 前入队的消息会被排空执行，之后入队的消息进入 dead letter）？`idleTimer.Reset` 与 `stopIdleTimer` 在 `idleMu` 下是否完全无 timer 泄漏？
3. **`eventStream` 异步同步协程与停机 `PreStop` 退订（`event_stream.go`）**：
   - 若业务 Actor 在 `PreStop` 中调用 `System.Unsubscribe`，`eventStream` 收到消息后调用 `enqueueEventSync(event, false)`，随后很快进入 `eventStream.PreStop()` 调用 `stopSyncWorker()`（立即取消 `syncCtx`）。此时在正常停机中节点 lease 随后会被 revoke，但若是独立停止 `eventStream` Actor，最后一条未及发出的退订是否需要一次短时间 flush？
4. **`drainAllActors` 租约撤销边界（`system_drain.go`, `system_life.go`）**：
   - 当前 `businessDrained = business && lateBusiness` 决定 `revokeLease`；如果 `events` 超时而 `business` 均已退出，允许 revoke lease（且 revoke lease 本身会清理该节点的全部 event_stream 租约键），请复核是否存在副作用。
5. **`watchMembers` 恢复期版本与成员一致性（`provider_member.go`）**：
   - Watch 中断后 `loadMembers()` 获取 `nextRev` 并替换 `nodeMap`，随后 `openWatch(x.client.Ctx(), prefix, nextRev)` 从 `nextRev+1` 续接。请核查 `watchMembers` 退出条件（`x.stopping.Load() || x.client.Ctx().Err() != nil`）与 `providerEtcd.stop()` 中 `x.workers.Wait()` 的停止顺序，确保不会在停机时阻塞或误报 `fail`。
6. **`askImpl` 对 `ctx.Deadline()` 的处理（`request_helper.go`）**：
   - 当调用方对外部 `grain.Ask` 传入带 deadline 的 `ctx` 时，现在不再额外叠加 `sys.config.askTimeout`；当无 deadline 时仍使用 `sys.config.askTimeout`。请复核超时返回的错误类型：无 deadline 超时返回 `ErrAskTimeout`，有 deadline 超时返回 `context.DeadlineExceeded`——该语义差异是否符合 Go 惯例或是否需要包装 `ErrAskTimeout`。
7. **`defaultRegisterToCluster` 跨 System / 测试无 ownerSystem 场景（`kind_opts.go`）**：
   - 当 `ref.ownerSystem() == nil`（如单元测试直接构造 `newClusterActorRef("player", "123", nil)`）时，退避路径使用 `<-timer.C`；当 `sys != nil` 时监听 `<-sys.Done()` 并在每轮前后检查 `sys.isStopping()`。请核查是否会泄漏未停止的 `time.Timer`。
