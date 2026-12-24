package grain

import (
	"testing"

	"github.com/chenxyzl/grain/internal/message"
	"github.com/chenxyzl/grain/internal/ringbuffer"
)

// BenchmarkStreamRouting compares cached vs rebuilt outbound stream reference routing
// into a registered write_stream processor mailbox.
func BenchmarkStreamRouting(b *testing.B) {
	for _, cached := range []bool{false, true} {
		name := "rebuild-reference"
		if cached {
			name = "cached-reference"
		}
		b.Run(name, func(b *testing.B) {
			sys := newTestSystemTB(b)
			sys.config.deadLetterHandler = func(DeadLetter) {}
			peer := "127.0.0.1:34567"
			stream := newDirectActorRef(defaultWriteStreamKind, peer, sys.addr, sys)
			act := &sink{}
			opts, err := newOpts(func() Actor { return act })
			if err != nil {
				b.Fatal(err)
			}
			opts.selfRef = stream
			opts.kind = stream.Kind()
			proc := &processorMailBox{
				actorOptions: opts,
				system:       sys,
				mailbox:      ringbuffer.New[mailboxEntry](1024, 1<<20),
				receiver:     act,
			}
			proc.initializeScheduling()
			sys.registry.processes.Set(stream.ID(), proc)
			proc.init()
			defer proc.poison()

			target := newDirectActorRef("player", "123456789", peer, sys)
			msg := &message.Subscribe{}
			sys.routing.resolve(sys, target) // exclude cache population from steady-state timing
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if cached {
					sys.sendToRemote(sys.routing.resolve(sys, target), mailboxEntry{target: target, message: msg, msgSnId: 1})
				} else {
					ref := newDirectActorRef(defaultWriteStreamKind, peer, sys.addr, sys)
					sys.registry.lookup(ref.ID()).send(mailboxEntry{target: target, message: msg, msgSnId: 1})
				}
			}
		})
	}
}

// Resolver-only measurements separate address/cache work from registry and Context allocation.
func BenchmarkRoutingResolver(b *testing.B) {
	for _, kind := range []string{"direct", "cluster"} {
		b.Run(kind, func(b *testing.B) {
			sys := newTestSystemTB(b)
			sys.clusterProvider = &fakeProvider{nodes: []nodeState{{NodeId: 1, Address: "peer:9000", Kinds: []string{"player"}}}}
			var target *ActorRef
			if kind == "direct" {
				target = newDirectActorRef("player", "one", "peer:9000", sys)
			} else {
				target = newClusterActorRef("player", "one", sys)
			}
			sys.routing.resolve(sys, target)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if sys.routing.resolve(sys, target).stream == nil {
					b.Fatal("missing stream")
				}
			}
		})
	}
}
