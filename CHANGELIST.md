# 变更记录

从 2026-12-18 的工作区改动开始，按解决时间在文末追加。同一天可以有多条记录。

## 2026-12-18 — 集群订阅、远程通信与系统关闭

- **事件订阅失同步**。etcd 写入或删除失败后，本地订阅与集群登记可能长期不一致，导致漏收事件或保留无效路由。现在仅重试失败的事件，每次根据当前订阅决定写入或删除，避免旧重试误删新订阅。邮箱满后可再次投递，慢请求期间不会堆积重试消息。
- **etcd 请求可能一直等待**。普通 RPC 默认超时 3 秒，可通过 `WithConfigEtcdRequestTimeout` 调整。Watch 和 KeepAlive 仍跟随客户端生命周期。
- **关闭时遗漏新 Actor**。创建过程可能跨过关闭时的注册表快照，导致新实例未被回收。现在进入关闭阶段后拒绝注册，包括按需创建的 Actor 和远程写流。此时 `SpawnNamed` 返回 `ErrSystemStopping`，`Spawn` 会 panic。
- **旧连接误停新连接**。旧写流的接收协程延迟退出时，结束通知只发给原实例，避免误停同名的新实例。
- **无效参数未及时拒绝**。`SpawnNamed` 在执行 Producer 前校验 kind。`WithConfigAskTimeout` 和 `WithConfigEtcdRequestTimeout` 传入零或负值时会 panic。
- **RPC 服务未沿用系统日志配置**。初版将日志器作为第四个必传参数，随后改为下文的可选配置。

## 2026-12-18 — 接口兼容性与内部职责

- **注册入口分散**。注册表统一检查关闭状态，直接注册也无法绕过关闭保护。关闭注册后再获取停机快照。
- **RPC 日志配置影响旧调用**。`remote.NewRpcServer` 保留三参数调用。需要指定日志器时追加 `remote.WithLogger(logger)`，省略或传入 `WithLogger(nil)` 时使用默认日志器。若将构造函数赋给固定签名的函数变量，需用三参数函数包装。
- **内部重试消息暴露在公共包**。将 `RetryEventRegistrations` 移入 `internal/message`，由 `make proto` 生成绑定。
- **关闭错误判断不一致**。`SpawnNamed` 和 Ask 的关闭错误都可以用 `errors.Is(err, grain.ErrSystemStopping)` 判断，也可用 `message.CodeOf` 读取 `message.CodeSystemStopping`。

## 2026-12-18 — 简化 RPC 构造函数

- 库尚未发布，单个日志参数无需兼容旧签名。移除 `remote.ServerOption` 和 `remote.WithLogger`。最终调用方式为 `remote.NewRpcServer(receiver, addr, onFatal, logger)`，传 `nil` 使用默认日志器。

## 2026-12-18 — 发布前重构与并发修复

本轮允许破坏性变更。此前记录中的 API 以本节和 README 为准。

- **共用配置时并发创建 Actor 会写同一切片**。创建时单独绑定 Self，保存配置时复制切片。邮箱参数必须满足 `1 <= initial <= max`。
- **etcd 提交成功但响应丢失可能遗留注册或重复占用节点 ID**。区分事务错误与竞争失败。节点注册结果不确定时终止启动并回滚租约。Actor 重试仅在租约和值都匹配时确认已有注册，删除也同时检查两者。
- **Ask 暴露可变共享错误**。公开请求 API 返回 `(T, error)`，通过 `errors.Is` 匹配 `grain.ErrActorNotFound`、`grain.ErrAskTimeout` 和 `grain.ErrSystemStopping` 等错误。业务可调用 `ctx.ReplyError(err)`。外部改用 `grain.Ask[T](ctx, target, req)`，普通 handler 内继续使用 `BaseActor.Ask[T]`。
- **启动失败和退出依赖进程行为**。`NewSystem(name, opts...)` 返回 `(*System, error)`，使用 `WithEtcdEndpoints` 和 `WithVersion` 配置节点。调用 `Start(ctx)`、`Shutdown(ctx)` 和 `Done()` 管理生命周期，应用自行监听进程信号。启动失败释放监听端口。并发关闭只执行一次清理，调用方等待超时后清理仍会继续。
- **多个 System 共享全局 ID 生成器**。每个实例按自己的 NodeID 初始化生成器和请求编号。
- **停止后定时任务仍能影响同名新实例**。Actor 的 `ScheduleOnce`、`ScheduleRepeated` 绑定当前实例，停止时自动取消。系统任务由 `system.Scheduler()` 管理。重复任务传入非正间隔返回 `ErrInvalidInterval`。
- **远程流阻塞可能妨碍停机**。请求停止时即可取消流的 context，解除网络等待。
- **节点数据监听无法取消或区分删除与空值**。`WatchNodeExtData(ctx, key, handler)` 在调用方协程同步处理快照和变化，返回取消或监听错误，事件类型为 `NodePut` 或 `NodeDelete`。
- **公开接口与实现耦合**。移除 `ISystem` 和废弃配置别名，统一使用 `System`、`Actor`、`ActorRef`、`Option` 和 `ActorOption`。`Spawn`、`SpawnNamed`、`ClusterRef` 返回引用和错误。配置函数改为 `WithAskTimeout`、`WithKind` 等，时间参数统一使用 `time.Duration`。协议、传输、UUID 和工具包移入 `internal/`。
- **示例测试依赖本机常驻 etcd**。示例模块直接引用本地库。普通测试不再初始化基准集群，设置 `GRAIN_TEST_ETCD` 后可运行双节点和事务集成测试。

## 2026-12-18 — 保留 Kind 校验、必要组件启动和接口收敛

- **内建 Kind 会使业务消息进入框架处理路径**。保留 `WithKindName`。本地 Actor 省略 Kind 时仍由框架分配 `local`。业务通过创建、注册或引用接口显式传入 `local`、`system`、`reply` 或 `write_stream` 时，框架在执行 Producer 前返回 `ErrInvalidName`。
- **依赖尚未就绪就报告启动成功**。`Start(ctx)` 等待 gRPC 监听、etcd 成员 Watch、事件快照和事件 Watch 初始化完成。失败时回滚已启动资源并返回带组件信息的错误。应用收到错误后应立即退出。
- **事件 Watch 中断后订阅数据过期**。中断后重新加载快照，清除缺失的旧订阅，从快照下一版本继续监听。恢复失败时启动受控关闭。
- **节点扩展数据监听误匹配**。`WatchNodeExtData` 按完整子键筛选初始数据和后续事件，空键监听全部。
- **停机过早取消远程流**。正常停机先发送队列中的消息，半关闭发送端并等待对端结束。流异常或超过排空时限后取消阻塞操作。
- **不必要的接口和传输依赖**。`ActorRef` 只公开 `ID`、`Kind`、`Name` 和 `Tell`。Actor 内通过 `BaseActor.System()` 访问系统。直接使用 `system.ScheduleOnce`、`system.ScheduleRepeated` 和 `context.CancelFunc`。移除公开的 `ValidateActorName`，调用方通过 `errors.Is(err, grain.ErrInvalidName)` 判断。框架错误由根包定义，协议编解码留在消息边界。路由、注册、事件组件各自依赖所需的小接口。
- **日志初始化修改全局状态**。保留 lumberjack 日志轮转和 `NewLogger`。将 `InitLog` 迁移为 `grain.WithLogger(grain.NewLogger(path, level))`，按 System 配置。

### 模块边界与生命周期

- 拆分消息投递、Ask 等待表和排空编排，记录[各模块资源归属与关闭顺序](docs/lifecycle.md)。
- 修复启动期间 Shutdown 无法取消启动、关闭后仍报告就绪的问题。启动回滚与正常关闭共用清理入口，统一节点数据、事件与定时器准入。
- 修复 Poison 后仍接收新消息导致排空无法结束的问题。普通业务、延迟业务、事件流和写流依次退出，保留两份关闭预算。
- 事件流退出时取消并等待 Watch，Provider、RPC 和写流分别等待自身后台任务结束。

- **写流超出共享关闭预算**。系统在第二份预算到期时取消剩余写流，包括此前已请求停止的写流。
- **排空期间入站消息静默丢失**。保留待处理回复，拒收的业务消息进入死信，通过可用回程尝试向 Ask 返回停机错误。
- **准入与清理边界不清**。系统阶段决定功能准入，注册表和 Ask 等待表保留各自的并发保护。明确 Started 失败时的回滚责任，补充[框架图](docs/architecture.md)。

### 构造、订阅与排空

- **定时投递触发构造异常导致进程退出**。统一保护 Processor 构造，记录异常堆栈。显式创建失败返回错误，按需创建失败通过 Ask 错误和死信反馈。
- **集群名含路径分隔符导致事件监听异常**。创建系统时拒绝含 `/` 的集群名，按配置前缀解析事件键并记录格式错误。
- **停止后注册定时任务仍返回成功**。System 和 BaseActor 的 `ScheduleOnce` 改为返回 `(context.CancelFunc, error)`，与 `ScheduleRepeated` 一致。注册失败时取消函数为 nil。
- **订阅归属不明确**。明确地址订阅跨同 ID 实例保留，新增替换和显式退订测试。
- **关闭期间反复遍历注册表**。一次快照分组，按注销通知等待各组退出，统一写流排空控制。

### 资源所有权与生命周期边界

- **节点 ID 复用后旧节点可能误删新数据**。事件退订、节点扩展数据删除和 Actor 注册锁释放统一在 etcd 事务中比较租约。Actor 注册锁额外比较地址。
- **跨 System 激活绑定错误**。集群 Actor 的 Self 绑定实际激活它的 System，保留原逻辑 ID 和调用方引用。
- **启动失败后关闭可能提前完成**。统一关闭邮箱与计时准入，先处理剩余消息和失败回复，再释放集群注册，最后注销本地实例并通知等待方。
- **状态归属分散**。集中管理 System 生命周期和 Ask 等待表，移除状态判断对枚举顺序的依赖。按职责拆分 Provider 文件，将定时器实现与测试重命名为 timer.go 和 timer_test.go。

## 2026-12-21 — 全面框架 Review 修复、生产能力补齐与热路径优化

- **跨 System 的 `BaseActor.Ask` 挂错等待表**。此前 `askImpl` 固定使用 `target.ownerSystem()` 登记 pending 请求；若 Actor 在 System A 中 Ask 来自 System B 的引用，System A 关闭时无法唤醒该挂起调用。现在 `BaseActor.Ask`/`AskContext` 优先在发起方系统登记并路由，系统关闭可立即唤醒。
- **本地 Actor 与集群 Kind 同名时误注册 etcd 锁**。`defaultRegisterToCluster`/`defaultUnregisterFromCluster` 未校验 `ref.isCluster()`，导致 `SpawnNamed(..., WithKindName("player"))` 在同节点托管 `"player"` 集群 Kind 时也执行 etcd 事务。现在仅集群 Grain 执行集群注册与注销，同时支持通过 `WithClusterRegisterRetry` 配置重试次数与退避，并在系统停机时提前中止重试。
- **`Receive` panic 导致上游 `Ask` 干等超时**。普通消息处理函数在未回复前 panic 时，上游请求会一直等到 `askTimeout` 才返回超时。现在 `callReceive` 捕获 panic 后立即向等待中的 Ask 回复错误（若此前已回复则忽略重复回复）。
- **远程 `Poison` 在目标满邮箱时被丢弃**。远程投递的 `Poison` 原先走普通邮箱入队，满邮箱时会触发溢出死信。现在在接收端本地投递路径命中已有实例时直接触发非阻塞 `poison()`，与本地 `Poison` 语义一致且仍排空已入队消息（发送端写流仍保持同一对端流的 `Tell → Poison` 顺序语义）。
- **出站写流发送失败重复报错、对端黑洞拖死租约撤销**。`streamWriteActor.sendToRemote` 失败后现在立即清空 `remote`/`conn`、取消流上下文并停止自身，剩余队列消息直接走快速死信路径；`PreStop` 等待对端 EOF 增加上限（`min(shutdownTimeout, 2s)`）；`drainAllActors` 区分业务排空与写流排空，业务 Actor 全部退出后不再因单个写流超时而放弃撤销 etcd lease。
- **成员 Watch 断线即杀停、批量事件逐条重建快照与重载遗留旧成员**。`providerEtcd.loadMembers` 现在重建干净的 `nodeMap` 清除已离线节点；`watchMembers` 改为整批加锁一次发布快照、忽略空事件批次，并在 Watch 中断或压缩时自动重载快照重建 Watch，仅在恢复失败时触发系统关闭。
- **`eventStream` 同步调用 etcd 阻塞本地事件发布**。将 etcd 订阅注册/退订与重试移至 `eventStream` 独占的后台异步同步协程，按事件键合并最新期望状态，`PublishLocal`/`PublishGlobal` 不再受 etcd 慢请求阻塞。
- **公开 API 空参防护与日志断言安全**。为 `Poison`、`Subscribe`/`Unsubscribe`/`PublishLocal`/`PublishGlobal`、`Ask`/`Start`/`Shutdown`/`WatchNodeExtData` 补充 nil 防护；`NewLogger` 的 `ReplaceAttr` 对 `*slog.Source` 做安全类型断言；`commitStart` 保留先发生的启动错误不被并发超时覆盖；停机拒收远端 Ask 在无现存回程写流时不再触发二次死信。
- **补齐生产配置与可观测性**。新增 `BaseActor.AskContext[T]`（支持单次 context 取消与截止时间；外部 `grain.Ask` 传入带 deadline 的 ctx 时也优先遵循该 deadline）、`WithGRPCAdvertiseAddr`、`WithGRPCServerOptions`、`WithEtcdTLS`、`WithEtcdAuth`、`WithWriteStreamMailboxMaxSize`（默认上限提升至 16384）、`WithClusterRegisterRetry`、`WithIdleTimeout`（Actor 空闲钝化）、`System.Addr()`、`System.Members()`、`System.ActorCount()`、`System.PendingAskCount()` 与 `System.LookupNodeExtData(subKey)`，`NodeEvent` 新增 `SubKey` 与 `NodeID` 字段并对 `subKey` 做边界校验。
- **热路径性能与代码清理**。`pendingRequests` 改为 32 分片（32/64 位统一 64B 步长填充，避免相邻分片锁共享缓存行）且分片内持有 `closed` 标记，移除全局 `sync.RWMutex`；`internal/safemap.ConcurrentMap` 分片 64B 步长填充、整数分片哈希去循环并移除约 160 行未使用方法；`routingGeneration` 按 Kind 预建地址索引；`newDirectActorRef`/`newClusterActorRef` 直接填充解析缓存；`uuid.Generate` 毫秒耗尽等待加入 `runtime.Gosched()`；合并零散小文件并清理仓库内误提交的调试二进制与空目录。
- **行为变化与迁移说明**：外部 `grain.Ask(ctx, target, req)` 若传入带 deadline 的 `ctx`，现在优先遵循该 `ctx` deadline 而不再受 `WithAskTimeout`（默认 3s）截断，超时时返回 `context.DeadlineExceeded`（无 deadline 时仍按 `WithAskTimeout` 超时并返回 `ErrAskTimeout`）。若旧调用方传入了长 deadline 却依赖 `WithAskTimeout` 截断或仅按 `errors.Is(err, grain.ErrAskTimeout)` 判超时，请显式收紧 `ctx` deadline 或同时判断 `context.DeadlineExceeded`。

## 2026-12-21 — 交叉复审跟进修复（响应 Claude & Codex Review）

- **集群抢锁退避停机中止失效与移位溢出**。原实现在 `defaultRegisterToCluster` 退避等待时监听 `sys.Done()`，但 `Done()` 仅在 `cleanup()` 排空所有 Actor 后才关闭，导致停机期间无法提前打断退避；且大重试次数下 `1 << (i-1)` 会溢出。现在在 `systemLifecycle` 增加 `stopping` 通道（进入 `Stopping`/`Draining` 时立即关闭），退避监听 `stoppingChan()` 并对倍增做溢出安全上限截断（`max(backoff, 30s)`）。
- **异步订阅后本机 `Subscribe → PublishGlobal` 可能漏收与状态翻转竞态**。`eventStream.broadcastPublish` 现在直接通过 `onPublish` 投递本机 `x.sub` 订阅者（与 `Subscribe`/`Unsubscribe` 严格保序，且无自投递开销），远端广播排除 `x.nodeId` 避免 Watch 回显重复投递；`syncPendingOnce` 仅在期望状态未翻转时回写本机条目，并移除已废弃的 `RetryEventRegistrations` 分支。
- **`eventStream` 停机无法取消在途 etcd RPC**。为内部 `eventRegistry.registerEventStream`/`unregisterEventStream` 透传 `context.Context`，由 `providerEtcd.requestContextFrom` 绑定 `syncCtx`、etcd client 生命周期与单次 `etcdRequestTimeout`；`PreStop` 取消 `syncCtx` 时立即中止在途 Put/Delete，不再阻塞排空预算（停机期尚未发出的退订依赖节点租约撤销或自然过期清理）。
- **`WithIdleTimeout` 活跃刷新顺序与时钟稳定性**。原实现先 `CAS(drainRunning -> drainIdle)` 再刷新 `lastActive` 且使用墙上时钟，可能在刚结束消息处理时被旧 timer 误判空闲。现在改用基于实例单调基线 `idleEpoch` 的单调时钟，并在 `CAS(drainRunning -> drainIdle)` 与归还 `unfinishedCalls` 之前刷新 `lastActive`；明确文档说明钝化遵循并发 `Poison` 语义且会取消未触发的实例级定时器。
- **公告地址端口校验、成员注册 revision 传递与已关闭写流静默丢弃**。`WithGRPCAdvertiseAddr` 与 `RpcService.resolveAdvertiseAddr` 校验端口为十进制 `uint16`（`0..65535`，非 0 端口规范化去除前导零）；`providerEtcd.register` 重试加载成员快照后返回最新 `rev` 供 `watchMembers` 续接；`recvEnvelope` 停机拒收分支对真实写流使用 `enqueue` 避免已关闭写流触发二次死信；`pendingShard` 与 `ConcurrentMapShared` 改为编译期计算填充长度，兼容 32/64 位平台。

## 2026-12-21 — 生命周期状态机统一与同步清理

- **`systemLifecycle` 阶段与里程碑通道统一**。此前 `systemPhase` 与 `stopping`/`stoppingClosed`/`done` 通道分散同步，存在 `closeStoppingLocked`、`markStopping` 与 `closedChan` 等补丁状态，且 `drainAllActors` 会在不改 `phase` 的情况下单独关闭 `stopping`。现在统一由 `setPhaseLocked` 在首次进入停机态与进入 `systemStopped` 时自动关闭对应通道，收敛 `beginShutdown`/`finishStop`/`waitDone` 到 `*systemLifecycle`，在 `finishStop` 写入 `stopErr` 前增加终态幂等守卫，将仅测试使用的 `setPhase` 移入 `system_life_test.go`，并保持 `isStopping()` 的显式 `switch` 判断。直接调用内部 `drainAllActors`/`stopActors` 不再单独关闭 `stopping`（生产停机路径均在进入 `cleanup` 前通过阶段切换完成关闭），无需调用方迁移。
- **`eventStream` 与 `providerEtcd` 生命周期字段清理**。删除 `eventStream` 未使用的 `syncCtx` 死字段与与 `syncCancel != nil` 等价的 `syncStarted` 布尔标记；将 `providerEtcd` 的 `cancelFunc`/`cancelLife` 重命名为 `cancelKeepAlive`/`cancelClient`，并在 `releaseEtcd` 中对称取消并置 `nil`（保留 `stopping` 以在撤销租约窗口区分主动停机与租约丢失）。

## 2026-12-24 — 去测试侵入重构、代码优雅化与测试/Mock 隔离

- **移除仅服务于测试 mock 的单实现接口与函数钩子**。删除 `process` 接口（`process.go`）并在注册表、派发、排空、入站及写流中直接使用 `*processorMailBox`，消除 `recvEnvelope` 中不可达的 `proc.(*processorMailBox)` 类型断言与 `phaseOf` 的空指针兼容分支；删除 `context_impl.go` 中的 `messageSender` 接口，直接持有 `*System`，消除 `Reply()` 热路径的 `(*System)` 类型断言；移除 `actorOptions` 中仅测试覆写的 `registerToCluster`/`unRegisterFromCluster` 函数字段及包级可变 `defaultRegisterToCluster`/`defaultUnregisterFromCluster`，收敛为 `(*System).registerClusterActor`/`unregisterClusterActor` 并修正本地 Actor 不再误置 `clusterRegistrationOwned`。
- **清理生产源码中的纯测试辅助与半初始化防御代码**。将仅被测试使用的 `stopActors`、`startTimer`、`pendingRequests.has`、`fnv32aTwo`、`eventStream.pendingSyncCount` 移出生产源码；移除 `eventStream.retryInterval` 可变字段改用常量 `eventSyncRetryInterval`，在 `newEventStream` 统一初始化内部 map/channel 与 `startup`/`initialized`；移除 `systemLifecycle`、`System`、`pendingRequests`、`streamWriteActor`、`providerEtcd` 中仅为半初始化测试对象保留的多余 `nil` 防御；移除零尺寸 `addrHash` 包装结构体与 `config.getClusterUrls()` 冗余封装，并扁平化 `tellWithSender` 路由分支。
- **测试与 Mock 独立目录抽离**。在 [AGENTS.md](AGENTS.md) 中固化 `Test & Mock Isolation` 规则；新增黑盒公开 API 测试目录 `test/`（`package grain_test`）与共享外部接口 mock/工具目录 `internal/testutil/`（生产代码零引用），将白盒测试辅助统一收口至 `testkit_test.go` 并删除零散的 `options_internal_test.go`。纯内部重构，无公开 API 破坏性变更，调用方无需迁移。

## 2026-12-24 — 全量架构评审优化（P0 并发与正确性、P1 零分配热路径、P2 公共 API 优雅化与仓库清理）

本轮以新项目视角执行破坏性优雅化与深度性能优化，包含以下变更：

### 正确性与并发安全（P0）
- **跨节点转发跳数上限与入站 `direct` 保护**。在 `internal/remote/remote.proto` 的 `Envelope` 增加 `uint32 hops` 字段（上限 `maxForwardHops = 4`），拓扑抖动期超限即中止转发、记录死信并向远端 `Ask` 回复 `ErrForwardHopLimit`；入站 `direct` 消息目标地址非本机时在解包前直接拒绝、记录 WARN 日志并尽力向远端 `Ask` 回错（不再二次转发）。
- **`providerEtcd` 版本号与节点快照原子绑定**。移除独立的 `localProviderVersion` 原子计数器，改为在 `publishNodesLocked()` 内统一递增版本并一次性原子发布 `nodesSnapshot`，彻底消除批量更新窗口期内 `routingResolver` 读到新版本却拿到旧快照导致的锁空转。
- **`System.NodeID()` 在 `Draining` 阶段保持可用**。统一与 `Addr()`/`Members()` 一致检查 `servicesAvailable()`，确保 Actor 在 `PreStop()` 中读取 `x.System().NodeID()` 不再返回 `0`。
- **入站消息校验前置与远端解码失败快速回错**。`recvEnvelope` 在查找消息类型与 `proto.Unmarshal` 前先校验 `target` 非空且合法；遇未注册消息类型或 payload 损坏且 `sender` 为远端回复引用时，尽力通过回程写流立刻向 `Ask` 返回错误，避免干等 `askTimeout`。
- **写流建连超时、`providerEtcd` 重试上下文透传与排空保底预算**。`streamWriteActor.Started()` 为初始 `Listen` 建连增加上限（`min(shutdownTimeout, 5s)`），避免 TCP 黑洞导致分钟级阻塞；`providerEtcd.loadMembers(ctx)` 与 `createRegistration` 统一透传 `startCtx`；`drainAllActors` 为 `events` 与 `writers` 阶段提供最小保底预算（`min(shutdownTimeout, 2s)`），避免被慢业务 Actor 耗尽共享预算。
- **其他边界加固**。修复 `RingBuffer` 扩容在极大 `maxCap` 下 `cap*2` 的 `int64` 溢出风险；邮箱关闭后被拒的 `Ask` 映射为哨兵错误 `ErrActorStopped`；补充 `target == nil` / `msg == nil` 的防御校验（返回 `ErrNilTarget` / `ErrNilMessage`）。

### 性能与内存优化（P1）
- **调度器与执行许可优化**。`executionGate` 用 `sync.Mutex` 替代容量 1 的 `chan struct{}`（每个 Actor 省 96B `hchan`）；`mailboxScheduler` 内嵌可复用默认 `execution` 并结合 `sync.Pool` 消除普通唤醒分配；无挂起 `Ask` 时在 `drain` 循环内持锁批处理连续消息，批量派发（`batch=64`）耗时降低 44%、分配从 66 次降至 1 次。
- **值类型邮箱与不可变值类型 `Context`**。邮箱改为值类型 `RingBuffer[mailboxEntry]`，并将 `Context` 由单实现接口改为不可变值类型结构体 `grain.Context`（按值传入 `Receive` 栈帧，同步处理 0 分配，异步/延迟回复直接保存或传入子协程天生安全，无需克隆）；普通 `Tell` 不再抢占全局 `System.askId`（仅 `Ask` 分配请求 ID），本地 `Tell` 降至 `0 allocs/op`。
- **`Ask` 热路径池化**。将容量 1 回复 channel 的非阻塞投递移入 `pendingShard` 锁内，安全引入 `sync.Pool` 复用等待对象，同时移除冗余的 `replyRef` 类型；本地 `Ask` 从 `344 B/op, 7 allocs/op` 降至 `96 B/op, 2 allocs/op`。
- **`eventStream` 无锁远端订阅快照与零泄漏**。Watch 忽略本机节点并移除 `syncPendingOnce` 对远端表的冗余写入，单写者发布 `atomic.Pointer[map[string][]*ActorRef]` 不可变快照，`PublishGlobal` 实现 0 锁 0 分配，并彻底消除退订后的空 map 泄漏。
- **路由、写流、邮箱与注册表细化优化**。`streamWriteActor` 严格遵循 gRPC `SendMsg` 消息不可变契约每次分配独立 `Envelope` 与 payload；`streams sync.Map` 提升至 `routingResolver` 使远端 `direct` 发送与集群成员变更解耦；`actorRouteCache` 去锁改无锁 CAS；`RingBuffer` 增加滞回缩容；`processorMailBox` 的空闲钝化字段抽离为按需分配的 `*idleController`，单空闲 Actor 内存由 `928.8 B` 降至 `776.5 B`；`registry` 内联 `maphash.String`。

### 公共 API 优雅化与仓库清理（P2/P3）
- **`*ActorRef` 具体化**。将封闭接口 `ActorRef` 改为具体指针类型 `*ActorRef`（nil 安全），消除热路径接口虚派发与 typed-nil 陷阱。
- **`Actor` 生命周期增强**。`Started()` 签名改为 `Started() error`（返回非 nil error 优雅中止激活并跳过 `PreStop()`）；`BaseActor` 提供默认空 `Started() error` 与 `PreStop()`；合并内部 `_init`/`_bindExecutionGate` 为 `_bind`。
- **`ActorOption` 统一签名**。改为 `type ActorOption func(*actorOptions) error`，移除错误偷渡字段。
- **节点扩展数据透传 `ctx`、日志关闭器与哨兵错误**。`LookupNodeExtData`/`NodeExtData`/`SetNodeExtData`/`RemoveNodeExtData` 新增首参 `ctx context.Context`；`NewLogger` 返回 `(*slog.Logger, io.Closer)` 避免 lumberjack 文件句柄泄漏；新增哨兵错误 `ErrActorStopped`、`ErrMailboxOverflow`、`ErrRemoteUnreachable`、`ErrForwardHopLimit`、`ErrNilMessage`、`ErrNilTarget`。
- **代码精简与仓库整理**。删除死代码（`internal/message/event_stream.proto`、`internal/safemap/rwmap.go`、`reply_ref.go`、`actor_wrapper.go`、`CodeOf`、`NewIntC` 及 `remote.proto` 未使用字段）；移除 `tools/` 下 22MB 平台二进制并更新 `Makefile` 使用系统 PATH；修正 `.gitignore` 通配符；将 11 份历史过程评审报告归档至 `docs/archive/`；将 8 个历史回归测试文件整合为 5 个按子系统划分的测试文件并补充 12 项新回归测试。

### 调用方迁移说明
1. **`ActorRef` 类型**：所有变量、字段、参数、返回值中的 `grain.ActorRef` 替换为 `*grain.ActorRef`（`Spawn`/`SpawnNamed`/`ClusterRef`/`Self()`/`Context.Target()`/`Context.Sender()` 均返回 `*grain.ActorRef`）。
2. **`Actor.Started()`**：所有实现了 `Started()` 的 Actor 将签名改为 `Started() error`（成功时 `return nil`）；无初始化或清理逻辑的 Actor 可直接删除空的 `Started()`/`PreStop()`，由嵌入的 `BaseActor` 提供默认实现。
3. **`Context` 改为值类型结构体**：`Receive(ctx grain.Context)` 签名不变，不再需要指针判空或自定义 `Context` 实现；`ctx` 按值传递天生不可变，可直接保存或捕获进子协程做异步回复（同步处理仍在栈上 0 分配）。
4. **节点扩展数据 API**：`LookupNodeExtData`、`NodeExtData`、`SetNodeExtData`、`RemoveNodeExtData` 需在首位传入 `ctx context.Context`。
5. **`NewLogger`**：接收第二个返回值 `io.Closer`（`logger, closer := grain.NewLogger(...)`），并在进程退出时调用 `closer.Close()`。
6. **自定义 `ActorOption`**：若有自定义选项函数，更新签名为 `func(*actorOptions) error`（通常仅使用框架提供的 `With*` 选项无需改动）。

### 复审跟进加固（2026-12-24）
- **并发与生命周期加固**。`streamWriteActor.Started()` 建连超时改为双端 `CompareAndSwap` 仲裁避免误杀已健康建连的写流；`idleController.isBusy()` 调整检查顺序为 `mailbox.Len() -> drainStatus -> unfinishedCalls` 消除消息交接窗口误钝化；`Started()` 失败路径同步置位 `stopRequested` 且仅在执行 `PreStop` 时切换 `callKind = callStop` 以避免启动 panic 日志误报为 `stop`。
- **入站与传输安全加固**。`recvEnvelope` 在入站 Ask 回复（`target.isAsk()`）解包失败时直接通过 `pending.deliverReply` 快速唤醒本地等待方，同时拦截发往 `write_stream` 的远端信封及发往 `system`（`event_stream`）的远端控制消息（`Poison`/`Subscribe`/`Unsubscribe`）；`bestEffortRejectRemoteAsk` 改用只读 `routing.lookupStreamRef` 避免泄漏 `streams` 映射；`replyFailure` 在停机期复用 `bestEffortRejectRemoteAsk` 且 `streamWriteActor.deadLetter` 不再向同一失效对端回弹错误；`streamWriteActor.Receive` 移除 `Envelope`/`marshalBuf` 跨次复用，每次 `Send` 分配独立消息以严格遵守 gRPC `SendMsg` 不可变契约（兼容全局 `grpc.EnableTracing`、统计/拦截器与重试）。
- **集群与边界一致性**。`registerClusterActor` 在发生不确定结果的 `setTxn` RPC 超时且最终失败或被停机打断时执行租约+地址双条件 `removeTxn` 清理潜在孤儿锁；`eventStream` 忽略指向本机静态地址的旧租约回显并对远端快照按 `ActorRef.ID()` 去重，防止固定端口快速重启期间重复投递；`providerEtcd.start` 在 `KeepAlive` 后即解除 `startCtx -> cancelClient` 绑定并在回滚 defer 内先 `detach()` 再撤销租约；`providerEtcd.applyMemberLocked` 改为严格前缀 `strings.CutPrefix` 校验；`BaseActor.ScheduleOnce`/`ScheduleRepeated` 将 `errTimerClosed` 映射为 `ErrActorStopped`；`ctx.Reply(nil)` 统一拦截且 `ctx.Forward(nil)` 返回 `ErrNilTarget`（新增 `CodeNilTarget`）；`WithGRPCAdvertiseAddr` 与 `parseCache` 补充拒绝 `/`、`@`；`RingBuffer.Pop` 在已关闭且排空时直接释放底层数组；移除 `newContext`/`tellWithSender`/`resolveClusterAddress`/`requestContext` 等测试专属或死代码残留。无新增破坏性变更，调用方无需迁移。

### 63 位有符号兼容 UUID 调整（2026-12-24）
- **UUID 改为 63 位有效位（最高位恒为 0 符号位）**。将 `internal/uuid` 位布局由 `42 位时间戳 | 10 位节点(0..1023) | 12 位序列号` 调整为 `1 位符号位(0) | 42 位时间戳(139.4 年) | 9 位节点(0..511，集群可用 1..511) | 12 位序列号(4096/ms)`，`AskStartID()` 同样保持在 63 位以内。生成的 ID 与 `MsgSnId` 恒满足 `<= math.MaxInt64`，直接兼容仅支持有符号 64 位整型的 MongoDB、GDScript、Java、SQL `BIGINT` 等下游系统。若集群规模超过 511 个节点需评估扩展方案；历史持久化 ID 因 `nodeBits` 从 10 降至 9 导致 `timeShift` 从 22 变为 21，跨版本解析旧 ID 需注意位偏移变化。

### 首次远程 Ask 解码快速回错与 `Context` 契约收敛（2026-12-24）
- **首次跨节点 Ask 解码失败可能等到超时**。`recvEnvelope` 在消息类型未注册或 `proto.Unmarshal` 失败时原先一律调用 `bestEffortRejectRemoteAsk`（仅复用已有反向写流），若目标节点此前从未向请求方发过消息则错误回复被丢弃，请求方只能等到 `ErrAskTimeout`。现在统一收敛至 `handleDecodeFailure`：本地回复端点（`target.isAsk()`）直接唤醒本地等待者；正常运行且发送方属于当前集群已知成员时复用 `replyFailure` 按需建立反向写流立即回错；停机期或非集群成员地址仍沿用 `bestEffortRejectRemoteAsk`，避免停机建流、二次死信或陌生地址污染路由表。新增基于真实 gRPC 传输的双节点回归测试覆盖首次通信、已有返程流、响应解码失败、非成员地址与停机场景。
- **`Context` 并发语义说明收敛与测试去抖**。在 `context.go`、`iactor.go`、`README.md`、`README_ZH.md`、`docs/reentrancy.md` 中明确：`Context` 可按值跨协程延迟回复，但 `Message()` 仍共享底层 `proto.Message`（并发修改前需 `proto.Clone`）、异步协程不得无同步访问 Actor 状态或调用 `BaseActor.Ask`/`AskContext`，以及本地 Ask 的 `Sender()` 每次可能构造新 `*ActorRef`（逻辑比较用 `ID()`）；消除 `TestContextValueSurvivesAfterReceive` 对 `time.Sleep` 的依赖改为确定性 channel 握手。无破坏性 API 变更，调用方无需迁移。

## 2026-12-25 — v1.4.1：8 位节点 63 位 UUID 吞吐翻倍与核心模块中文注释

- **UUID 位布局调整为 8 位节点 + 13 位序列号**。将 `internal/uuid` 由 `1 符号位 | 42 时间戳 | 9 节点 (0..511) | 12 序列号 (4096/ms)` 调整为 `1 符号位 | 42 时间戳 | 8 节点 (0..255，集群可用 1..255) | 13 序列号 (8192/ms)`，`AskStartID()` 为 `node << 55`，继续保持全值域 `<= math.MaxInt64` 且单节点每毫秒发号吞吐翻倍。从 `v1.4.0` 升级时 `timeShift` 保持 21 不变、`nodeShift` 由 12 变为 13，单集群节点上限调整为 255。
- **核心运行时中文注释补齐**。为 21 个核心生产文件的并发不变式、状态机与架构边界补充中文注释（经 `go/scanner` 词法级比对确认 0 逻辑差异）。
