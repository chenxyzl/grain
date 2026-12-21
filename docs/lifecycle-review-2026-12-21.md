# 生命周期重构审查报告

2026-12-21 · 审查对象为[原审计报告](lifecycle-audit-and-refactor-2026-12-21.md)及当前工作区实现。

**建议保留 systemLifecycle 重构。** 本次核查未发现阻塞合并的生产路径问题。建议先修正原报告对状态迁移、停机完成和测试覆盖的描述，再独立评估后续组件拆分。

## 设计判断

[阶段推进](../system_life.go#L59)统一负责关闭两个通道，消除了单独维护关闭标志的需要。[注册重试](../kind_opts.go#L54)需要在排空开始时收到 stopping，否则启动中的 Actor 可能持续退避，拖延排空。done 则在[清理结束](../system_life.go#L280)后发布最终结果。保留两个通知时点合理。

## 审查发现

### R1 · 中 · 终态错误依赖清理只执行一次

[finishStop](../system_life.go#L163) 先写 stopErr，再推进阶段。[waitDone](../system_life.go#L170) 在 done 关闭后无锁读取。首次关闭能保证之前的写入对等待者可见。如果再次调用 finishStop，相同阶段的提前返回只能避免重复关闭通道，后一次写入仍可能覆盖结果并与读取并发。

当前 [beginShutdown](../system_life.go#L139) 拒绝重复停机，启动中取消也由启动方回滚。未发现生产路径重复完成清理。此项为防御性建议。

**建议验收**　在持锁状态下、写入前检查终态。用两个不同错误连续完成停机，确认等待者始终得到首次结果，并在 race 检测下覆盖并发等待。

### R2 · 中 · 状态图和实现保证需要分开描述

[setPhaseLocked](../system_life.go#L59) 保证进入停机集合后不能退出，Stopped 不能再迁移。它仍允许 Running → Starting 和 Draining → Stopping。后者会改变 servicesAvailable 的返回值。当前没有发现生产调用触发这些迁移。

**建议验收**　将原图标为生产调用路径，注明底层只校验停机里程碑。若决定按图校验每条边，需先处理[测试直接进入 Stopped 的场景](../system_life_test.go#L89)。仅测试使用的 [setPhase](../system_life.go#L76) 可移到测试文件。

### R3 · 低 · 原报告有三处表述需要校正

| 位置 | 建议表述 |
| --- | --- |
| §1.1 返回时机 | [Shutdown](../system_life.go#L261) 可因调用方上下文取消提前返回，清理继续。排空超时时，部分处理函数可能在 Done 关闭后仍执行。 |
| §1.2 封装边界 | 阶段写入和互斥操作已集中管理。[Done](../system_life.go#L257) 和 [stoppingChan](../system_life.go#L84) 仍直接读取初始化后固定的通道字段。 |
| §1.3 测试覆盖 | [启动取消子测试](../system_life_test.go#L59) 按确定顺序模拟交错。若要声称覆盖真实并发，应另用通道协调启动与停机协程，验证只清理一次且等待者均能退出。 |

## 后续改动建议

| 顺序 | 范围 | 判断与验收条件 |
| --- | --- | --- |
| 1 | [eventStream](../event_stream.go#L331) | 删除只写的 syncCtx，锁内用 syncCancel 判断是否已登记启动。停止时先清字段再等待退出，因此字段为空不能证明旧协程已退出。保留取消和等待逻辑，回归订阅重试与退订。 |
| 2 | [providerEtcd](../provider_etcd.go#L134) | 改名为 cancelKeepAlive 和 cancelClient，保留 stopping。主动停止时先标记，再取消续租，按需撤销租约，最后关闭客户端。置空属于维护性改进，未确认存在泄漏。 |
| 3 | eventSyncWorker | 可独立评估。只有队列、重试、取消和退出等待能形成清晰职责时再拆分。 |
| 4 | [idleTracker](../processor_mailbox.go#L76) | 暂缓。拆分前明确调度权释放、重入完成和定时器回调的同步顺序。用竞态测试覆盖关闭与回调交错，用相同基准对比 allocs/op 后再判断分配变化。 |

建议继续分开管理 Actor 生命周期、停机请求和调度权。三者的写入者和同步方式不同，合并会增加验证成本。

## 本次验证

以下命令通过，详细输出确认两个顶层测试及三个里程碑子测试均执行成功。

```sh
go test -race -count=1 -v . -run '^(TestSystemLifecycleMilestoneChannels|TestClusterRegisterRetryAbortsImmediatelyOnShutdown)$'
```

本次为重点审查，未独立复跑原报告所列全仓构建、全仓竞态测试或 examples 测试，也未验证 etcd 集成与性能。上述建议均未修改生产代码。
