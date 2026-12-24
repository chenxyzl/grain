package grain

import (
	"strconv"

	"google.golang.org/protobuf/proto"
)

type refKind uint8

const (
	refInvalid refKind = iota
	refDirect
	refCluster
	refReply
)

// ActorRef is a lightweight, concurrency-safe reference to a local actor, remote actor,
// cluster grain, or Ask reply endpoint. Always passed by pointer (*ActorRef).
type ActorRef struct {
	refKind    refKind
	snId       uint64 // correlation id when refKind == refReply
	kind       string
	name       string
	directAddr string
	fullPath   string
	system     *System
	ownerRoute actorRouteCache
}

func newDirectActorRef(kind string, name string, addr string, system *System) *ActorRef {
	return &ActorRef{
		refKind:    refDirect,
		kind:       kind,
		name:       name,
		directAddr: addr,
		fullPath:   defaultActDirect + "/" + kind + "/" + name + "@" + addr,
		system:     system,
	}
}

func newClusterActorRef(kind string, name string, system *System) *ActorRef {
	return &ActorRef{
		refKind:  refCluster,
		kind:     kind,
		name:     name,
		fullPath: defaultActCluster + "/" + kind + "/" + name,
		system:   system,
	}
}

func newReplyRef(snId uint64, system *System) *ActorRef {
	return &ActorRef{
		refKind: refReply,
		snId:    snId,
		system:  system,
	}
}

func newActorRefFromAID(aid string, system *System) *ActorRef {
	typ, kind, name, directAddr := parseCache(aid)
	rk := refInvalid
	var snId uint64
	switch typ {
	case defaultActDirect:
		if kind != "" && name != "" && directAddr != "" {
			if kind == defaultReplyKind {
				if n, err := strconv.ParseUint(name, 10, 64); err == nil {
					rk = refReply
					snId = n
				}
			} else {
				rk = refDirect
			}
		}
	case defaultActCluster:
		if kind != "" && name != "" && directAddr == "" {
			rk = refCluster
		}
	}
	return &ActorRef{
		refKind:    rk,
		snId:       snId,
		kind:       kind,
		name:       name,
		directAddr: directAddr,
		fullPath:   aid,
		system:     system,
	}
}

// ID returns the canonical routable identifier of this actor reference.
func (x *ActorRef) ID() string {
	if x == nil {
		return ""
	}
	if x.fullPath != "" {
		return x.fullPath
	}
	if x.refKind == refReply {
		return formatReplyID(x.snId, x.directAddress())
	}
	return ""
}

func formatReplyID(snId uint64, addr string) string {
	return defaultActDirect + "/" + defaultReplyKind + "/" + strconv.FormatUint(snId, 10) + "@" + addr
}

func (x *ActorRef) String() string { return x.ID() }

// Kind returns the actor kind (or "reply" for Ask reply endpoints).
func (x *ActorRef) Kind() string {
	if x == nil {
		return ""
	}
	if x.refKind == refReply {
		return defaultReplyKind
	}
	return x.kind
}

// Name returns the actor's name within its kind.
func (x *ActorRef) Name() string {
	if x == nil {
		return ""
	}
	if x.name != "" {
		return x.name
	}
	if x.refKind == refReply {
		return strconv.FormatUint(x.snId, 10)
	}
	return ""
}

// Tell sends msg to this actor asynchronously (fire-and-forget).
func (x *ActorRef) Tell(msg proto.Message) {
	if x == nil || x.system == nil {
		return
	}
	x.system.tell(x, msg)
}

// Poison requests that this actor stop gracefully after draining queued messages.
func (x *ActorRef) Poison() {
	if x == nil || x.system == nil {
		return
	}
	x.system.Poison(x)
}

func (x *ActorRef) ownerSystem() *System {
	if x == nil {
		return nil
	}
	return x.system
}

func (x *ActorRef) directAddress() string {
	if x == nil {
		return ""
	}
	if x.directAddr != "" {
		return x.directAddr
	}
	if x.refKind == refReply && x.system != nil {
		return x.system.addr
	}
	return ""
}

func (x *ActorRef) isValid() bool { return x != nil && x.refKind != refInvalid }
func (x *ActorRef) isDirect() bool {
	return x != nil && (x.refKind == refDirect || x.refKind == refReply)
}
func (x *ActorRef) isCluster() bool { return x != nil && x.refKind == refCluster }
func (x *ActorRef) isAsk() bool     { return x != nil && x.refKind == refReply }
func (x *ActorRef) askSnId() uint64 {
	if x == nil {
		return 0
	}
	return x.snId
}

func (x *ActorRef) routeCache() *actorRouteCache {
	if x == nil || x.refKind == refReply {
		return nil
	}
	return &x.ownerRoute
}
