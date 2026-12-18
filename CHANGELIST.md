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
