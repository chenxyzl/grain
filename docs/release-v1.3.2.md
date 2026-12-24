# v1.3.2 — 框架去测试侵入重构与测试/Mock 目录隔离

## 概述

`v1.3.2` 是一次聚焦框架内部整洁度、热路径精简与测试隔离的维护性重构版本。本版本彻底移除了此前为单元测试 mock 引入的生产代码侵入（单实现接口、可替换函数钩子、纯测试辅助方法及半初始化防御分支），并将黑盒测试与外部依赖 Mock 抽离至独立目录，**无任何公开 API 破坏性变更**。

## 主要改动

### 框架去测试侵入与热路径精简
- **移除 `process` 单实现接口**：删除 `process.go`，在注册表、派发、排空、入站处理及出站写流中直接使用 `*processorMailBox`，消除 `recvEnvelope` 中仅测试可达的类型断言分支与热路径接口派发。
- **移除 `messageSender` 接口**：`contextImpl` 直接持有 `*System`，消除 `Context.Reply()` 热路径的 `(*System)` 类型断言，单条消息上下文结构体减少 8 字节。
- **收敛集群激活锁注册逻辑**：移除 `actorOptions` 中仅测试覆写的 `registerToCluster` / `unRegisterFromCluster` 函数字段（每个 Actor 减少 16 字节）与包级可变默认值，统一收敛为 `(*System).registerClusterActor` / `unregisterClusterActor`，同时修正本地 Actor 不再误标 `clusterRegistrationOwned`。
- **清理生产代码中的纯测试辅助与冗余防御**：移出 `stopActors`、`startTimer`、`pendingRequests.has`、`fnv32aTwo`、`eventStream.pendingSyncCount` 与 `eventStream.retryInterval` 字段，并移除多处仅为半初始化测试对象保留的 `nil` 防御。

### 代码优雅性与可维护性
- 移除无状态零尺寸结构体 `addrHash` 及 `System.addrHash` 指针字段，收敛为直接函数 `resolveClusterAddress` / `resolveAddressFromAddrs`。
- 通过提前返回扁平化 `System.tellWithSender` 的嵌套分支，清理 `baseactor.go` 冗余注释与 `config.getClusterUrls` 无用封装。

### 测试与 Mock 隔离
- 在 `AGENTS.md` 中新增 `Test & Mock Isolation` 规范。
- 新增 `test/` 目录（`package grain_test`）承载公开 API 黑盒测试。
- 新增 `internal/testutil/` 目录承载 etcd / gRPC 外部接口 Mock 与通用测试同步工具（生产代码零导入，不进入最终产物）。
- 将同包白盒测试辅助统一收口至 `testkit_test.go`，移除零散的 `options_internal_test.go` 与各测试文件中的重复桩代码。

## 验证与基准

- `go build ./...`、`go vet ./...`、`go test -race -count=1 ./...`、`cd examples && go test ./...` 全部通过。
- 关键路径基准（`Intel i7-10700KF`, Go 1.27）：
  - `BenchmarkTellLocal`: `183.7 ns/op`, `73 B/op`, `1 allocs/op`
  - `BenchmarkRingBufferPushPop`: `23.60 ns/op`, `0 B/op`, `0 allocs/op`
  - `BenchmarkAskLocal`: `1250 ns/op`, `344 B/op`, `7 allocs/op`
  - `BenchmarkStreamRouting/cached-reference`: `188.1 ns/op`, `74 B/op`, `1 allocs/op`
  - `BenchmarkRoutingResolver/cluster`: `7.727 ns/op`, `0 B/op`, `0 allocs/op`

## 兼容性与升级说明

- **完全向后兼容**：本次改动不涉及公开 API 或协议变更，从 `v1.3.1` 升级无需任何代码迁移。

**Full Changelog**: https://github.com/chenxyzl/grain/compare/v1.3.1...v1.3.2
