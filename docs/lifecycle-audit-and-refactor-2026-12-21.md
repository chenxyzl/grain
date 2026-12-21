# 生命周期状态机重构与全仓排查报告

日期：2026-12-21（已结合两份复核意见修订并落完低风险清理项）

## 背景

此前为修复集群注册退避在停机期间无法提前打断的问题，在 `systemLifecycle` 中补入了 `stopping chan struct{}`、`stoppingClosed bool`、`closeStoppingLocked()`、`markStopping()` 以及全局回退通道 `closedChan`。这使系统生命周期出现了“阶段枚举”与“通知通道/开关”两套分散同步的状态。

本次工作分为两部分：
1. 重构并统一 `systemLifecycle`，以 `systemPhase` 作为唯一真相源驱动里程碑通道关闭，并根据复核意见补齐终态守卫、显式 `switch`、真实并发竞态测试与 `CHANGELIST.md`。
2. 对仓库内其余所有带生命周期管理的模块做全量排查，完成了低风险的 `eventStream` / `providerEtcd` 清理，并将热路径拆分类改动明确标注为暂缓。

---

## 一、已完成改动：`systemLifecycle` 状态机统一与复核收口

### 1.1 设计取舍：为什么保留 2 根通道，但合并全部状态控制

在 Go 中，`select` 对每个**不同步唤醒的等待条件**都需要独立的 `<-chan struct{}`：
- `stopping`：系统**开始停机**时（首次进入 `Stopping` / `Draining` / `Stopped`）立即关闭，用于打断停机前的等待（如集群注册退避）。
- `done`：系统**完成清理**时（进入 `Stopped`）关闭，对应公开 API `System.Done()`。`System.Shutdown(ctx)` 在 `done` 关闭后返回最终停机错误，也可能因调用方 `ctx` 取消提前返回（后台清理继续）；若排空超时返回 `ErrDrainTimeout`，部分处理函数可能在 `Done()` 关闭后继续执行。

这两者触发时机不同（排空前 vs 排空后），无法折叠为单根 channel；原有代码显得凌乱的根因是**阶段推进与通道关闭分离**，以及 `System` 与 `systemLifecycle` 职责越界。

### 1.2 生产路径状态图与不变量

下图表示**生产代码路径**（经 `beginStart` / `commitStart` / `beginShutdown` / `finishStop`）的合法状态流转：

```mermaid
stateDiagram-v2
    [*] --> systemCreated
    systemCreated --> systemStarting : beginStart
    systemCreated --> systemStopping : beginShutdown [close stopping]
    systemStarting --> systemRunning : commitStart(ok)
    systemStarting --> systemStopping : commitStart(err) / beginShutdown [close stopping]
    systemRunning --> systemDraining : beginShutdown [close stopping]
    systemStopping --> systemStopped : finishStop [close done]
    systemDraining --> systemStopped : finishStop [close done]
    systemStopped --> [*]
```

统一后的关键不变量：
- **唯一写入口与停机里程碑不可逆**：所有阶段写操作统一经过持锁的 `setPhaseLocked(next)`。底层校验禁止“从 `systemStopped` 迁出”与“从停机态回退至非停机态”，保证停机里程碑不可逆；仅测试使用的 `setPhase` 已迁至 [system_life_test.go](../system_life_test.go)（测试中会直接设置 `Running`/`Draining`/`Stopped`），生产代码无法绕过生命周期方法。
- **自动闭环与显式判断**：`isStopping()` 保留显式 `switch`（不依赖枚举顺序）。仅当 `!prev.isStopping() && next.isStopping()` 时关闭 `stopping`；仅当 `next == systemStopped` 时关闭 `done`。停机里程碑不可逆从结构上保证每根通道最多关闭一次，彻底消除 `stoppingClosed` 与手工配对调用。
- **终态错误不可变与内存序**：
  - `phase.Store(next)` 先于 `close(stopping)`，因此 `<-stoppingChan()` 唤醒后读取 `isStopping()` 必为 `true`。
  - `finishStop` 持锁先检查 `l.current() == systemStopped` 再写入 `stopErr` 并进入 `systemStopped`，确保只有首次 `finishStop` 生效；`stopErr = err` 与 `phase.Store(systemStopped)` 均先于 `close(done)`，因此 `<-done` 返回后读取 `stopErr` 天然无数据竞争。
- **封装边界**：所有阶段写入、互斥锁操作与 `stopErr` 读写都收敛在 `*systemLifecycle` 方法中；`Done()`（L262）和 `stoppingChan()`（L85）仅直接读取初始化后不可变的通道字段。

### 1.3 改动文件清单

| 文件 | 改动说明 |
| ---- | ---- |
| [system_life.go](../system_life.go) | 删除 `stoppingClosed`、`closeStoppingLocked()`、`markStopping()`、`closedChan` 与生产侧 `setPhase`；`isStopping()` 保持显式 `switch`；新增 `newSystemLifecycle()`、`setPhaseLocked()`，将 `beginShutdown`、`finishStop`（带终态幂等守卫）、`waitDone` 收敛到 `*systemLifecycle`（L20-L188、L262-L297）。 |
| [system.go](../system.go) | `newSystem` 改为调用 `newSystemLifecycle()` 初始化生命周期字段（L68-L73）。 |
| [system_drain.go](../system_drain.go) | 移除 `drainAllActors()` 入口处的 `x.lifecycle.markStopping()`（所有生产停机路径均在进入 `cleanup` 前已通过阶段切换关闭 `stopping`，同时避免直接调用 `stopActors()` 时把 `stopping` 关闭却把 `phase` 留在 `systemRunning` 的不一致状态）。 |
| [kind_opts.go](../kind_opts.go) | 简化 `defaultRegisterToCluster` 退避等待分支：利用 Go `select` 忽略 `nil` channel 的语义，去掉多层 `if sys != nil / if stopCh != nil` 嵌套（L54-L69）。 |
| [system_life_test.go](../system_life_test.go) | 收纳仅测试使用的 `setPhase` 辅助方法；新增 `TestSystemLifecycleMilestoneChannels`，覆盖正常启停、串行模拟启动取消 + `commitStart` 回滚、直接跃迁至 `systemStopped`、`finishStop` 重复调用保留首错与并发 `waitDone`、以及真实双 goroutine 并发竞争 `beginShutdown` 与 `commitStart`（100 轮 `-race` 验证仅清理一次）。 |
| [event_stream.go](../event_stream.go) | 删除未使用的 `syncCtx` 死字段及与 `syncCancel != nil` 等价的 `syncStarted` 布尔开关，保留 `stopSyncWorker` 原有“先清字段再取消并等待退出”语义（L35-L44、L330-L403）。 |
| [provider_etcd.go](../provider_etcd.go) | 将 `cancelFunc` / `cancelLife` 重命名为 `cancelKeepAlive` / `cancelClient`，在 `releaseEtcd` 中对称取消并置 `nil`，保留 `stopping atomic.Bool`（L25-L31、L62-L170）。 |
| [CHANGELIST.md](../CHANGELIST.md) | 文末追加 2026-12-21 条目，记录本轮生命周期统一与字段清理及 `drainAllActors` 行为细节。 |

---

## 二、全仓生命周期排查汇总与决策状态

| 优先级 | 模块 | 位置 | 发现问题 | 当前状态 |
| ---- | ---- | ---- | ---- | ---- |
| **高** | `eventStream` 异步同步协程 | [event_stream.go](../event_stream.go#L35-L44) | `syncCtx` 为未读取死字段；`syncStarted` 与 `syncCancel != nil` 等价。 | **已完成**（保留平铺结构，暂不拆出 `eventSyncWorker`）。 |
| **中** | `providerEtcd` 取消句柄与清理 | [provider_etcd.go](../provider_etcd.go#L25-L31)、[L134-L170](../provider_etcd.go#L134-L170) | `cancelFunc` / `cancelLife` 命名模糊；`cancelLife` 取消后未对称置 `nil`。 | **已完成**（改名 `cancelKeepAlive` / `cancelClient` 并对称置空；保留 `stopping`）。 |
| **中（暂缓）** | `processorMailBox` 空闲钝化 | [processor_mailbox.go](../processor_mailbox.go#L27-L32)、[L76-L144](../processor_mailbox.go#L76-L144) | 6 个 `idle*` 字段与 7 个方法直接平铺在 `processorMailBox` 上。 | **暂缓**：处于消息调度热路径且与 `CAS(drainIdle)`/`unfinishedCalls` 同步顺序紧耦合，现阶段无需为了美观引入热路径改动风险；后续若有新功能需求再抽离并附基准回归。 |
| **低（暂缓）** | `eventSyncWorker` 结构体拆分 | [event_stream.go](../event_stream.go#L35-L44) | 异步同步字段与 Actor 字段同在 `eventStream` 上。 | **暂缓**：清理掉 2 个冗余字段后已足够简洁。 |
| **低（不做）** | `streamWriteActor` 连接关闭 | [stream_write.go](../stream_write.go#L109-L144)、[L193-L204](../stream_write.go#L193-L204) | `PreStop` 与 `sendToRemote` 失败分支重复关闭 `x.conn`。 | **不做**：代码量极小，无明显收益。 |

关于 `providerEtcd.stopping` 不可删除的说明：`releaseEtcd(revokeLease=true)` 必须先标记 `stopping = true` → 取消 `KeepAlive` → 使用仍存活的 `x.client` 执行 `Revoke(leaseId)` → 最后才 `client.Close()` 与 `cancelClient()`。取消 `KeepAlive` 会立即唤醒 `keepAlive` 协程，此时 `client.Ctx()` 尚未取消，协程必须依靠 `stopping` 区分主动停机与真实租约丢失，避免误触发 `x.fail`。

---

## 三、已排查但不建议强行合并的模块

1. **`actorLifecycleState`（[processor_lifecycle.go](../processor_lifecycle.go)）与 `mailboxScheduler.drainStatus`（[processor_scheduler.go](../processor_scheduler.go)）**
   - `lifecycleState` 仅在执行权内串行读写（精确决定是否执行 `PreStop`）；`stopRequested atomic.Bool` 供任意协程非阻塞触发停机；`drainStatus` 负责调度权 CAS 与排空终态。三者并发所有权不同，合并会抬高验证成本。
2. **`registry`（[registry.go](../registry.go)）**：`closed atomic.Bool` 配合 `registrationMu` 保护关闸与排空等待者安装，语义单一清晰。
3. **`timerGroup`（[timer.go](../timer.go)）**：单锁 `mu` + `closed bool` + `timers map`，已是最简实现。
4. **`pendingRequests`（[system_ask.go](../system_ask.go)）**：32 分片各自持有 `mu` + `closed bool`（带 64B 缓存行填充），服务于高并发热路径与 `wakePendingAsks` 的线性一致性。
5. **`RpcService`（[internal/remote/stream_server.go](../internal/remote/stream_server.go)）**：由 `System` 单线程串行启停，仅 `gs` 与 `workerDone` 随生命周期变化，其余字段为启动期只读配置，无冗余状态。
