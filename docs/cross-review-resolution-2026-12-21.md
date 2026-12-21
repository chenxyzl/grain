# Grain 交叉复审响应与二次修复报告（2026-12-21）

本文档汇总对两份独立交叉复审报告的逐条响应、代码修复、新增验收测试、验证结果以及未采纳建议的明确理由，供 **Claude** 与 **OpenAI (Codex)** 直接核验复审。

- **对应输入报告**：
  - 原修复报告：[docs/review-and-fix-report-2026-12-21.md](review-and-fix-report-2026-12-21.md)
  - Claude 交叉复审：[docs/cross-review-report-2026-12-21.md](cross-review-report-2026-12-21.md)（编号 `P1-1 ~ P1-4`、`P2-1 ~ P2-7`）
  - Codex 交叉复审：[docs/codex-review-2026-12-21.md](codex-review-2026-12-21.md)（编号 `C1 ~ C6`）
- **验证环境**：Go `1.27.0` (`linux/amd64` + `GOARCH=386` 交叉编译验证)

---

## 一、逐条响应总览（Traceability Matrix）

| 复审编号 | 问题摘要 | 裁决 | 改动文件 | 对应回归测试 |
| --- | --- | --- | --- | --- |
| **Claude P1-1** | `defaultRegisterToCluster` 监听 `sys.Done()` 停机不生效 + 退避移位溢出 | **同意并已修复** | `system_life.go`, `system.go`, `system_drain.go`, `kind_opts.go` | `TestClusterRegisterRetryAbortsImmediatelyOnShutdown` |
| **Claude P1-2 / Codex C1 / Claude P2-2** | `Subscribe → PublishGlobal` 本机可能漏收全局事件；`syncPendingOnce` 状态翻转后仍回写 map | **同意并已修复** | `event_stream.go` | `TestSubscribeThenPublishGlobalDeliversLocallyEvenWhilePutBlocked` |
| **Claude P1-3 / Codex C2** | `stopSyncWorker` 无法取消在途 etcd Put/Delete RPC | **同意并已修复** | `provider.go`, `provider_etcd.go`, `provider_lease.go`, `provider_event.go`, `event_stream.go` | `TestEventStreamStopCancelsBlockedRPCWithoutManualUnblock` |
| **Codex C3** | `WithIdleTimeout` 先发 `drainIdle` 再刷 `lastActive` 且用墙上时钟，可能误杀刚活跃 Actor | **同意并已修复** | `processor_mailbox.go`, `processor_scheduler.go`, `kind_opts_with.go` | `TestIdleTimeoutRefreshesBeforeIdleAndSurvivesSuspendedAsk` |
| **Codex C4** | `WithGRPCAdvertiseAddr` 与 `resolveAdvertiseAddr` 缺少十进制 `uint16` 端口校验 | **同意并已修复** | `config_with.go`, `internal/remote/stream_server.go` | `TestAdvertiseAddrPortValidationTable`, `TestStartExplicitAdvertiseAddrAndServerOptions` |
| **Claude P2-6** | `register()` 抢 ID 重试调用 `loadMembers()` 丢弃新 revision | **同意并已修复** | `provider_member.go`, `provider_etcd.go` | `TestRegisterRetryPropagatesUpdatedMemberRevision` |
| **Claude P2-3** | 停机拒收远端 Ask 时，若写流已 closed 仍走 `proc.send` 触发二次死信 | **同意并已修复** | `system_envelope.go` | `TestDrainInboundRejectionClosedWriteStreamNoSecondDeadLetter` |
| **Claude P2-4** | `pendingShard` 固定 `[40]byte` 填充在 32 位平台不为 64B | **同意并已修复** | `system_ask.go`, `internal/safemap/concurrentmap.go` | `TestPendingShardCacheLineAlignmentAndConcurrency` + `GOARCH=386 go build ./...` |
| **Claude P2-7** | 清理 `eventStream.Receive` 废弃 `RetryEventRegistrations` case；`pendingRequests.has` 核查 | **部分采纳**（删除前者；`has` 实际在测，非死代码） | `event_stream.go` | `routing_optimization_test.go:167` |
| **Claude P2-5 / Codex C5** | 外部 `grain.Ask` 带 deadline 时的超时上限与错误类型迁移说明 | **同意并更新文档与测试**（不强行包装 `ErrAskTimeout`） | `CHANGELIST.md`, `README.md`, `README_ZH.md` | `TestExternalAskDeadlineMatrix` |
| **Claude P1-4** | `WithIdleTimeout` 钝化会取消未触发的 `BaseActor` 实例定时器 | **采用方案 2：文档明确契约**（不让定时器阻止钝化） | `kind_opts_with.go`, `README.md`, `README_ZH.md` | — |
| **Claude P2-1** | 发送端写流为远程 `Poison` 建优先控制通道 | **不采纳**（会破坏 `Tell → Poison` 流顺序） | `CHANGELIST.md`（明确说明范围） | — |
| **Codex C6** | 缓存行对齐措辞严谨化；单轮 200ms 基准严谨性 | **已修正措辞**；多轮 `benchstat` 留作独立性能报告阶段执行 | `system_ask.go`, `internal/safemap/concurrentmap.go`, `CHANGELIST.md` | — |

---

## 二、修复实现细节（供代码核查）

### 1. 集群注册退避的停机中止信号与防溢出（Claude P1-1）
- **根因确认**：`System.Done()` 仅在 `cleanup()` 末尾关闭，而 `cleanup → drainAllActors → drainPhase` 正在等待仍处于 `Started()` 退避中的 Actor，因此 `<-sys.Done()` 在停机期间永不触发；且 `backoff * (1 << (i - 1))` 在大 `attempts` 时溢出。
- **实现**：
  - `system_life.go`：`systemLifecycle` 新增 `stopping chan struct{}` 与 `stoppingClosed bool`（由 `newSystem` 初始化），在 `beginShutdown`、`commitStart` 失败路径与 `drainAllActors` 入口（通过 `markStopping()`）关闭一次；新增 `System.stoppingChan() <-chan struct{}`。
  - `kind_opts.go`：`defaultRegisterToCluster` 改监听 `<-sys.stoppingChan()`；退避改为累加式溢出安全倍增并截断到 `max(backoff, 30*time.Second)`。
- **验收测试**：`cross_review_fixes_test.go` — `TestClusterRegisterRetryAbortsImmediatelyOnShutdown`（配置 10s 退避 + 500ms `shutdownTimeout`，确认停机在 <400ms 内无报错完成且 `leaseRecorder.revoked == true`）。

### 2. `Subscribe → PublishGlobal` 本机保序与无重复投递（Claude P1-2 / Codex C1 / Claude P2-2）
- **根因确认**：异步 etcd 注册后，`broadcastPublish` 仍仅读 `eventStreamMaps`，导致 `Subscribe` 后立刻 `PublishGlobal` 可能漏收；且 `syncPendingOnce` 在期望状态翻转时仍无条件回写 `eventStreamMaps`。
- **实现**：
  - `event_stream.go`：`broadcastPublish` 直接调用 `x.onPublish(ctx, msg)` 投递本机 `x.sub`（与 `Subscribe`/`Unsubscribe` 同邮箱严格 FIFO，并省去一次本机邮箱自投递），然后调用 `getRemoteActorsByEvent(msg)`（遍历 `eventStreamMaps` 时显式跳过 `nodeId == x.nodeId`）仅向远端节点广播。
  - RPC 返回后，worker 在锁内核对当前订阅意图，跳过已观察到的过期结果（同时在 `isStopping() && wantRegistered` 翻转分支也置 `hasRemaining = true` 保持不变量一致）；后续变更由下一轮同步处理。本机投递直接使用订阅表 `x.sub`，远端排除 `x.nodeId`，不依赖本机注册映射的即时一致性。
  - 移除 `eventStream.Receive` 中已无发送方的 `case *message.RetryEventRegistrations:`（Claude P2-7）。
- **验收测试**：`cross_review_fixes_test.go` — `TestSubscribeThenPublishGlobalDeliversLocallyEvenWhilePutBlocked`（阻塞首次 Put 期间发送 `#101` 验证立即送达 → 放行 Put 并模拟 Watch 回显本机注册 → 发送 `#102` 验证仅收到一次无重复 → `Unsubscribe` 后发送 `#103` 验证不再收到）。

### 3. `eventStream` 异步同步协程透传可取消 `context.Context`（Claude P1-3 / Codex C2）
- **根因确认**：`eventRegistry` 原签名不接收 `ctx`，底层 `Put`/`deleteOwned` 仅受 `etcdRequestTimeout` 约束，`stopSyncWorker` 取消 `syncCtx` 无法打断在途 RPC。
- **实现**：
  - `provider.go`：`registerEventStream(ctx context.Context, path, val string) error`、`unregisterEventStream(ctx context.Context, path string) error`；
  - `provider_etcd.go` 新增 `requestContextFrom(parent context.Context)`：以 `parent` 为父创建 `WithTimeout(parent, etcdRequestTimeout)` 并用 `context.AfterFunc(x.client.Ctx(), cancel)` 绑定客户端生命周期（返回清理函数同时 `detach()` + `cancel()`）；
  - `provider_lease.go` / `provider_event.go` / `event_stream.go` 全链路透传 `syncCtx`。
- **验收测试**：`cross_review_fixes_test.go` — `TestEventStreamStopCancelsBlockedRPCWithoutManualUnblock`（分别对阻塞的 Put 和阻塞的 Delete 使用仅在 `<-ctx.Done()` 时返回的替身，不手动放行，验证 `Shutdown` 直接成功返回且停机后无额外重试）。

### 4. `WithIdleTimeout` 活跃刷新顺序与单调时钟（Codex C3）
- **根因确认**：原实现在 `finishDraining` 先 `CAS(drainRunning -> drainIdle)` 再刷新 `lastActive`，旧 timer 可在该窗口看到 `drainIdle` + 旧时间戳误杀刚活跃的 Actor；且 `time.Now().UnixNano()` 易受墙上时钟跳变影响。
- **实现**：
  - `processor_mailbox.go`：在 `initializeScheduling` 记录单调时钟基线 `idleEpoch = time.Now()`，通过 `monoNow() = time.Since(p.idleEpoch).Nanoseconds()` 计算间隔；拆分 `markActive()` 与 `ensureIdleTimerArmed()`。
  - `processor_scheduler.go`：在 `finishDraining` 的 `CAS(drainRunning -> drainIdle)` **之前**调用 `markActive()`，在 `invoke` defer 递减 `unfinishedCalls` **之前**调用 `markActive()`；利用原子 `CAS` / `Add(-1)` 的 happens-before 保证任何观察到空闲的 `onIdleTimer` 必能读到最新活跃时间。
- **验收测试**：`cross_review_fixes_test.go` — `TestIdleTimeoutRefreshesBeforeIdleAndSurvivesSuspendedAsk`（通过显式等待 `idleArmed` + `doneAt` / `PreStop` `stoppedAt` 单调时间差断言 `stoppedAt.Sub(doneAt) >= idleTimeout`，并用 channel 控制挂起 Ask 跨越空闲期，以及验证已准入消息在 `PreStop` 前处理完毕）。

### 5. 其他顺手修复（Codex C4、Claude P2-6、P2-3、P2-4）
- **公告地址端口校验（Codex C4 / Claude R-4）**：`config_with.go`（`WithGRPCAdvertiseAddr`）与 `internal/remote/stream_server.go`（`resolveAdvertiseAddr`）统一用 `strconv.ParseUint(port, 10, 16)` 校验端口为合法十进制 `0..65535`（`0` 采用监听端口，非 0 端口经 `strconv.FormatUint` 规范化去除前导零），拒绝空端口、非数字、负数与溢出端口。验收：`TestAdvertiseAddrPortValidationTable` + `stream_server_test.go`。
- **成员注册 revision 透传（Claude P2-6）**：`provider_member.go` 中 `register(startCtx, addr, rev) (int64, error)` 在抢 ID 失败调用 `loadMembers()` 后更新 `rev` 并返回给 `provider_etcd.go` 传给 `watchMembers`。验收：`TestRegisterRetryPropagatesUpdatedMemberRevision`。
- **已关闭写流拒收不触发二次死信（Claude P2-3）**：`system_envelope.go` 停机拒收分支对真实 `*processorMailBox` 调用 `mb.enqueue(rejection)`（关闭/满时静默放弃），测试替身仍走 `proc.send`。验收：`TestDrainInboundRejectionClosedWriteStreamNoSecondDeadLetter`。
- **32/64 位通用 64B 步长填充（Claude P2-4 & Codex C6）**：`system_ask.go` 的 `pendingShard` 与 `internal/safemap/concurrentmap.go` 的 `ConcurrentMapShared` 改为 `unsafe.Sizeof(body)%64` 编译期填充，注释表述修正为“相邻分片间距 64 字节以降低锁伪共享”。验收：`GOARCH=386 go build ./...` + `TestPendingShardCacheLineAlignmentAndConcurrency`。

---

## 三、未采纳 / 仅文档澄清项说明（附设计理由）

1. **Claude P1-4（是否让实例级定时器阻止 `WithIdleTimeout` 钝化）**：
   - **决策**：保持钝化取消实例定时器，并在 `kind_opts_with.go`、`README.md`、`README_ZH.md` 明确契约。
   - **理由**：与 Orleans / Proto.Actor 虚拟 Actor 语义一致；若实例定时器阻止钝化，任何在 `Started()` 中注册周期心跳/巡检定时器的集群 Grain 都将永久无法钝化回收。跨激活生命周期的定时任务应使用 `System.ScheduleOnce` / `System.ScheduleRepeated`。
2. **Claude P2-1（是否在发送端写流为远程 `Poison` 建优先控制队列）**：
   - **决策**：不采纳；在 `CHANGELIST.md` 明确 P0-4 解决的是接收端目标 Actor 满邮箱丢 Poison。
   - **理由**：在发送端让 `Poison` 越过排队中的业务 `Tell` 提前发出会破坏同一对端流的 `Tell → Poison` 顺序（对端提前停止并丢弃在途 `Tell`）；且写流上限已提高至 `16384`，若连这都溢出，TCP/gRPC 通道本身也已严重拥塞。
3. **Claude P1-3 补充项（单独 `Poison(eventStreamRef)` 全量删本节点 etcd 键）**：
   - **决策**：不采纳。
   - **理由**：`x.eventStream` 为框架私有未导出字段，业务无法合法独立停止 `eventStream` 而继续运行 `System`；正常停机下 `businessDrained=true` 会通过 revoke lease 原子回收本节点全部事件订阅键。
4. **Claude P2-5 备选（将 `context.DeadlineExceeded` 包装为同时匹配 `ErrAskTimeout`）**：
   - **决策**：不包装，保持原生 `ctx.Err()`，并在 `CHANGELIST.md`、`README.md`、`README_ZH.md` 明确列出行为变化与迁移说明，同时新增 `TestExternalAskDeadlineMatrix` 覆盖 4 种场景（无 deadline、短 deadline、长 deadline、取消）及 `PendingAskCount() == 0`。
   - **理由**：调用方显式传入 deadline 的 `ctx` 返回原生 `context.DeadlineExceeded` 符合 Go 标准库惯例，也允许调用方区分外部 `ctx` 超时与框架默认 `WithAskTimeout`。
5. **Claude P2-7 中的 `pendingRequests.has`**：
   - **核实**：并非死代码，已在 `routing_optimization_test.go:167` 使用，故保留。
6. **Codex C6 基准统计学要求**：
   - **认可**：单轮 200ms 基准仅作回归 sanity check，不作为正式性能声明；后续若更新 `docs/*-performance.md`，将按同机双版本交错 10 轮 1s + `benchstat` + 高并发 Ask 压测补充。

---

## 四、本轮完整验证记录

全部命令于 2026-12-21 执行并通过（退出码 0）：

```bash
go build ./...
GOARCH=386 go build ./...
go vet ./...
go test -race -count=1 ./...
go test -race -count=5 -run 'Test(ClusterRegisterRetryAborts|SubscribeThenPublishGlobal|EventStreamStopCancelsBlocked|IdleTimeoutRefreshes|AdvertiseAddrPort|RegisterRetryPropagates|DrainInboundRejectionClosedWriteStream|ExternalAskDeadlineMatrix)' .
cd examples && go build ./... && go test ./...
```

- 根模块及全部 `internal/*` 包 `-race` 全量通过；
- 本轮新增的 8 组交叉复审验收测试 `-race -count=5` 连续 5 轮全部通过；
- `GOARCH=386` 32 位交叉编译通过；
- `examples` 模块全部构建与测试通过。
- **未执行项说明（响应 Codex R1）**：当前执行环境未配置 `GRAIN_TEST_ETCD`（无独立运行的 etcd 实例），因此 `TestTwoNodeLifecycle`（`framework_regression_test.go`）与 `TestExpiredLeaseCannotRemoveReplacementData`（`ownership_regression_test.go`）按既有约定跳过；停机期未及发出的退订依赖节点租约撤销或自然过期清理（响应 Claude R-2）。发布前建议在独立测试 etcd 上执行 `GRAIN_TEST_ETCD=127.0.0.1:2379 go test -race -count=1 -v ./...` 完成真机验证。
