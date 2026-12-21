package grain

import (
	"sync"
	"unsafe"

	"github.com/chenxyzl/grain/internal/message"
	"google.golang.org/protobuf/proto"
)

const pendingShardCount = 32

type pendingShardBody struct {
	mu      sync.Mutex
	closed  bool
	replies map[uint64]chan proto.Message
}

// pendingShard spaces adjacent shards 64 bytes apart (on both 32-bit and 64-bit targets)
// so neighboring shard mutexes never share a 64-byte cache line. Per-shard closed flags
// eliminate the global RWMutex that previously contended across all cores on concurrent Asks,
// while preserving exact linearizability with wakePendingAsks.
type pendingShard struct {
	pendingShardBody
	_ [64 - unsafe.Sizeof(pendingShardBody{})%64]byte
}

type pendingRequests struct {
	shards [pendingShardCount]pendingShard
}

func (p *pendingRequests) init() {
	for i := range p.shards {
		p.shards[i].replies = make(map[uint64]chan proto.Message)
	}
}

func (p *pendingRequests) shard(snId uint64) *pendingShard {
	return &p.shards[snId&(pendingShardCount-1)]
}

// registerAsk checks admission and inserts the waiter under one shard mutex.
// Each Ask touches only its own shard; shutdown locks shards sequentially to
// close registration and snapshot remaining waiters.
func (x *System) registerAsk(snId uint64) chan proto.Message {
	if x.isStopping() {
		return nil
	}
	s := x.pending.shard(snId)
	s.mu.Lock()
	if s.closed || x.isStopping() {
		s.mu.Unlock()
		return nil
	}
	if s.replies == nil {
		s.replies = make(map[uint64]chan proto.Message)
	}
	ch := make(chan proto.Message, 1)
	s.replies[snId] = ch
	s.mu.Unlock()
	return ch
}

// deliverReply routes a response directly to its waiter. Shutdown can already
// have filled the cap-1 channel; a late/duplicate response must never block the
// replying actor. Timed-out callers unregister before waiting to resume.
func (p *pendingRequests) deliverReply(snId uint64, msg proto.Message) {
	s := p.shard(snId)
	s.mu.Lock()
	ch, ok := s.replies[snId]
	if ok {
		delete(s.replies, snId)
	}
	s.mu.Unlock()
	if ok {
		select {
		case ch <- msg:
		default: // already carries a poison/reply nobody will read; the Ask is over
		}
	}
}

// cancelAsk removes the pending entry (Ask finished or timed out). Idempotent.
func (p *pendingRequests) cancelAsk(snId uint64) {
	s := p.shard(snId)
	s.mu.Lock()
	delete(s.replies, snId)
	s.mu.Unlock()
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

func (p *pendingRequests) has(snId uint64) bool {
	s := p.shard(snId)
	s.mu.Lock()
	_, ok := s.replies[snId]
	s.mu.Unlock()
	return ok
}

// wakePendingAsks closes registration on every shard and collects all active waiters
// before waking them outside all locks. A racing registerAsk on shard i either completes
// before shard i is closed (and is collected) or observes s.closed == true and is refused.
func (p *pendingRequests) wakePendingAsks() {
	var replies []chan proto.Message
	for i := range p.shards {
		s := &p.shards[i]
		s.mu.Lock()
		s.closed = true
		for _, reply := range s.replies {
			replies = append(replies, reply)
		}
		s.mu.Unlock()
	}
	for _, reply := range replies {
		select {
		case reply <- message.WithErrCode(message.CodeSystemStopping, "actor system is stopping"):
		default:
		}
	}
}
