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

// pendingShard spaces adjacent shards 64 bytes apart so neighboring shard mutexes never
// share a cache line. Per-shard closed flags avoid a global RWMutex on concurrent Asks
// while preserving exact linearizability with wakePendingAsks.
type pendingShard struct {
	pendingShardBody
	_ [(64 - unsafe.Sizeof(pendingShardBody{})%64) % 64]byte
}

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

// registerAsk checks admission and inserts a pooled waiter under one shard mutex.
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

// deliverReply routes a response directly to its waiter. The non-blocking send to the
// cap-1 channel runs under s.mu so cancelAsk can safely recycle the waiter into the pool
// with zero possibility of a concurrent late send touching a reused channel.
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

// cancelAsk removes the pending entry (idempotent) and recycles w back to pendingWaiterPool.
// Must only be called by the owning Ask after awaitReply has returned.
func (p *pendingRequests) cancelAsk(snId uint64, w *pendingWaiter) {
	s := p.shard(snId)
	s.mu.Lock()
	if cur, ok := s.replies[snId]; ok && cur == w {
		delete(s.replies, snId)
	}
	s.mu.Unlock()
	// After s.mu unlocks, no goroutine can observe w in s.replies or deliver to w.ch.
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

// wakePendingAsks closes registration on every shard and wakes all active waiters
// with a non-blocking send under each shard's mutex (zero slice allocation).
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
