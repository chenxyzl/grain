# 模块与生命周期

## 功能边界

根包保留公共 API 和需要共享私有状态的运行时。按资源归属拆分文件，避免为了跨包调用而导出内部类型。

| 功能 | 主要文件 | 归属与依赖 |
| ---- | ---- | ---- |
| 系统装配和准入 | system.go、system_life.go | System 持有配置、实例 ID 生成器、服务和终态错误 |
| 注册与激活 | registry.go、processor_spawn.go、system_cluster.go | 每个 System 按 ID 串行创建，注册表负责原子关闭注册 |
| 路由与投递 | routing_resolver.go、system_delivery.go、system_envelope.go | 解析目标，选择本地邮箱或远程写流，处理死信 |
| 请求与回复 | system_ask.go、request_helper.go | System 管理等待表，回复直接唤醒等待者，关闭时禁止登记并唤醒存量请求 |
| Actor 执行 | processor_mailbox.go、processor_scheduler.go、processor_lifecycle.go、execution*.go | 邮箱负责准入，调度器维护执行权和未完成调用，实例负责钩子和集群注册 |
| 计时 | timer.go、baseactor.go | System 和每个 Actor 分别持有定时器组，取消不等待已开始的回调 |
| 事件 | event_stream.go、provider_watch.go | EventStream 管理订阅和重试，持有 Watch 停止句柄，Provider 负责快照、监听与恢复 |
| 服务与租约 | provider_etcd.go、provider_lease.go | Provider 持有客户端，管理保活和注册事务，按租约条件删除 |
| 成员与节点数据 | provider_member.go、provider_node_data.go | 维护成员快照、路由版本和节点扩展数据 |
| 事件存储 | provider_event.go、provider_watch.go | 注册事件、按租约退订、恢复监听 |
| 传输 | internal/remote、stream_write.go | System 拥有入站 RPC，写流 Actor 拥有出站连接及接收协程 |
| 排空 | system_drain.go | 只编排依赖顺序和预算，各组件自行释放资源 |

## 状态与资源归属

- `systemLifecycle` 持有阶段、启动取消函数、关闭结果和 Done。通过阶段语义判断准入。Running 允许正常业务，Draining 仍允许入站回复和退订，Stopping 负责未进入运行态时的清理。
- `pendingRequests` 采用 32 分片（每分片 64B 对齐，独立 `sync.Mutex` 与 `closed` 标记）保存池化 Ask 等待对象；关闭时逐分片置位并在分片锁内执行容量 1 channel 的非阻塞唤醒，确保已取消等待对象可安全回收复用。
- 跨 System 转发和定时投递可以携带其他节点的引用。激活节点保留集群 Actor 的逻辑 ID，并用本地 System 绑定 Self、Processor 和注册表。调用者的引用保持不变。
- 事件订阅和节点扩展数据的删除事务必须匹配当前租约。键已消失或被新租约接管时，旧节点无需重试。Actor 注册锁还要求地址匹配。

## 启动与回滚

System 只使用一次。创建时校验配置。Start 依次启动 RPC、Provider、ID 生成器和事件流。入站请求等待初始化完成。事件快照和 Watch 就绪后才进入运行态。

启动期间 Shutdown 会取消启动，由 Start 收回已接管的资源。Provider 启动失败自行回滚，成功后交给 System。启动失败、主动关闭和运行时故障共用清理入口。生命周期锁只保护状态转换，不跨网络调用持有。

## 关闭与超时

1. 运行态进入排空态，停止新建 Actor、系统计时和 Ask 登记，唤醒等待者。新订阅和发布被忽略，已有订阅仍可在 PreStop 中请求退订。此时只可使用已有写流。
2. 普通 Actor 先退出。WithStopFirst(false) 的业务 Actor 随后退出，再停事件流，最后停写流。同组没有排序保证。
3. 每个邮箱收到本地 Poison 时关闭写入。正常排空已入队消息，等待挂起调用恢复并结束，再执行 PreStop。异常启动时跳过 PreStop，将剩余消息转为死信并回复等待者。集群注册释放流程结束后才从本地 Registry 注销，注销通知驱动下一组排空。远程 Poison 经由写流抵达宿主节点并命中已注册实例时，立即触发非阻塞 `poison()` 控制门闩（关闭入队并排空存量消息），不因满邮箱而丢弃。
4. 关闭 Provider 后停止 RPC。Provider 等待保活和监听任务，事件流和写流在自身退出时等待对应后台任务。
5. 发布关闭结果并关闭 Done。Shutdown 的 context 仅限制本次等待。

WithShutdownTimeout 分配两份基础等待预算：普通 Actor 使用第一份，延迟业务、事件流和写流共享第二份（其中事件流和写流各享有不低于 `min(shutdownTimeout, 2s)` 的保底排空预算）。超时后继续通知后续组，无法保证前一组已退出。任意阶段未排空均返回 `ErrDrainTimeout`；仅当业务 Actor 未排空（`!businessDrained`）时框架跳过主动撤销租约，避免旧实例仍在运行导致集群双活（仅基础设施阶段超时仍安全撤销租约）。租约自然到期后仍需业务自行防止旧实例写入。Producer 应只构造实例，资源获取放在 Started，尚未注册的构造过程不计入排空。

## 资源与执行边界

参见[框架图](architecture.md)。timerGroup 决定何时发送消息，mailboxScheduler 负责邮箱排空与执行权交接。Started 只有正常返回才会配对执行 PreStop。初始化中途异常退出时，业务代码应自行释放已经取得的资源。

排空期间，入站回复仍按请求 ID 尝试唤醒等待者。新业务消息进入死信，远程 Ask 优先通过已有写流返回停机错误。没有可用回程时请求方可能超时。第二份预算到期时系统取消仍在阻塞的写流，单独停止写流时使用独立超时。

## 构造、订阅与停止通知

- Producer 构造异常由框架记录堆栈，失败实例不会注册。显式 Spawn 返回错误，按需激活失败会记录死信并向 Ask 回复错误。Producer 不应调用 runtime.Goexit，也不应负责获取长期资源。
- System.Subscribe 按地址保存订阅。实例退出后同 ID 的新实例仍会接收事件，直到显式退订或系统停止。PreStop 中可发起异步退订。
- ScheduleOnce 和 ScheduleRepeated 均返回取消函数与错误。定时器组在同一把锁下判断是否已关闭并登记任务，关闭后拒绝新增任务。
- 系统关闭注册后一次性分组。每组发送 Poison 后核对仍在注册表中的实例，最后一个实例注销时唤醒关闭流程。超时时移除等待记录，迟到的注销不会结束下一组的等待。写流通过私有 drainControl 接口处理独立停止和共享预算到期时的取消。
