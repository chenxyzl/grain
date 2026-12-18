package grain

import (
	"sync"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/safemap"
	"google.golang.org/protobuf/proto"
)

type pendingRequests struct {
	replies safemap.ConcurrentMap[uint64, chan proto.Message]
	mu      sync.RWMutex
	closed  bool
}

func newPendingRequests() pendingRequests {
	return pendingRequests{replies: safemap.NewIntC[uint64, chan proto.Message]()}
}

// registerAsk holds a shared admission lock through insertion. The pending map
// synchronizes concurrent writes itself; only shutdown needs exclusive admission
// to close registration and snapshot every remaining accepted waiter.
func (x *System) registerAsk(snId uint64) chan proto.Message {
	p := &x.pending
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed || x.isStopping() {
		return nil
	}
	ch := make(chan proto.Message, 1)
	p.replies.Set(snId, ch)
	return ch
}

// deliverReply routes a response directly to its waiter. Shutdown can already
// have filled the cap-1 channel; a late/duplicate response must never block the
// replying actor. Timed-out callers unregister before waiting to resume.
func (p *pendingRequests) deliverReply(snId uint64, msg proto.Message) {
	if ch, ok := p.replies.Pop(snId); ok {
		select {
		case ch <- msg:
		default: // already carries a poison/reply nobody will read; the Ask is over
		}
	}
}

// cancelAsk removes the pending entry (Ask finished or timed out). Idempotent.
func (p *pendingRequests) cancelAsk(snId uint64) {
	p.replies.Remove(snId)
}

// wakePendingAsks closes registration before taking the snapshot. A racing Ask
// either completes insertion before the snapshot or is refused. Reply/cancel may
// remove entries concurrently under the map locks; reply delivery and wakeup are
// non-blocking, and canceled callers no longer need a wakeup. Lock order is always
// admission lock then map shard lock; no map callback acquires admission.
func (p *pendingRequests) wakePendingAsks() {
	p.mu.Lock()
	p.closed = true
	var replies []chan proto.Message
	p.replies.IterCb(func(_ uint64, reply chan proto.Message) { replies = append(replies, reply) })
	p.mu.Unlock()
	for _, reply := range replies {
		select {
		case reply <- message.WithErrCode(message.CodeSystemStopping, "actor system is stopping"):
		default:
		}
	}
}
