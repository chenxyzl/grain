# Grain 重入与按需调度

## 普通消息与重入

actor 使用按需排空的 drainer：有消息时启动，同一个 goroutine 连续执行 Receive，邮箱空后退出。没有独立调度 goroutine、逐消息执行许可事件、恢复队列或 worker 池。

```text
普通消息：Pop → 取得执行许可 → 连续 Receive（无挂起 Ask 时持锁批处理）→ 归还许可
Ask：让出许可并首次交接排空职责 → 发送/等回复 → 重新取得许可 → 继续 handler
```

同步 Ask 支持 self-Ask、A→B→A 和通用重入。等待期间，不相关消息也可以插入执行，因此 Ask 前后 actor 状态可能变化。同一时刻仍只有一个持有执行许可的 goroutine 运行 actor 代码。

## 状态与职责

| 主体 | 权威状态 |
|---|---|
| Mailbox | 消息 FIFO、容量、关闭状态 |
| Processor | actor 实例，连接 mailbox、scheduler、lifecycle |
| `mailboxScheduler` | `drainStatus`、`unfinishedCalls`，内嵌执行 gate |
| `executionGate` | `sync.Mutex` 执行许可、`executionOwnerID`、`executingCall`，统一取得/释放执行权与身份校验 |
| `actorLifecycleState` | `lifecycleState`、`stopRequested`、`clusterRegistrationOwned` |
| drainer 私有 `execution` | `callKind`、`drainOwnershipTransferred`、执行作用域（通过 `sync.Pool` 复用） |
| Context | 值类型（按值传入 `Receive` 栈帧，同步 0 分配；可按值跨协程延迟 `Reply`/`ReplyError`/`Forward`，但 `Message()` 共享原 proto 对象，异步协程不得无同步访问 Actor 状态或调用 `BaseActor.Ask`；本地 Ask 的 `Sender()` 按需构造 `*ActorRef`，按 `ID()` 比较） |
| 系统 pending | 32 分片请求 ID → 池化回复等待对象，分片内关闭禁令与唤醒 |

scheduler 是负责调度的方法和状态集合，不是单独运行的协程。
`drainStatus` 为 idle/running/stopped，表示排空职责；不能据此判断是否还有挂起 handler。
`unfinishedCalls` 计数已出队但未完成的调用，包括初始化消息、等待执行许可、等待回复和正在执行的 handler。PreStop 在持有执行许可且该计数为零时单独运行。

调度状态与调用计数由多个 drainer 通过 scheduler 方法更新，需要原子操作。生命周期阶段和注册归属只在执行许可保护下访问；停止请求来自任意发送方，使用独立原子门闩。drainer 的交班标记只由其所属 goroutine 修改。

## Ask 交班协议

1. BaseActor 检查当前 goroutine 属于这个 actor 的普通 handler。
2. 注册回复等待对象。关闭系统后不再允许新注册。
3. 暂停 actor 执行作用域。第一次 Ask 将 `drainOwnershipTransferred` 置为 true，启动后继 drainer，后继继承 running 排空职责；然后归还执行许可（`executionGate.leave()`）。
4. 发送请求并等待回复、错误或超时。回复直接进入 pending，不排业务 mailbox。
5. 无论成功、失败还是 panic，先清理 pending，再重新取得执行许可并恢复作用域。
6. 原 handler 完成后退出自己的 drainer，不再取下一条消息；后继负责继续排空和停车。

同一 handler 再次 Ask 时不重复交班。若后继已经停在 idle，新入队消息会通过常规 schedule 唤醒新的 drainer。

不存在 processor 全局的 activeDS。当前 goroutine 通过执行作用域找到自己的 execution，不需要共享指针中转。

## 停车与停止的唤醒

有三个必要的检查位置，统一封装在 mailboxScheduler：

- 排空时：停止已请求且 `unfinishedCalls == 0`，尝试持许可停止。
- drainer 停车时：CAS running→idle 后重新检查邮箱和停止条件，补上与 send/Poison 竞争的唤醒。
- 已交班的最后一个 handler 完成时：若停止已请求，重新 schedule，使已停车的后继不遗漏停止工作。

只在计数为零时因停止请求重新调度，避免大量挂起 Ask 期间空转。
真正停止前，取得许可后再次检查邮箱与计数。普通消息和挂起调用全部结束，才开始 PreStop。

drainer 的退出清理使用 defer。handler 调用 runtime.Goexit 时，也会归还许可、减少未完成计数，并由仍拥有排空职责的 drainer 完成停车/重调度。

## 生命周期与关闭

初始化消息在 processor 发布前入队，所以业务消息不能越过 Started。Started 每个 actor 实例执行一次，drainer 的反复启动不会重新初始化 actor。

Started 正常返回 `nil` 后才配对执行 PreStop；Started 返回非 nil error 或 panic 时跳过 PreStop，并清理已取得的集群注册。停止前关闭 mailbox 入队，PreStop 期间新消息立即进入 stopped 死信路径；关闭竞争中已经入队的消息也会被清理并报告死信。

Poison 是独立停止门闩，不受 mailbox 满载影响。真正停止时注销 registry，并按本实例是否拥有注册决定集群清理。停止未排空不提前撤销节点 lease 的现有保护保留。

系统 pending 表采用 32 分片（每分片 64B 缓存行对齐，独立 `sync.Mutex` 与 `closed` 标记），移除全局锁争用：Ask 注册、回复投递（容量 1 channel 的非阻塞发送在分片锁内完成）和取消均仅锁定所属分片；shutdown 逐分片置 `closed = true` 并唤醒存量等待者。由于回复投递与取消在同一分片锁下互斥，已取消的等待对象可安全归还 `sync.Pool` 复用。进入关闭阶段后，SpawnNamed 和新 Ask 返回 `grain.ErrSystemStopping`。

## 执行身份与使用约束

每个 actor 的 scheduler 内嵌 `executionGate`，由 gate 保存原子 `executionOwnerID` 和普通指针 `executingCall`，不再维护全局作用域表。BaseActor 仅引用 gate，不依赖 scheduler；gate 的 `enter`/`leave` 将许可和身份作为一个协议维护。drainer 启动时读取一次 `routine.Goid()`；取得执行许可后先写指针、再发布 owner ID，让出许可前先撤销 ID、再清空指针。Ask 只有在当前 Goid 与 owner ID 匹配后才读取指针，因此非法调用者不会并发读取执行作用域。Ask 挂起时撤销身份，恢复许可后重新发布。

没有采用普通 ThreadLocal：它与 pprof 标签共用 runtime 字段，pprof.Do 可能覆盖身份。当前方案兼容 pprof.Do，不需要 routinex。

- 子 goroutine 或其他 actor 的 handler 调用 BaseActor.Ask：返回 `grain.ErrAskInvalidContext`，不发送请求。
- Started、PreStop 调用：返回 `grain.ErrAskNotRunning`。
- `grain.Ask[T](ctx, target, msg)` 供 main、HTTP handler 等非 actor 调用者使用，不释放 actor 许可。
- 用户 defer/recover 在重新取得执行许可后执行，不会在 Ask 异常时与其他 handler 并行访问 actor 状态。

## 边界与性能

mailbox 上限不限制挂起调用栈；没有增加可能阻断 A→B→A 的固定 handler 上限。Ask 超时只限制回复等待，之后仍要等待执行许可；长时间运行的 handler 无法被安全强杀。

恢复执行与新消息竞争同一个许可，不承诺跨 Ask 的完成顺序或显式恢复 FIFO。调度协程完全按需，不保留此前固定循环原型的空闲超时配置。

性能比较见 [scheduler-performance.md](scheduler-performance.md)。回归测试覆盖重复 Ask、异常/Goexit、满邮箱恢复、停车唤醒竞争、生命周期和执行作用域清理。

本地 Reply 快速路径及节点版本变化下的远程引用缓存见 [routing-performance.md](routing-performance.md)。

## 创建与注册边界

registry 维护 actor ID 索引与注册关闭状态：`lookup(id)` 查询，`register(id, proc)` 原子注册并返回实际实例及是否插入，`remove(id, expected)` 只移除匹配的实例。注册不会执行工厂，也不会启动调度。

`processor_spawn.go` 提供两个入口：`spawnNewProcessor` 对重复 ID 返回 ErrNameExists，`getOrSpawnProcessor` 复用已发布实例。两者共享每个 system 的 processorCreator，同一 ID 的构造串行，不同 ID 可并行；工厂运行期间不持有协调器的全局锁。协调槽只在创建者持有或等待期间保留，通过 defer 在正常返回、panic、Goexit 时释放。

构造先绑定 actor 并入队 Initialize，再发布到 registry；只有成功插入者启动调度。重复的新建请求不再执行无用的工厂。复用入口命中已有实例时不经过创建协调器。本次调整增加冷创建的协调操作，未宣称降低单次 Spawn 耗时。
