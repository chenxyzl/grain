package grain

import (
	"google.golang.org/protobuf/proto"
)

func (x *actorIdWrapper) ownerSystem() *System { return x.system }

// Tell is a fire-and-forget send to this actor.
func (x *actorIdWrapper) Tell(msg proto.Message) {
	x.system.tell(x, msg)
}
