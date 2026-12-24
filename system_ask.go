package grain

import (
	"sync"
	"unsafe"

	"github.com/chenxyzl/grain/internal/message"
	"google.golang.org/protobuf/proto"
)

const pendingShardCount = 32

type pendingWaiter struct {
	ch chan proto.Message
}

var pendingWaiterPool = sync.Pool{
	New: func() any {
		return &pendingWaiter{ch: make(chan proto.Message, 1)}
	},
}

type pendingShardBody struct {
	mu      sync.Mutex
	closed  bool
	replies map[uint64]*pendingWaiter
}

// pendingShard 对相邻分片按 64 字节缓存行对齐填充，避免高并发 Ask 时相邻分片互斥锁产生伪共享。
// 每个分片各自维护 closed 标记，既移除全局 RWMutex 争用，又保证与 wakePendingAsks 严格线性化。
type pendingShard struct {
	pendingShardBody
	_ [(64 - unsafe.Sizeof(pendingShardBody{})%64) % 64]byte
}

// pendingRequests 是本节点所有在途 Ask 的 32 分片等待表（requestID -> *pendingWaiter）。
type pendingRequests struct {
	shards [pendingShardCount]pendingShard
}

func (p *pendingRequests) init() {
	for i := range p.shards {
		p.shards[i].replies = make(map[uint64]*pendingWaiter)
	}
}

func (p *pendingRequests) shard(snId uint64) *pendingShard {
	return &p.shards[snId&(pendingShardCount-1)]
}

// registerAsk 校验停机准入并在单分片锁下登记一个池化 waiter；若系统正在停机则返回 nil。
func (x *System) registerAsk(snId uint64) *pendingWaiter {
	if x.isStopping() {
		return nil
	}
	s := x.pending.shard(snId)
	s.mu.Lock()
	if s.closed || x.isStopping() {
		s.mu.Unlock()
		return nil
	}
	w := pendingWaiterPool.Get().(*pendingWaiter)
	select {
	case <-w.ch:
	default:
	}
	s.replies[snId] = w
	s.mu.Unlock()
	return w
}

// deliverReply 将回复直接写入对应 waiter。
// 关键不变式：容量为 1 的 channel 非阻塞发送在 s.mu 锁内完成，从而保证 cancelAsk 解锁后
// 绝不会再有迟到协程向 w.ch 写入，使 waiter 可以零竞态安全归还 pendingWaiterPool。
func (p *pendingRequests) deliverReply(snId uint64, msg proto.Message) {
	s := p.shard(snId)
	s.mu.Lock()
	w, ok := s.replies[snId]
	if ok {
		delete(s.replies, snId)
		select {
		case w.ch <- msg:
		default:
		}
	}
	s.mu.Unlock()
}

// cancelAsk 幂等移除等待项并将 waiter 排干后归还对象池（仅在所属 Ask 的 awaitReply 返回后调用）。
func (p *pendingRequests) cancelAsk(snId uint64, w *pendingWaiter) {
	s := p.shard(snId)
	s.mu.Lock()
	if cur, ok := s.replies[snId]; ok && cur == w {
		delete(s.replies, snId)
	}
	s.mu.Unlock()
	// 解锁后已无任何协程能从 s.replies 查到 w 或向 w.ch 发送，可安全清槽并回池。
	select {
	case <-w.ch:
	default:
	}
	pendingWaiterPool.Put(w)
}

func (p *pendingRequests) count() int {
	total := 0
	for i := range p.shards {
		s := &p.shards[i]
		s.mu.Lock()
		total += len(s.replies)
		s.mu.Unlock()
	}
	return total
}

// wakePendingAsks 在系统停机排空开始时逐分片关闭新 Ask 准入，并在分片锁内非阻塞唤醒所有存量等待者（零切片分配）。
func (p *pendingRequests) wakePendingAsks() {
	stoppingMsg := message.WithErrCode(message.CodeSystemStopping, "actor system is stopping")
	for i := range p.shards {
		s := &p.shards[i]
		s.mu.Lock()
		s.closed = true
		for snId, w := range s.replies {
			select {
			case w.ch <- stoppingMsg:
			default:
			}
			delete(s.replies, snId)
		}
		s.mu.Unlock()
	}
}
