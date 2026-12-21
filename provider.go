package grain

import (
	"context"
	"log/slog"
)

// watchOp is the framework-neutral change type delivered by watchEventStream, so eventStream
// does not depend on etcd's mvccpb.
type watchOp int8

const (
	watchPut watchOp = iota
	watchDelete
)

type clusterProvider interface {
	activationRegistry
	eventRegistry
	nodeDirectory

	start(startCtx context.Context, fail func(error), clusterMemberChangedListener func(), addr string, config *config, logger *slog.Logger) error
	//stop tears the provider down. revokeLease says whether it may give up this node's lease:
	//false when actors failed to drain, because every grain's single-activation lock hangs off
	//that lease, so releasing it early lets a peer double-activate a grain still running here.
	stop(revokeLease bool)

	nodeExtData(subKey string) (string, bool, error)
	setNodeExtData(subKey, val string) error
	removeNodeExtData(subKey string) error
	watchNodeExtData(ctx context.Context, subKey string, f func(NodeEvent)) error
}

type nodeDirectory interface {
	nodeSnapshot() ([]nodeState, int64)
	nodesVersion() int64
}

type activationRegistry interface {
	setTxn(key string, val string) (bool, error)
	removeTxn(key string, val string) (bool, error)
}
type eventRegistry interface {
	//event stream (subscription registry) — keeps clientv3/mvccpb out of eventStream
	//registerEventStream puts path=val bound to this node's lease, respecting ctx cancellation.
	registerEventStream(ctx context.Context, path string, val string) error
	//unregisterEventStream deletes path conditioned on this node's lease, respecting ctx cancellation.
	unregisterEventStream(ctx context.Context, path string) error
	//watchEventStream does an initial full load then watches prefix, calling f per change.
	watchEventStream(ctx context.Context, prefix string, f func(op watchOp, key string, val []byte)) (context.CancelFunc, error)
}
