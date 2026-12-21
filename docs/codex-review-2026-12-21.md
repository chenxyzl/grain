# Grain 修复交叉复审 · Codex · 2026-12-21

**建议暂缓合并。** 优先验证首次订阅后本机全局事件的投递顺序，以及停机时正在执行的 etcd 请求能否及时退出。空闲回收需要先明确并发消息的处理约定。

复审对象为 [Gemini 原报告](review-and-fix-report-2026-12-21.md) 和相对 `0fa6e41` 的暂存改动，暂存树为 `3ab6d5954a3783508bae8aa1dbc6b25e00eb15b7`。以下行号以该树为准。另有一份[交叉复审](cross-review-report-2026-12-21.md)，两份报告的编号相互独立。

Go 1.27.0 linux/amd64 下运行 `go test ./...` 通过。本轮未重跑 race、examples、基准或真实 etcd 集成测试。下列时序来自源码分析，验收用例均为建议，尚未执行。优先级表示处理顺序。

## C1 · P1 · 首次订阅后本机可能漏收全局事件

对应 Gemini P1-5，另一份复审 P1-2。[订阅](../event_stream.go#L99)先写入本地 sub，再通知 worker。[全局发布](../event_stream.go#L136)仅枚举 eventStreamMaps。本机条目要等 Watch 回调或 [RPC 成功后的更新](../event_stream.go#L309)才可见。

当本机此前没有该事件的注册记录，且同一邮箱依次处理 Subscribe 和 PublishGlobal 时，若注册尚未完成，广播目标中就没有本机。即使稍后注册成功，也不会补发这条消息。旧实现中成功的同步注册先于下一条邮箱消息完成。此结论仅涉及本机，远端 Watch 传播仍有延迟。

**建议与验收**：按 sub 判断本机订阅，远端列表排除本节点，保留现有本机消息投递顺序。用 channel 阻塞首次成功的 Put，在阻塞期间发布带唯一编号的全局事件，再放行 Put 并模拟 Watch 回显。验证本机首次和后续事件各收到一次，退订后不再收到。现有 [慢重试测试](../event_retry_test.go#L120)只覆盖 PublishLocal。

## C2 · P1 · 停止 worker 无法取消在途注册和退订

对应 Gemini P1-5，另一份复审 P1-3。[stopSyncWorker](../event_stream.go#L380)取消 syncCtx 后等待 done。[provider 接口](../provider.go#L45)未接收该上下文。[Put 和条件删除](../provider_event.go#L8)使用基于 [etcd client 上下文](../provider_etcd.go#L177)的请求超时。若 RPC 剩余等待时间超过排空预算，PreStop 可能超时。现有慢重试测试在停机开始后主动放行 RPC，无法证明取消会传播。

另一个窗口是最后一次退订尚未发出时 worker 即退出。正常撤销 lease 可清理注册键，单独停止服务或保留 lease 时可能残留。两种情形应分别验证。

**建议与验收**：把 worker 上下文传至 Put 和带租约条件的删除，保留单次 RPC 超时。明确哪些停机路径需要在剩余预算内完成退订。用仅在上下文取消时返回的替身分别阻塞 Put 和删除，验证无须手动放行即可退出，且停机后无重试。

## C3 · P1 待定 · 空闲判断与关闭准入之间可插入新活动

对应 Gemini P1-3。[onIdleTimer](../processor_mailbox.go#L108)依次读取调度状态、未完成调用数、队列长度和活动时间，再调用 poison。[finishDraining](../processor_scheduler.go#L81)先发布 idle，随后才更新时间。旧计时器可能看到 idle 和旧时间戳，也可能在判断通过后遇到新消息入队。

这可能导致刚处理过消息的 Actor 立即回收。现有证据不能推出已入队消息丢失或并行执行。另一份复审 P1-4 关注业务定时器，属于独立问题。

**待裁决**：若成功接收新消息应续期，需让活动更新与空闲关闭准入有明确先后关系，并使用单调时钟计算间隔。若允许到期与并发 Tell 按 Poison 语义竞争，应写入 API 文档。

**验收**：在发布 idle 与刷新时间之间、超时判断与关闭准入之间分别设置同步点，注入 Tell。另测挂起 Ask 跨越超时时间后恢复。检查已接收消息恰好执行一次、PreStop 不早于挂起调用结束，并按选定约定检查续期。

## C4 · P2 · 公告地址端口校验不完整

对应 Gemini P1-1。[配置入口](../config_with.go#L155)丢弃 SplitHostPort 返回的端口，[地址解析](../internal/remote/stream_server.go#L139)会原样保留非空且非 0 的端口。host:abc、host:-1、host:99999 可以通过配置检查，导致节点公布不可用地址。

**建议与验收**：若约定仅支持数字端口，按十进制 uint16 校验，保留 0 替换为实际监听端口的行为。明确空端口是否兼容，增加 IPv4、带方括号的 IPv6、域名及端口边界表驱动测试。

## C5 · P2 · 外部 Ask 的迁移说明

对应 Gemini P1-2，另一份复审 P2-5。[awaitReply](../request_helper.go#L77)仅在没有 deadline 时启动默认计时器。[变更记录](../CHANGELIST.md#L86)已说明 deadline 优先，建议补充实际迁移影响。

在目标始终不回复且系统持续运行时，默认超时 3 秒、调用方 deadline 30 秒，旧版约 3 秒返回 ErrAskTimeout，新版约 30 秒返回 context.DeadlineExceeded。依赖原上限的调用方应显式设置较短的 deadline，检查错误分支是否需分别处理两种错误。建议对外部 grain.Ask 覆盖无 deadline、较短和较长 deadline、主动取消四种情况，并检查 pending 清理。

## C6 · P2 · 性能证据和缓存行表述

对应 Gemini P2-1、P2-2 和基准表。[pendingShard](../system_ask.go#L11)在当前 amd64 下大小为 64 字节，结构体大小无法证明起始地址按 64 字节对齐。建议将结论限定为降低相邻热点字段共享缓存行的可能性。

单轮 200ms 数据混用历史基线，无法区分小幅变化与噪声。建议在同机、相同 Go 版本及 GOMAXPROCS 下对两个版本各执行至少 10 轮 1 秒基准，以 benchstat 比较。分片锁应增加并发 Ask 工作负载，记录 ns/op、B/op、allocs/op 和并发度。

## 原报告七项复审清单

| 原序号 | 本轮判断 | 后续验证 |
|---|---|---|
| 1 分片关闭 | [注册与关闭](../system_ask.go#L39)在同一分片锁下检查 closed，未发现遗漏注册的路径 | 并发注册、回复、取消和停机后 pending 归零 |
| 2 空闲回收 | 见 C3 | 先确定续期语义 |
| 3 异步订阅 | 见 C1、C2 | 分开测试本机投递和停机 |
| 4 租约撤销 | 区分业务排空与写流排空方向合理 | 真实 etcd 验证业务超时保留租约、仅写流超时允许撤销 |
| 5 成员 Watch | [恢复路径](../provider_member.go#L114)使用重载快照的 revision，[停止路径](../provider_etcd.go#L159)先关闭 client 再等待 workers | 模拟压缩、重建期间停机，确认无遗漏和误报 |
| 6 deadline | 见 C5 | 分别断言等待上限和错误类型 |
| 7 注册退避 | 未发现明确的 timer 泄漏 | 另核对另一份复审 P1-1 的停机信号是否及时生效，计时器回收无法证明提前退出 |

交叉复审时建议按 C1 至 C6 记录同意、异议或待验证，并附对应测试名和结果。优先处理 C1、C2，明确 C3 契约后再决定合并。
