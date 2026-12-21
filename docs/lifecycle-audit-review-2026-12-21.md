# 生命周期审计与重构文档复核（2026-12-21）

**结论：基本合理，可以按文档方案推进；有 6 处小问题建议先修正再合入。**

复核对象为 [lifecycle-audit-and-refactor-2026-12-21.md](lifecycle-audit-and-refactor-2026-12-21.md) 及当前工作区相对 `b778711` 的未暂存改动（`system_life.go`、`system.go`、`system_drain.go`、`kind_opts.go` 修改，`system_life_test.go` 新增）。以下行号以当前工作树为准。

- **环境**：Go `1.27.0`，`linux/amd64`
- **方式**：逐文件阅读实现 + 逐条对照文档描述 + 执行验证命令

---

## 一、验证命令与实际结果

以下命令均在当前工作树实际执行并通过：

```bash
go build ./...
go vet ./...
go test -race -count=1 ./...
cd examples && go test -count=1 ./...
```

实测结果：

- `go test -race -count=1 ./...`：`grain` 10.117s，`internal/gonet` 1.105s，`internal/message` 1.012s，`internal/remote` 1.914s，`internal/ringbuffer` 1.037s，`internal/safemap` 1.050s，`internal/uuid` 1.104s，全部 `ok`
- `go build ./...`、`go vet ./...` 退出码 0
- `examples` 模块编译与测试通过（无测试文件）

---

## 二、核对通过的部分

1. **改动清单与 diff 一致**。仅涉及文档 1.3 节表格所列 5 个文件，无额外改动。
2. **状态机与内存序分析成立**：
   - `setPhaseLocked`（[system_life.go:59-74](../system_life.go#L59-L74)）确实是唯一 phase 写入口，里程碑通道在此关闭；
   - `finishStop`（[system_life.go:163-168](../system_life.go#L163-L168)）在 `close(done)` 之前写入 `stopErr`，`waitDone` 在 `<-done` 返回后无锁读取 `stopErr` 无数据竞争；
   - `beginShutdown` 在 `systemStarting` 阶段调用 `cancelStart`，且 `commitStart` 通过 `context.Cause(startup)` 强制返回非 nil 错误，不会出现 `systemStopping → systemRunning` 回退；
   - `stopping` 与 `done` 触发时机不同（排空前 vs 排空后），保留两根通道的理由成立。
3. **删除 `drainAllActors` 中的 `markStopping()` 合理**。生产停机路径都在进入 `cleanup` 前经 `beginShutdown` 完成阶段切换并关闭 `stopping`；`drainAllActors` 直接调用方只有测试和 `stopActors`。
4. **第二部分待优化项的代码锚点属实**：
   - `eventStream.syncCtx` 仅在 [event_stream.go:342](../event_stream.go#L342) 赋值，全仓无读取；`syncStarted` 与 `syncCancel != nil` 同构（[L331-L407](../event_stream.go#L331-L407)）；
   - `processorMailBox` 确有 6 个 `idle*` 字段（[processor_mailbox.go:27-32](../processor_mailbox.go#L27-L32)）和 7 个方法（[L76-L144](../processor_mailbox.go#L76-L144)）；测试中仅 `cross_review_fixes_test.go:267,316` 两处访问 `proc.idleArmed`；
   - `providerEtcd` 的 `cancelFunc`/`cancelLife` 命名与 `releaseEtcd` 未对称置空属实（[provider_etcd.go:26-27](../provider_etcd.go#L26-L27)、[L134-L167](../provider_etcd.go#L134-L167)）；`stopping` 不可删的理由与 [provider_lease.go:71](../provider_lease.go#L71) 的实际逻辑一致；
   - 第 3 节 `actorLifecycleState`、`drainStatus`、`registry`、`timerGroup`、`pendingRequests` 的并发所有权描述准确。

---

## 三、需要修正的问题

| 编号 | 级别 | 位置 | 问题 | 建议 |
| ---- | ---- | ---- | ---- | ---- |
| R1 | P2 | `CHANGELIST.md` | 本次重构未追加变更记录，违反 `AGENTS.md` 的 “Change history” 要求；最后一条是上一轮的交叉复审修复。 | 在文末追加 2026-12-21 条目，说明 `systemLifecycle` 统一、`stopping` 通道语义，以及“直接调用 `drainAllActors` 不再关闭 `stopping`”这一行为变化。 |
| R2 | P2 | [system_life.go:31](../system_life.go#L31) | `isStopping()` 改为 `p >= systemStopping`，重新依赖枚举顺序；而 2026-12-18 的变更记录明确写过“移除状态判断对枚举顺序的依赖”。后续调整枚举顺序会悄悄改变语义。 | 在 `systemPhase` 枚举处加注释固定“停机态连续且位于末尾”的约束，或恢复显式 `switch`。 |
| R3 | P3 | 文档 1.2 节 | 状态机图与“校验单调性”措辞强于实现：`setPhaseLocked` 只拒绝“从 Stopped 迁出”和“停机态回退到非停机态”，并不拒绝 `Created → Running/Draining` 等前向跳变（测试中 `setPhase(systemRunning)` 等正依赖此行为）。 | 将措辞改为“保证停机里程碑不可逆”，并在图注说明测试会直接设置 Running/Draining。 |
| R4 | P3 | [system_life_test.go:59-87](../system_life_test.go#L59-L87) | 文档称“启动中并发 `Shutdown` + `commitStart`”，实际是串行调用，没有真实的 goroutine 竞争 `l.mu`。 | 要么将文档措辞改为“串行模拟”，要么补一个真正并发执行 `beginShutdown` 与 `commitStart` 的 `-race` 用例。 |
| R5 | P3 | 文档 3.5 节 | 称 `RpcService` “仅持有 `gs` 与 `workerDone`”不准确，实际还有 `iRpcReceiver`、`onFatal`、`logger`、`listenAddr`、`advertiseAddr`、`addr`、`serverOptions`（[stream_server.go:21-37](../internal/remote/stream_server.go#L21-L37)）。 | 改写为“仅 `gs` 与 `workerDone` 随生命周期变化，其余为启动期只读配置”。 |
| R6 | P3 | 文档 1.3 节 | 行号有轻微漂移：`Shutdown`/`cleanup` 实际位于 [system_life.go:261-292](../system_life.go#L261-L292)，文档写的是 L252-L292。 | 顺手修正。 |

---

## 四、对第二部分待决策优化项的意见

优先级排序合理，三项建议均属实且低风险，同意按文档第四节顺序推进。补充两点：

1. **`idleTracker` 抽取需带基准验证**。`markActive`、`ensureIdleTimerArmed`、`onIdleTimer` 位于消息处理热路径，抽成独立值类型后建议对比改动前后 `BenchmarkRingBufferPushPop` 及处理器相关基准的 ns/op、B/op、allocs/op，确认无分配或调用开销回退再合入。
2. **`eventStream` 拆分建议一步到位还是分两步由维护者决定**。删除 `syncCtx`/`syncStarted` 是纯清理；抽 `eventSyncWorker` 涉及 9 个字段重新归属，建议先只做清理、跑满 race 测试后再评估是否值得拆分。

## 五、验收建议

推进第二部分改动时，每步至少执行：

```bash
go build ./...
go vet ./...
go test -race -count=1 ./...
cd examples && go test -count=1 ./...
```

涉及 `processorMailBox` 热路径时，追加 `go test . -run '^$' -bench . -benchmem` 并与基线对比。
