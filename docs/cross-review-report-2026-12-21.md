# Grain 修复报告交叉复审报告（2026-12-21）

本文档是对 `docs/review-and-fix-report-2026-12-21.md` 及其对应 staged 改动（`git diff --cached`，46 files，+1938 / -605）的独立交叉复审结论。复审范围包括：修复方案的正确性、边界条件、并发/停机语义、API 兼容性、以及报告自身描述与代码的一致性。

- **复审环境**：Go 1.27.0 (`linux/amd64`)，当前分支 `main`
- **复审基线**：`HEAD = 0fa6e41`，待复审改动位于暂存区
- **复审方式**：逐文件阅读 staged diff + 关键路径源码核对 + 构建/静态检查/竞态测试

---

## 一、验证结果

以下命令均在复审时实际执行并通过：

```bash
go build ./...
go vet ./...
go test -race -count=1 ./...
cd examples && go build ./...
```

结果：

- 根模块全部包测试通过（含 `-race`）
- `examples` 模块构建通过
- 报告中的变更规模描述（45 个源码/文档文件，+1706 / -605，不含报告本身 232 行）与 `git diff --cached --stat` 一致

---

## 二、总体结论

修复方向与核心设计正确，大部分 P0/P1/P2 项实现与报告描述一致，尤其是：

- 跨 System `Ask` 的 pending 归属修正（`request_helper.go`）
- `isCluster()` 短路避免本地 Actor 误注册 etcd 锁（`kind_opts.go`）
- `Receive` panic 立即回复等待中的 Ask（`execution.go`）
- `streamWriteActor` 发送失败状态清理与 EOF 等待上限（`stream_write.go`）
- `drainAllActors` 区分业务排空与基础设施排空（`system_drain.go` / `system_life.go`）
- `pendingRequests` 分片关闭的线性化（`system_ask.go`）
- `routingGeneration` 按 kind 预建索引与原 `resolveAddress` 语义等价（`routing_resolver.go` / `addr_hash.go`）
- 公开 API nil 防护、日志 `*slog.Source` 安全断言、成员 Watch 自动恢复、NodeExtData 校验与事件解析

但发现 **4 个中等及以上风险的问题**，以及若干低风险/健壮性问题，建议在合入前处理或明确记录。

---

## 三、问题清单

### P1-1（中高）：`defaultRegisterToCluster` 的停机提前退出实际不生效

- **位置**：`kind_opts.go:50-57`
- **现象**：

```go
timer := time.NewTimer(wait)
if sys := ref.ownerSystem(); sys != nil {
    select {
    case <-timer.C:
    case <-sys.Done():
        timer.Stop()
        return ErrSystemStopping
    }
}
```

`System.Done()` 对应 `x.lifecycle.done`，只在 `cleanup` 最后才关闭（`system_life.go:246`）。而 `cleanup → drainAllActors → drainPhase` 正在等待这个 Actor 离开 `Started()`。因此 **只要该 Actor 还活着，`sys.Done()` 就不会关闭**，select 的 `Done` 分支在正常停机中不可达，只能等 `timer.C` 到期后再由后面的 `sys.isStopping()` 返回。

- **失败场景**：
  - 用户配置 `WithClusterRegisterRetry(5, 5*time.Second)`（等待 5+10+20+40s）。停机发生在退避等待期间时，`drainPhase` 会一直等到 `shutdownTimeout` 超时。
  - `businessDrained=false` 导致 `provider.stop(false)` **不撤销 etcd lease**，`Shutdown` 返回 `ErrDrainTimeout`，与报告 P0-5 / P1-1 期望的“系统停机时提前中止抢锁等待、业务排空后可安全撤销 lease”相违背。
  - 即使用默认退避（100/200ms），若用户配置了较小的 `WithShutdownTimeout`（如 100ms），也会触发同样的超时路径。
- **附带问题**：`wait := backoff * (1 << (i - 1))` 在 `attempts` 很大时会移位溢出（得到 0 或负数），退避退化成立即重试。
- **建议**：
  1. 在 `beginShutdown` 时关闭一个“停机开始”通道（例如 `lifecycle.stoppingCh`），注册重试等待监听该通道；或改为短周期轮询 `sys.isStopping()` 的等待方式，不依赖 `Done()`。
  2. 对指数退避做上限截断（如 `maxBackoff`），避免移位溢出。

---

### P1-2（中）：`eventStream` 异步化破坏了 `Subscribe → PublishGlobal` 的本机投递顺序

- **位置**：`event_stream.go:101`（`subscribe`）、`event_stream.go:136`（`broadcastPublish`）、`event_stream.go:245` / `310`（`syncPendingOnce`）
- **现象**：
  - 旧实现中，`subscribe` 在 Actor `Receive` 内同步调用 `syncEventRegistration`，etcd Put 成功后才返回；成功时同步执行 `eventStreamMaps.GetOrCreate(event, ...).Set(x.nodeId, x.Self())`。因此同一系统后续入队的 `PublishGlobal` 消息被处理时，本节点一定已在 `eventStreamMaps` 中。
  - 新实现中，`subscribe` 只更新 `x.sub` 并 `enqueueEventSync` 就返回；`eventStreamMaps` 要等后台 worker 的 etcd Put 成功后才写入（`event_stream.go:310`），或由 etcd Watch 回放写入。
- **失败场景**：

```go
sys.Subscribe(ref, &message.Hello{})
sys.PublishGlobal(&message.Hello{})
```

两条消息按序进入 eventStream Actor 邮箱。第一条处理时只入队异步同步即返回；第二条 `broadcastPublish` 读 `eventStreamMaps` 时本节点条目很可能尚未写入，导致**本机订阅者漏收这次全局事件**。旧实现不会出现该窗口。`examples/pubsub` 明确标注 `PublishGlobal` 是“actor can recv”。

- **建议**（二选一）：
  1. 在 `subscribe` / `unsubscribe` 中乐观维护本机 `eventStreamMaps` 条目（etcd 同步仍保持异步）；同步失败时再由 worker 回滚/修正。
  2. 或让 `broadcastPublish` 对本机合并读取 Actor 私有的 `x.sub[eventName]`（需注意与 `eventStreamMaps` 中本节点条目去重）。

---

### P1-3（中）：`eventStream.PreStop` 的等待可能超出停机预算，且最终退订可能丢失

- **位置**：`event_stream.go:78`（`PreStop`）、`event_stream.go:380`（`stopSyncWorker`）
- **现象**：
  - `stopSyncWorker` 先 `cancel()` 再 `<-done` 等待 worker 退出；但 worker 可能正阻塞在 `provider.registerEventStream/unregisterEventStream`，该 RPC 使用 `requestContext()`（`etcdRequestTimeout`，默认 3s），**不随 `syncCtx` 取消**。
  - 若用户配置 `WithEtcdRequestTimeout` 大于 `WithShutdownTimeout`，或 etcd 不可达导致 RPC 阻塞到超时，events 阶段 drain 会超时，`Shutdown` 返回 `ErrDrainTimeout`。
  - 业务 Actor 在 `PreStop` 中调用 `Unsubscribe` 只是入队 + `enqueueEventSync`；eventStream Actor 处理完后立刻进入 `PreStop` 取消 worker，尚未执行的退订 RPC 会丢。
- **补充影响**：系统正常停机且 `businessDrained=true` 时 lease 撤销会清理 event_stream 键；但若是单独 `Poison(eventStreamRef)`（节点 lease 仍在续期），残留的 event_stream 键会长期存在，其他节点仍会把全局事件路由到已不存在的 eventStream Actor ID。
- **建议**：
  1. 给 `PreStop` 的同步 flush 一个有界预算（基于 `shutdownTimeout` 或 etcd 超时取较小值），必要时用可取消的 provider 调用。
  2. 在 eventStream `PreStop` 中尽量同步落盘尚未收敛的 `pendingEventSync`（至少对 `desiredRegistered == false` 的退订做一次 flush）。
  3. 单独 poison eventStream 的场景下，清理本节点全部 event_stream 注册（或明确文档说明依赖节点 lease 清理）。

---

### P1-4（中）：`WithIdleTimeout` 未考虑 Actor 自有定时器，钝化会静默取消它们

- **位置**：`processor_mailbox.go:61-63`（`closeAdmission`）、`processor_mailbox.go:108`（`onIdleTimer`）、`baseactor.go:114-129`（`ScheduleOnce/ScheduleRepeated`）
- **现象**：
  - `BaseActor.ScheduleOnce/ScheduleRepeated` 的定时器挂在 `processorMailBox.timers`（`timerGroup`）上。
  - `closeAdmission()` 会执行 `p.timers.stop()`，取消所有挂载定时器；`onIdleTimer` 判断空闲时只检查 `drainStatus`、`unfinishedCalls`、`mailbox.Len()`、`lastActive`，不检查是否存在尚未触发的定时器。
- **失败场景**：
  - Actor 配置 `WithIdleTimeout(1s)`，并在 `Started` 中 `ScheduleOnce(5s, msg)`；1s 后 Actor 被钝化，`closeAdmission` 取消该定时器，`msg` 永远不会发出。
  - 集群 Grain 重新激活后也不会恢复原定时器，属于静默行为丢失。
  - 周期定时器若间隔大于 `idleTimeout` 同样会被提前钝化取消。
- **建议**：
  1. 给 `timerGroup` 增加活跃定时器计数，`onIdleTimer` 在存在未触发定时器时视为 busy 并 rearm；或
  2. 在 `WithIdleTimeout` 文档中明确约束（`idleTimeout` 必须大于业务定时延迟，且钝化会取消未触发定时器）。

---

### P2-1（中低）：远程 `Poison` 在发送端写流邮箱仍可能被丢弃

- **位置**：`system_delivery.go:90`（`sendToRemote`）、`system_delivery.go:58`（`sendToLocal`）、`system_delivery.go:8`（`tellWithSender`）
- **现象**：P0-4 只在接收端（`tellWithSender` 集群本地快路径、`sendToLocal` 命中已有 proc）把 `*message.Poison` 直接交给 `proc.poison()`。但发送端 `Poison(ref)` 对远端目标仍走 `tell → sendToRemote → streamWriteActor` 邮箱入队；当发送端该对端写流邮箱溢出（默认上限 16384）、或 writer 已断连/已 poison 时，Poison 依旧走 `toDeadLetter` 丢失。
- **建议**：若要求远程 Poison 不可丢，在 `sendToRemote` 同样对 `*message.Poison` 走控制通道/优先投递（或独立于业务消息的控制队列）；否则在报告中明确 P0-4 仅解决接收端满邮箱问题。

---

### P2-2（低）：`syncPendingOnce` 成功后本机 map 更新未校验 desired 是否翻转

- **位置**：`event_stream.go:300-312`
- **现象**：RPC 返回后，即使 `x.desiredRegistered[event] != wantRegistered`（已设置 `hasRemaining=true`），仍无条件执行：

```go
if wantRegistered {
    x.eventStreamMaps.GetOrCreate(event, ...).Set(x.nodeId, x.Self())
} else if actors, ok := x.eventStreamMaps.Get(event); ok {
    actors.Delete(x.nodeId)
}
```

- **失败场景**：
  - 订阅后立即退订：Put 在途期间 desired 翻为 false；Put 成功后仍把本节点写入 `eventStreamMaps`，下一轮（通常一个 RPC 时长，若通知消费异常最长到 1s 重试间隔）才会删除。窗口内本机已退订 Actor 仍会收到 `PublishGlobal` 事件。
  - 退订后立即重订阅：Delete 成功后仍删除本机 map 条目，下一轮才恢复，窗口内漏收全局事件。
- **建议**：将本机 `eventStreamMaps` 更新与 `desiredRegistered` 判断放在同一锁内，仅在状态仍匹配时更新；或采用 P1-2 的乐观更新方案，把本机 map 与 `x.sub` 同步维护。

---

### P2-3（低）：停机拒收远端 Ask 仍可能产生二次死信

- **位置**：`system_envelope.go:68-70`
- **现象**：`recvEnvelope` 停机分支现在检查 `route.stream != nil` 且 `registry.lookup(route.stream.ID()) != nil` 后才 `proc.send(...)`。但如果该 stream writer proc 已存在但已 poison / mailbox 已关闭，`processorMailBox.send` 会走 `PushClosed → toDeadLetter → emitDeadLetter`；此处 `Sender` 为 `nil`，仍会为框架内部错误产生一条死信——与 P0-6“避免二次死信”的目标不一致。
- **另一面**：`proc == nil` 时直接跳过拒绝（远端 Ask 只能等 `askTimeout`）。鉴于此时 `registry.closeRegistration()` 已执行、原本 `sender.Tell` 也无法 spawn 新 writer，这一取舍可以接受，但建议在注释中写明。
- **建议**：为回程拒绝提供不产生死信的投递方式（例如检查 proc 准入状态 / 提供 silent drop 路径）。

---

### P2-4（低）：`pendingShard` 64B 对齐仅对 64 位架构成立

- **位置**：`system_ask.go:16-24`、`audit_fixes_test.go`（`TestPendingShardCacheLineAlignmentAndConcurrency`）
- **现象**：`_ [40]byte` 的填充按 64 位（`sync.Mutex` 8B + `bool` + 对齐 + `map` 8B = 24B）计算。32 位架构下 `map` 指针为 4B，`unsafe.Sizeof(pendingShard{})` 为 56，测试断言 `== 64` 会失败；注释与对齐目的也只在 64 位成立。
- **建议**：若无需支持 32 位，在注释和测试中注明仅 64 位；若需跨平台，可用 `unsafe.Offsetof`/按平台计算填充，或放宽测试断言。

---

### P2-5（低）：`grain.Ask` 带 deadline 的语义/错误类型变化未在迁移说明中强调

- **位置**：`request_helper.go:78-90`、`CHANGELIST.md`
- **现象**：
  - 外部 `grain.Ask(ctx, ...)` 传入带 deadline 的 ctx 时，不再叠加 `sys.config.askTimeout`；超时返回 `context.DeadlineExceeded` 而非 `ErrAskTimeout`。
  - 报告 checklist #6 已提出该差异，但 `CHANGELIST.md` 仍写“无需调用方破坏性迁移”。按 `errors.Is(err, ErrAskTimeout)` 判断超时的外部调用方会受影响。
- **建议**：在 CHANGELIST / README 明确列出该行为变化与迁移方式；或考虑在 `awaitReply` 中把 `ctx.DeadlineExceeded` 包装为同时满足 `ErrAskTimeout` 的错误（需评估是否影响 ctx 语义）。

---

### P2-6（低）：`register()` 抢 ID 失败后 `loadMembers()` 丢弃新 revision，启动 watch 可能从旧 revision 开始

- **位置**：`provider_member.go:54`、`provider_member.go:89`、`provider_etcd.go:106`
- **现象**：`register()` 在 ID 竞争失败时调用 `loadMembers()` 刷新 `nodeMap`，但丢弃返回的 revision；`start()` 仍用最初的 `rev` 调用 `watchMembers(startCtx, rev)`。watch 会从旧 revision 重放期间的事件：
  - 可能短暂回退节点状态（先应用历史 PUT/DELETE 再收敛到当前状态），窗口内路由可能看到已离线的节点；
  - 若期间发生 etcd compaction，`openWatch` 直接失败，导致启动失败，尽管刚刚已成功加载了最新快照。
- **说明**：这是旧逻辑遗留问题，但与本次 `loadMembers()` 整表替换叠加后影响更明显。
- **建议**：让 `loadMembers()` 更新/返回最新 revision 并由 `register()` 传出，或在 `start()` 中于 `register()` 成功后重新取当前 revision 开 watch。

---

### P2-7（低）：死代码与测试辅助方法

- `event_stream.go:89` 的 `*message.RetryEventRegistrations` 分支已无发送方（旧定时器已删除）。若有人发送该消息，会在 Actor goroutine 与后台 sync worker 并发执行 `syncPendingOnce`，建议删除该分支及对应 proto 消息（或至少不在此处调用）。
- `system_ask.go:97` 的 `pendingRequests.has` 无调用方，可删除。
- `event_stream.go:236` 的 `pendingSyncCount` 仅测试使用，属于可接受的测试辅助，但可考虑移至 `_test.go` 或保留说明。

---

## 四、报告 Cross-Review Checklist 逐项结论

1. **`pendingRequests` 分片关闭线性化**：无逃逸窗口。`registerAsk` 在分片锁内同时检查 `s.closed || x.isStopping()`；`wakePendingAsks` 按分片依次置 `closed=true` 并收集，关闭前插入的一定被收集，关闭后一定被拒绝。`wakePendingAsks` 不清理 `s.replies`，因此 `PendingAskCount()` 在唤醒后、调用方 `cancelAsk` 前会短暂非 0，属可接受的观测口径问题。
2. **`WithIdleTimeout` 与并发 Tell / 重入 Ask 竞态**：检查通过与 `p.poison()` 之间入队的消息会被 drain 后再停（等价于并发外部 Poison）；`closeAdmission` 后入队进死信，语义与外部 Poison 一致。`idleMu` 下无 timer 泄漏（`stopIdleTimer` 会 Stop + 置 nil；`onIdleTimer` 早退时 `stopRequested` 已意味着 `closeAdmission` 已执行）。**但存在 P1-4 的定时器问题。**
3. **`eventStream` 异步同步协程与停机 `PreStop` 退订**：确实会丢未执行的退订，且 `stopSyncWorker` 等待不受 shutdown 预算约束，详见 P1-3。**另外发现 P1-2 的 `PublishGlobal` 本机投递顺序回归。**
4. **`drainAllActors` 租约撤销边界**：`events` / `writers` 阶段只会出现内置 eventStream / streamWriteActor（用户 kind 被 `validateKindName` 拒绝；`lateBusiness` 计入 `businessDrained`），业务全部退出后撤销 lease 不会释放任何 grain 激活锁；event_stream 键绑定 lease，撤销会一并清理，逻辑成立。
5. **`watchMembers` 恢复期版本与成员一致性**：`stopping` 先于 `releaseEtcd` 设置，`client.Close()` 取消 `client.Ctx()`，恢复协程中的 `loadMembers/openWatch` 会及时失败返回，`workers.Wait()` 不会阻塞；`openWatch` 仅 handshake 使用传入 ctx、watch lifetime 基于 `client.Ctx()`，因此恢复时改用 `x.client.Ctx()` 正确。**另见 P2-6 的旧 revision 问题。**
6. **`askImpl` 对 `ctx.Deadline()` 的处理**：实现与报告描述一致；错误类型差异属于对外行为变化，详见 P2-5。
7. **`defaultRegisterToCluster` timer 泄漏**：无 timer 泄漏（`<-sys.Done()` 分支调用 `timer.Stop()`，`<-timer.C` 已触发，`sys == nil` 也正常触发）。**真正的问题是 `Done()` 在停机期不会提前关闭，详见 P1-1。**

---

## 五、未发现问题 / 已验证通过的重点项

- `askImpl` 跨 System 时以 `asker.ownerSystem()` 登记 pending，`newReplyRef(requestID, sys.addr, sys)` 回复路由正确；外部 `Ask` 仍回落到 `target.ownerSystem()`。
- `recoverInvokePanic` 仅在 `callReceive` 且 sender 为 Ask 时回复错误；本地回复快速路径、远端回复路由、重复回复的一次性语义均正确；panic 发生在 `suspend` 之后时 `call.resume()` 会在 defer 中先恢复执行权。
- `sendToLocal` / `tellWithSender` 本地路径的 Poison 旁路会由 drainer 先排空已入队消息再执行 `PreStop`，顺序语义与旧实现一致。
- `streamWriteActor.sendToRemote` 失败后清空 `remote/conn`、取消 ctx、自 poison，剩余消息走 `x.remote == nil` 死信路径；`PreStop` 的 `min(shutdownTimeout, 2s)` 等待上限正确。
- `drainAllActors` 的 `businessDrained` 仅包含 `business + lateBusiness`，`allDrained` 包含 `events + writers`；`cleanup` 用 `businessDrained` 决定 lease 撤销、用 `allDrained` 决定 `ErrDrainTimeout`。
- `routingGeneration.byKind` 预建索引与 `resolveAddress` 的候选集合、评分、tie-break 完全等价。
- `newDirectActorRef` / `newClusterActorRef` 直接填充 `cacheParse` 与原先 `parseCache()` 结果一致。
- `safemap.ConcurrentMap` 分片 64B 对齐、`intShardHash` 分布、移除未使用方法后仓库内无调用方。
- `provider_node_data.go` 的 `validateNodeExtSubKey`、`parseNodeExtEvent`（含嵌套 subKey 与 NodeID 解析）、`WatchNodeExtData` 空 subKey 语义正确。
- `provider_member.go` 的批量事件单次加锁发布、空事件忽略、快照整表替换、Watch 恢复/失败升级逻辑正确；`loadMembers` 空快照时版本递增保证路由缓存失效。
- `internal/remote/stream_server.go` 的 `UnimplementedRemotingServer` 嵌入、variadic server options、`SetAdvertiseAddr` 与 `host:0` 端口回填逻辑正确。
- `log.go` 的 `*slog.Source` 安全断言、公开 API nil 防护、`commitStart` 错误保留逻辑正确。

---

## 六、建议处理优先级

1. **P1-1**：修复 `defaultRegisterToCluster` 停机中止信号与退避上限（影响停机耗时与 lease 撤销正确性）。
2. **P1-2**：修复 `Subscribe → PublishGlobal` 本机投递顺序（影响事件语义）。
3. **P1-3**：给 `eventStream` 同步 worker 的停机等待加预算并处理最终退订。
4. **P1-4**：`WithIdleTimeout` 与定时器的交互（要么视为活跃，要么文档约束）。
5. **P2-1 ~ P2-7**：按需修复或在报告中明确为已知限制。
