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
	stop(revokeLease bool)

	nodeExtData(ctx context.Context, subKey string) (string, bool, error)
	setNodeExtData(ctx context.Context, subKey, val string) error
	removeNodeExtData(ctx context.Context, subKey string) error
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
	registerEventStream(ctx context.Context, path string, val string) error
	unregisterEventStream(ctx context.Context, path string) error
	watchEventStream(ctx context.Context, prefix string, f func(op watchOp, key string, val []byte)) (context.CancelFunc, error)
}
