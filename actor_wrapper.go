package grain

import (
	"strconv"

	"google.golang.org/protobuf/proto"
)

type actorIdWrapper struct {
	cacheParse
	fullPath   string
	system     *System
	ownerRoute actorRouteCache
}

func newDirectActorRef(kind string, name string, addr string, system *System) ActorRef {
	return &actorIdWrapper{
		cacheParse: cacheParse{
			d8c:        defaultActDirect,
			kind:       kind,
			name:       name,
			directAddr: addr,
		},
		fullPath: defaultActDirect + "/" + kind + "/" + name + "@" + addr,
		system:   system,
	}
}

func newClusterActorRef(kind string, name string, system *System) ActorRef {
	return &actorIdWrapper{
		cacheParse: cacheParse{
			d8c:  defaultActCluster,
			kind: kind,
			name: name,
		},
		fullPath: defaultActCluster + "/" + kind + "/" + name,
		system:   system,
	}
}

func newActorRefFromAID(aid string, system *System) ActorRef {
	typ, kind, name, directAddr := parseCache(aid)
	return &actorIdWrapper{
		cacheParse: cacheParse{
			d8c:        typ,
			kind:       kind,
			name:       name,
			directAddr: directAddr,
		},
		fullPath: aid,
		system:   system,
	}
}

func (x *actorIdWrapper) ID() string { return x.fullPath }

func (x *actorIdWrapper) String() string { return x.fullPath }

func (x *actorIdWrapper) ownerSystem() *System { return x.system }

// Tell is a fire-and-forget send to this actor.
func (x *actorIdWrapper) Tell(msg proto.Message) {
	x.system.tell(x, msg)
}

func (x *actorIdWrapper) isDirect() bool { return x.d8c == defaultActDirect }

func (x *actorIdWrapper) isCluster() bool { return x.d8c == defaultActCluster }

func (x *actorIdWrapper) isAsk() bool { return x.Kind() == defaultReplyKind }

// askSnId parses the correlation id out of a reply ref's name. Only meaningful on the remote
// inbound path; local asks use replyRef, which carries the snId directly.
func (x *actorIdWrapper) askSnId() uint64 {
	n, _ := strconv.ParseUint(x.Name(), 10, 64)
	return n
}

func (x *actorIdWrapper) routeCache() *actorRouteCache { return &x.ownerRoute }
