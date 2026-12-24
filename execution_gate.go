package grain

import (
	"sync"
	"sync/atomic"

	"github.com/timandy/routine"
)

// executionGate 管理单个 Actor 的串行执行权（互斥锁）与当前执行协程的身份校验。
// 它按值内嵌在 mailboxScheduler 中并在发布前绑定到 BaseActor，禁止拷贝。
// 只有持有执行许可的协程才能直接访问 executingCall；其他协程必须先校验 Goid。
type executionGate struct {
	owner            *processorMailBox
	mu               sync.Mutex    // 保证同一时刻最多只有一个协程执行该 Actor 的用户代码
	executionOwnerID atomic.Uint64 // 当前持锁协程的 Goid；0 表示当前无协程持有执行权
	executingCall    *execution    // 当前持锁协程对应的执行上下文，由 mu 与 executionOwnerID 顺序保护
}

// enter 取得执行许可，并按「先写指针、再发布 Goid」的顺序对外公开当前执行身份。
func (g *executionGate) enter(call *execution) {
	g.mu.Lock()
	g.executingCall = call
	g.executionOwnerID.Store(call.goroutineID)
}

// leave 按「先撤销 Goid、再清空指针、最后释放锁」的逆序归还执行许可，确保不会与并发校验竞态。
func (g *executionGate) leave() {
	g.executionOwnerID.Store(0)
	g.executingCall = nil
	g.mu.Unlock()
}

// currentExecution 校验调用方是否为当前持锁的执行协程（用于 BaseActor.Ask 重入检查）。
// 注意：身份不匹配时绝不能读取 executingCall（另一协程可能正在修改它）；只有 Goid 命中时，
// 才能确定就是持锁协程本人，此时不会发生并发释放，因此读取 executingCall 绝对安全。
func (g *executionGate) currentExecution() *execution {
	ownerID := g.executionOwnerID.Load()
	if ownerID == 0 || ownerID != routine.Goid() {
		return nil
	}
	return g.executingCall
}
