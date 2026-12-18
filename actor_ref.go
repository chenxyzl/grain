package grain

import (
	"google.golang.org/protobuf/proto"
)

type ActorRef interface {
	ID() string
	Kind() string
	Name() string
	Tell(msg proto.Message)

	ownerSystem() *System
	directAddress() string

	isDirect() bool
	isCluster() bool
	isAsk() bool
	// askSnId returns the correlation id of a reply ref (valid only when isAsk()).
	askSnId() uint64

	routeCache() *actorRouteCache
}
