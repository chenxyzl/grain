# Grain 框架图

[资源归属与实现文件](lifecycle.md) · [重入语义](reentrancy.md)

## 1. 功能与依赖

实线表示调用或投递，虚线表示数据依赖。每个 System 独立持有运行时资源。

```mermaid
flowchart TB
    API["System · ActorRef · BaseActor"] --> Spawn["创建与激活"]
    API --> Ask["Ask 等待表"]
    API --> Event["EventStream<br/>订阅、发布、重试"]
    API --> Timer["timerGroup<br/>按时间触发"]
    API --> Route["消息投递与路由"]
    Ask --> Route
    Event --> Route
    Timer -->|系统定时消息| Route
    Timer -->|实例定时消息| Box
    Spawn --> Registry["Registry<br/>实例注册与查找"]
    Route -.-> Registry
    Route -->|本地| Box["Mailbox"]
    Box --> Scheduler["mailboxScheduler<br/>排空与执行权交接"]
    Scheduler --> Gate["Execution Gate"]
    Gate --> Actor["Actor 生命周期与 Receive"]
    Route -->|远程| Writer["StreamWriter"]
    Writer --> RPC["对端 gRPC"]
    Route -->|无法投递| DL["死信处理"]
    Route -.->|节点快照| Provider["Provider · etcd"]
    Event -.->|订阅快照与 Watch| Provider
    Spawn -.->|集群注册| Provider
```

EventStream 和 StreamWriter 也使用 Actor 的邮箱与执行机制。图中单独展示它们承担的服务职责。

## 2. System 生命周期

```mermaid
stateDiagram-v2
    [*] --> Created
    Created --> Starting: Start
    Created --> Stopping: 未启动即关闭
    Starting --> Running: RPC、Provider、ID 和事件 Watch 就绪
    Starting --> Stopping: 初始化失败或取消
    Running --> Draining: Shutdown 或必要服务故障
    Stopping --> Stopped: 清理已获取资源
    Draining --> Stopped: 排空与清理结束
    Stopped --> [*]: 关闭 Done
```

启动中取消由 Start 负责回滚。运行中关闭由唯一的清理任务负责。Shutdown 的调用方超时不会中止清理。Stopped 不能重新启动。

## 3. Actor 生命周期

```mermaid
flowchart TD
    Create["构造实例，先入队 Initialize"] -->|构造异常| Failure["记录堆栈，返回错误或通知请求方并记录死信"]
    Create -->|成功| Register["发布到本地注册表"]
    Register --> Start["按需取得集群注册，调用 Started"]
    Start -->|正常返回| Active["串行处理消息"]
    Start -->|注册失败或 Started 异常退出| Reject["关闭准入与计时，处理剩余消息和失败回复"]
    Reject --> Cleanup
    Active -->|Poison| Close["关闭邮箱准入与实例定时器"]
    Close --> Drain["排空已接收消息，等待挂起调用返回"]
    Drain --> Stop["PreStop"]
    Stop --> Cleanup["按租约和地址释放集群注册"]
    Cleanup --> Remove["标记 Stopped，本地注销并通知排空完成"]
```

跨 System 激活时，Self 绑定到实际创建实例的节点。Poison 也可在初始化期间到达，已入队的 Initialize 仍排在业务消息前。Started 异常退出时由初始化代码回滚业务资源，框架跳过 PreStop。

## 4. 消息、定时与重入

```mermaid
sequenceDiagram
    participant T as timerGroup
    participant A as Actor A
    participant P as Ask 等待表
    participant R as 路由
    participant B as Actor B
    T->>A: 实例到期消息入邮箱
    A->>P: 在 Receive 中登记请求
    A->>A: 挂起当前调用并交接执行权
    A->>R: 发送请求及回复地址
    alt 本地
        R->>B: 投递邮箱
    else 远程
        R->>B: 写流经 gRPC 投递
    end
    opt 等待期间
        B->>A: 回调消息入邮箱
        A->>A: 调度器串行运行其他处理函数
    end
    B-->>P: 按请求 ID 投递回复
    P-->>A: 唤醒等待者
    A->>A: 重新取得执行权，继续原调用
```

timerGroup 管理到期、重复和取消。系统定时器按地址路由，实例定时器绑定当前实例。mailboxScheduler 管理邮箱排空、挂起计数和执行权交接。普通 Tell 同样经过邮箱，无需定时器。只有当前 Receive 内的 BaseActor.Ask 使用上述重入路径。

## 5. 关闭顺序与资源回收

```mermaid
flowchart TD
    Begin["进入 Draining"] --> Block["关闭注册、停系统定时器、关闭 Ask 登记并唤醒等待者"]
    Block --> A["预算一 · 普通业务 Actor"]
    subgraph Shared["预算二 · 共用截止时间"]
        B["延迟业务 Actor"] --> E["EventStream<br/>停止重试，取消并等待 Watch"]
        E --> W["StreamWriter<br/>排空并等待对端 EOF"]
    end
    A --> B
    W -->|截止仍有写流| Cancel["取消剩余写流"]
    Cancel --> Lease
    W -->|写流已退出| Lease{"所有组均按时退出？"}
    Lease -->|是| Revoke["主动撤销租约"]
    Lease -->|否| Expire["保留租约至自然到期，记录 ErrDrainTimeout"]
    Revoke --> Provider["关闭 Provider，等待后台任务"]
    Expire --> Provider
    Provider --> RPC["停止 RPC，等待 Serve 退出"]
    RPC --> Done["发布结果，关闭 Done"]
```

关闭注册后，系统对注册表做一次快照并分组。每组通过注销通知等待完成，超时后继续通知后续组。取消写流会中断阻塞操作，无法保证超时瞬间所有协程已返回。排空期间入站回复仍可命中等待表，拒收的业务消息进入死信。远程 Ask 仅通过已有回程写流尝试返回停机错误。
