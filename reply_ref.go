package grain

import (
	"strconv"

	"google.golang.org/protobuf/proto"
)

var _ ActorRef = (*replyRef)(nil)

// replyRef is a lightweight, never-registered ActorRef used as the sender of an Ask; the
// correlation id (snId) plus origin address is what routes the reply into the pending table.
type replyRef struct {
	snId   uint64
	addr   string
	system *System
}

func newReplyRef(snId uint64, addr string, system *System) *replyRef {
	return &replyRef{snId: snId, addr: addr, system: system}
}

func (r *replyRef) ownerSystem() *System  { return r.system }
func (r *replyRef) Kind() string          { return defaultReplyKind }
func (r *replyRef) Name() string          { return strconv.FormatUint(r.snId, 10) }
func (r *replyRef) directAddress() string { return r.addr }

// ID lazily builds the routable id; only needed when serialized for a remote send.
func (r *replyRef) ID() string {
	return defaultActDirect + "/" + defaultReplyKind + "/" + strconv.FormatUint(r.snId, 10) + "@" + r.addr
}

func (r *replyRef) isDirect() bool  { return true }
func (r *replyRef) isCluster() bool { return false }
func (r *replyRef) isAsk() bool     { return true }
func (r *replyRef) askSnId() uint64 { return r.snId }

func (r *replyRef) routeCache() *actorRouteCache { return nil }

func (r *replyRef) Tell(msg proto.Message) {
	r.system.tell(r, msg)
}
