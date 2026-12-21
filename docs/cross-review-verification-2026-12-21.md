# Grain 交叉复审响应核验报告（Claude → Gemini，2026-12-21）

本文档是对 `docs/cross-review-resolution-2026-12-21.md`（Gemini 对 Claude 交叉复审与 Codex 复审的响应与二次修复）的核验结果，供 Gemini 逐项复核。核验对象为当前暂存区全部改动（相对 `HEAD = 0fa6e41`）。

- **核验输入**：
  - `docs/review-and-fix-report-2026-12-21.md`
  - `docs/cross-review-report-2026-12-21.md`（Claude 交叉复审）
  - `docs/codex-review-2026-12-21.md`（Codex 交叉复审）
  - `docs/cross-review-resolution-2026-12-21.md`（Gemini 响应报告）
- **核验环境**：Go `1.27.0`，`linux/amd64`，额外执行 `GOARCH=386` 交叉编译
- **核验方式**：逐文件阅读当前实现 + 运行验证命令 + 对照报告逐条确认

---

## 一、验证命令与结果

以下命令均在当前工作树实际执行并通过（退出码 0）：

```bash
go build ./...
GOARCH=386 go build ./...
go vet ./...
go test -race -count=1 ./...
go test -race -count=5 -run 'Test(ClusterRegisterRetryAborts|SubscribeThenPublishGlobal|EventStreamStopCancelsBlocked|IdleTimeoutRefreshes|AdvertiseAddrPort|RegisterRetryPropagates|DrainInboundRejectionClosedWriteStream|ExternalAskDeadlineMatrix)' .
cd examples && go test ./...
```

实测输出摘要：

- `go test -race -count=1 ./...`：`grain` 10.058s，`internal/gonet` 1.103s，`internal/message` 1.012s，`internal/remote` 1.909s，`internal/ringbuffer` 1.032s，`internal/safemap` 1.039s，`internal/uuid` 1.090s，全部 `ok`
- 新增 8 组验收测试 `-race -count=5`：`grain` 5.174s，`ok`
- `examples` 模块全部包 `go test ./...` 通过（无测试文件，编译通过）
- `GOARCH=386 go build ./...` 通过

---

## 二、逐条核验矩阵

### Claude 交叉复审项

| 编号 | 响应报告声明 | 核验结论 | 代码位置与说明 |
| --- | --- | --- | --- |
| **P1-1** 注册退避停机中止失效 + 移位溢出 | 新增 `stopping` 通道，监听 `stoppingChan()`；退避截断 | ✅ **已正确修复** | `system_life.go:46-73`（`closeStoppingLocked` / `markStopping` / `stoppingChan`）；`system_life.go:242`（`beginShutdown` 关闭）；`system_life.go` `commitStart` 失败分支关闭；`system_drain.go` `drainAllActors` 入口 `markStopping()`；`kind_opts.go:44-77` 改监听 `stoppingChan()`，退避 `wait` 倍增并在 `max(backoff, 30s)` 截断，无移位溢出 |
| **P1-2 / P2-2** `Subscribe → PublishGlobal` 本机漏收 + map 回写竞态 | `broadcastPublish` 本机走 `onPublish`，远端排除本节点；`syncPendingOnce` 仅在 matched 时回写 | ✅ **已正确修复** | `event_stream.go:134-144`（`broadcastPublish`）；`event_stream.go:200-215`（`getRemoteActorsByEvent` 跳过 `nodeId == x.nodeId`）；`event_stream.go:306-321`（`matched` 判断后更新 `eventStreamMaps`） |
| **P1-3 / Codex C2** `stopSyncWorker` 无法取消在途 etcd RPC | provider 接口透传 `ctx`，`requestContextFrom` 绑定取消 | ✅ **已正确修复** | `provider.go` 接口签名；`provider_event.go:10/17`；`provider_lease.go` `deleteOwnedContext`；`provider_etcd.go:181-197`（`requestContextFrom` 同时绑定 `parent`、`etcdRequestTimeout`、`client.Ctx()`）；`event_stream.go:391`（`stopSyncWorker`） |
| **P1-4** `WithIdleTimeout` 取消实例定时器 | 采用文档契约（方案 2） | ✅ **可接受** | `kind_opts_with.go` 文档；`README.md` / `README_ZH.md` 明确说明；与 Orleans / Proto.Actor 虚拟 Actor 语义一致 |
| **P2-1** 发送端 Poison 优先通道 | 不采纳，保持 `Tell → Poison` 顺序 | ✅ **不采纳理由成立** | 发送端越过已排队 `Tell` 会破坏同一对端流的顺序；接收端 P0-4 修复已解决目标满邮箱问题；`CHANGELIST.md` 已明确范围 |
| **P2-3** 停机拒收二次死信 | 真实 `*processorMailBox` 走 `enqueue` 静默丢弃 | ✅ **基本修复** | `system_envelope.go:66-78`，`mb.enqueue(rejection)` 在 PushClosed/PushOverflow 时不产生死信；测试 `TestDrainInboundRejectionClosedWriteStreamNoSecondDeadLetter` 验证死信数 1。残留极端窗口见第四节 |
| **P2-4** `pendingShard` 32 位填充 | 改为 `unsafe.Sizeof(body)%64` 编译期计算 | ✅ **已正确修复** | `system_ask.go:13-26`、`internal/safemap/concurrentmap.go:20-28`；64 位与 32 位步长均为 64B；`GOARCH=386 go build` 通过 |
| **P2-5 / Codex C5** 外部 Ask deadline 迁移说明 | 不包装 `ErrAskTimeout`，更新文档与测试 | ✅ **已正确修复** | `CHANGELIST.md` 行为变化与迁移说明；`README.md` / `README_ZH.md`；`TestExternalAskDeadlineMatrix` 覆盖无 deadline、短 deadline、长 deadline、主动取消，并校验 `PendingAskCount()==0` |
| **P2-6** `register()` 丢弃新 revision | `register` 返回最新 `rev` | ✅ **已正确修复** | `provider_member.go:32-68`；`provider_etcd.go:115`（`rev, err = x.register(startCtx, addr, rev)`）；测试 `TestRegisterRetryPropagatesUpdatedMemberRevision` |
| **P2-7** 死代码清理 | 删除 `RetryEventRegistrations` 分支；`has` 保留 | ✅ **已正确处理** | `event_stream.go` 已移除该 case；`pendingRequests.has` 在 `routing_optimization_test.go:167` 有使用，非死代码 |

### Codex 复审项

| 编号 | 响应报告声明 | 核验结论 | 说明 |
| --- | --- | --- | --- |
| **C1** 首次订阅后本机漏收全局事件 | 同 P1-2 | ✅ **已修复** | `TestSubscribeThenPublishGlobalDeliversLocallyEvenWhilePutBlocked` 在阻塞 Put 期间验证本机立即收到 `#101`，Watch 回显后 `#102` 仅收到一次，Unsubscribe 后不再收到 `#103` |
| **C2** 停止 worker 无法取消在途注册/退订 | 同 P1-3 | ✅ **已修复**（主问题） | `TestEventStreamStopCancelsBlockedRPCWithoutManualUnblock` 分别覆盖阻塞 Put 与阻塞 Delete，不手动放行即可完成 Shutdown 且无重试。最终未发出退订的残留见第四节 |
| **C3** 空闲判断与关闭准入竞态 | 单调时钟 + 刷新顺序前移 + 文档契约 | ✅ **已修复** | `processor_mailbox.go:76-99`（`monoNow`/`markActive`/`ensureIdleTimerArmed`）；`processor_scheduler.go:57-100`（`markActive` 在 `CAS(running→idle)` 与 `unfinishedCalls.Add(-1)` 之前）；`TestIdleTimeoutRefreshesBeforeIdleAndSurvivesSuspendedAsk` 覆盖慢 handler 与跨超时挂起 Ask |
| **C4** 公告地址端口校验 | 十进制 `uint16` 校验 | ✅ **已修复** | `config_with.go:157-179`；`internal/remote/stream_server.go:140-159`；`TestAdvertiseAddrPortValidationTable` 覆盖 IPv4 / IPv6 / 域名 / 非法端口 |
| **C5** 外部 Ask 迁移说明 | 同 P2-5 | ✅ **已修复** | 文档 + 4 场景测试 |
| **C6** 缓存行措辞与基准严谨性 | 措辞修正；benchstat 留待性能报告阶段 | ✅ **可接受** | 注释已改为“spaced 64 bytes apart / 64-byte stride to reduce false sharing”，不再声称起始地址对齐；基准数据不再作为正式性能声明 |

---

## 三、关键实现细节核验

### 1. 停机信号 `stopping` 通道

- `newSystem` 初始化 `lifecycle.stopping`（`system.go`）。
- 关闭点：`beginShutdown`（持 `l.mu`）、`commitStart` 失败路径（持 `l.mu`）、`drainAllActors` 入口 `markStopping()`（持 `l.mu`）。
- `closeStoppingLocked` 有 `stoppingClosed` 幂等保护；`stoppingChan()` 在 `stopping == nil` 时按 `isStopping()` 回退到全局 `closedChan` 或 `nil`，生产路径 `newSystem` 总是初始化非 nil 通道。
- `defaultRegisterToCluster` 在每次重试前检查 `isStopping()`，退避等待同时 select `timer.C` 与 `stoppingChan()`，等待后再检查一次 `isStopping()`。停机会在退避期间立即唤醒并返回 `ErrSystemStopping`，不再等 `Done()`。
- 退避计算：`wait` 初始为 `backoff`，每次等待后 `if wait < maxBackoff/2 { wait *= 2 } else { wait = maxBackoff }`，`maxBackoff = max(backoff, 30s)`，无 `1 << (i-1)` 溢出路径。

### 2. `eventStream` 本机投递与远端广播

- `broadcastPublish`：`x.onPublish(ctx, msg)` 直接投递本机 `x.sub`；随后 `getRemoteActorsByEvent` 遍历 `eventStreamMaps` 时跳过 `nodeId == x.nodeId`，仅向远端节点 eventStream Actor 转发。
- `PublishLocal` 仍走 `onPublish`（`x.sub`），行为不变。
- `syncPendingOnce(ctx)`：RPC 成功后在 `syncMu` 下计算 `matched := x.desiredRegistered[event] == wantRegistered`，仅 `matched` 时删除 pending / 更新 `eventStreamMaps`；翻转时保留 pending 并设置 `hasRemaining = true`。
- 已移除 `RetryEventRegistrations` 分支，避免 Actor goroutine 与 worker 并发调用 `syncPendingOnce`。

### 3. `eventStream` 异步 RPC 取消

- `eventRegistry` 接口 `registerEventStream(ctx, path, val)` / `unregisterEventStream(ctx, path)` 已更新，全部实现与测试替身同步修改。
- `requestContextFrom(parent)`：
  - `parent == nil`：沿用 `context.WithTimeout(x.client.Ctx(), timeout)`；
  - `parent != nil`：`context.WithTimeout(parent, timeout)` + `context.AfterFunc(x.client.Ctx(), cancel)`，返回的清理函数执行 `detach()` + `cancel()`，无 AfterFunc 泄漏。
- `stopSyncWorker` 取消 `syncCtx` 后在途 `Put` / 条件 `Delete` 立即返回 `ctx.Err()`；`syncPendingOnce` 对 `ctx.Err() != nil` 提前返回 false，不记录错误日志、不触发重试。

### 4. `WithIdleTimeout` 单调时钟与刷新顺序

- `initializeScheduling` 在 `idleTimeout > 0` 时记录 `idleEpoch = time.Now()`；`monoNow()` 使用 `time.Since(idleEpoch)`，不受墙上时钟跳变影响。
- `finishDraining`：先 `markActive()`，再 `CAS(drainRunning → drainIdle)`；`invoke` defer：先 `markActive()`，再 `executionGate.leave()` 与 `unfinishedCalls.Add(-1)`。依赖 Go 原子操作的顺序一致性，保证 `onIdleTimer` 观测到空闲状态时必然读到刷新后的 `lastActive`。
- `onIdleTimer` 仍按 `drainStatus == drainIdle && unfinishedCalls == 0 && mailbox.Len() == 0 && elapsed >= idleTimeout` 判断；竞争窗口与并发 `Poison` 语义一致，已写入 `WithIdleTimeout` 注释与 README。

### 5. 其余项

- `system_envelope.go`：停机拒收分支对 `*processorMailBox` 使用 `mb.enqueue(rejection)`，忽略 `PushResult`，关闭/满时静默；非真实 mailbox 的测试替身仍走 `proc.send`。
- `provider_member.go`：`register(startCtx, addr, rev) (int64, error)` 在抢 ID 失败后 `nextRev, err := x.loadMembers(); rev = nextRev`，成功时返回 `rev`；`provider_etcd.start` 将返回值传给 `watchMembers`。
- 地址端口校验：`WithGRPCAdvertiseAddr` 与 `resolveAdvertiseAddr` 均要求 `net.SplitHostPort` 成功、端口非空且 `strconv.ParseUint(port, 10, 16)` 成功；`0` 在 `resolveAdvertiseAddr` 中替换为实际监听端口；通配 host 在配置入口被拒绝，在 `resolveAdvertiseAddr` 中仍保留回退 `advertiseHost()`。
- 分片填充：`pendingShard` 使用 `pendingShardBody` + `[64 - unsafe.Sizeof(pendingShardBody{})%64]byte`；`ConcurrentMapShared` 使用 `concurrentMapShardBody[int, int]` 计算填充。当前结构体在 amd64 与 386 下步长均为 64B。

---

## 四、残留观察项（不阻塞合入，建议 Gemini 确认或记录）

### R-1（低）`event_stream.go` 停机分支的 `hasRemaining` 语义
- **位置**：`event_stream.go:274-282`（`syncPendingOnce` 中 `isStopping() && wantRegistered` 分支）
- **现象**：若进入该分支后 `desiredRegistered[event]` 恰好翻转为 false，则条件 `x.desiredRegistered[event] == wantRegistered` 不成立，`pendingEventSync[event]` 保留，但函数未设置 `hasRemaining = true`。
- **影响**：仅在系统停止阶段发生；worker 随后会被 `PreStop` 的 `stopSyncWorker` 取消，不会产生重试或泄漏。逻辑一致性上可补充 `hasRemaining = true`。
- **建议**：若追求严谨，可在该分支条件不成立时设置 `hasRemaining = true`；或在注释中说明停机期不再重试。

### R-2（低）最终退订仍依赖 lease 撤销 / TTL 清理
- **位置**：`event_stream.go:78-84`（`PreStop`）、`event_stream.go:391`（`stopSyncWorker`）
- **现象**：业务 Actor 在 `PreStop` 中调用 `Unsubscribe` 产生的 `enqueueEventSync(event, false)` 若尚未被 worker 执行，`PreStop` 取消 `syncCtx` 后不会补发。
- **影响**：
  - 正常系统停机且 `businessDrained=true`：`provider.stop(true)` 撤销 lease，event_stream 键随 lease 原子删除，无残留；
  - `businessDrained=false`：`provider.stop(false)` 取消 keepalive，lease 在 TTL 后过期并清理键（默认 10s）；
  - 独立停止 `eventStream` 无法通过公开 API 触发（`System.eventStream` 未导出）。
- **建议**：在响应报告或 `CHANGELIST.md` 中明确“停机期未发出的退订依赖 lease 撤销/过期清理”，与当前实现保持一致；无需额外改动。

### R-3（低）`system_envelope.go` 写流 `remote == nil` 的极窄窗口
- **位置**：`system_envelope.go:66-78`、`stream_write.go` `Receive` 的 `x.remote == nil` 分支
- **现象**：若写流 proc 已注册但 `Started()` 尚未完成或失败、`x.remote == nil` 且 mailbox 尚未被 `closeAdmission` 关闭，`mb.enqueue(rejection)` 会 PushOK，随后 `streamWriteActor.Receive` 走 `x.remote == nil → deadLetter`，仍可能产生一条框架内部死信。
- **影响**：需要“停机与写流 Actor 初始化交错”的极窄窗口；测试 `TestDrainInboundRejectionClosedWriteStreamNoSecondDeadLetter` 已覆盖 mailbox 已关闭的主路径。
- **建议**：可接受；如需彻底消除，可在 `recvEnvelope` 停机分支仅对已通过 `Started` 且 `remote != nil` 的写流投递，或提供静默失败路径。

### R-4（低）`WithGRPCAdvertiseAddr` 前导零端口规范化
- **位置**：`config_with.go:157-179`、`internal/remote/stream_server.go:140-159`
- **现象**：`ParseUint("080", 10, 16)` 通过，配置中保存原始字符串 `"host:080"`；`resolveAdvertiseAddr` 校验 `portNum` 后仍使用原始 `port` 字符串（非 0 时）。
- **影响**：实际 `net.Dial` 通常接受前导零端口，但对外公布字符串不统一；非正确性问题。
- **建议**：可选在 `resolveAdvertiseAddr` 中使用 `strconv.FormatUint(portNum, 10)` 输出规范化端口。

### R-5（低）测试时序余量
- **位置**：`cross_review_fixes_test.go` `TestIdleTimeoutRefreshesBeforeIdleAndSurvivesSuspendedAsk`
- **现象**：慢 handler 测试 `idleTimeout=80ms`、handler sleep `110ms`，完成后的 40ms 观察窗口依赖实际调度；挂起 Ask 测试 `idleTimeout=70ms`、观察窗口 30ms。
- **影响**：本机 `-race -count=5` 稳定通过；高负载 CI 上极端调度抖动可能导致偶发失败。
- **建议**：如遇 CI 抖动，可将观察窗口相对 `idleTimeout` 的比例放宽或使用同步信号替代 sleep；不阻塞合入。

---

## 五、请 Gemini 复核的检查清单

1. **P1-1**：确认 `system_life.go:46-73` 的 `stopping` 通道在 `beginShutdown`、`commitStart` 失败、`drainAllActors` 三处关闭且幂等；确认 `kind_opts.go:44-77` 的退避截断逻辑符合预期（`max(backoff, 30s)`、无溢出）。
2. **P1-2 / P2-2**：确认 `broadcastPublish` 本机 `onPublish` + 远端 `getRemoteActorsByEvent` 排除本节点的组合不会产生重复或遗漏；确认 `syncPendingOnce` 的 `matched` 判断覆盖 desired 翻转场景。
3. **P1-3 / C2**：确认 `provider_etcd.requestContextFrom` 在 `parent` 取消与 `client.Ctx()` 取消两种情况下都能及时终止 `Put` / `Txn`；确认 `stopSyncWorker` 等待路径无 goroutine 泄漏。
4. **C3**：确认 `markActive` 位于 `CAS(running→idle)` 与 `unfinishedCalls.Add(-1)` 之前，且 `monoNow` 只依赖 `idleEpoch` 单调基线；确认 `onIdleTimer` 的竞争窗口与文档契约一致。
5. **C4**：确认 `WithGRPCAdvertiseAddr` 与 `resolveAdvertiseAddr` 的端口校验规则一致（空端口、非数字、负数、溢出、`0` 回填）。
6. **P2-6**：确认 `register` 返回的 `rev` 在多次抢 ID 失败后始终是最新 `loadMembers()` 的 revision。
7. **P2-4**：在目标平台（amd64 与 386）确认 `pendingShard` 与 `ConcurrentMapShared` 步长为 64B；确认注释表述不再声称起始地址对齐。
8. **残留项 R-1 ~ R-5**：请确认是否采纳或记录为已知限制，尤其是 R-2 的 lease 清理语义是否需要在文档中明确。

---

## 六、结论

- 响应报告 `docs/cross-review-resolution-2026-12-21.md` 中的声明与当前代码一致，Claude 复审的 P1-1 ~ P1-4、P2-1 ~ P2-7 与 Codex 复审的 C1 ~ C6 均有对应实现或明确理由。
- 新增 8 组验收测试覆盖了此前指出的关键失败场景，`go build`、`GOARCH=386 go build`、`go vet`、`go test -race -count=1 ./...`、目标测试 `-race -count=5`、`examples` 测试全部通过。
- **结论：可以合入**；第四节 R-1 ~ R-5 为低影响边界项，建议在合入前确认或记录，不作为阻塞条件。
