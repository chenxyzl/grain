package grain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"

	"github.com/chenxyzl/grain/internal/uuid"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// nodesSnapshot pairs a node set with its version so the two can never be read out of step.
// Treat the slice as READ-ONLY: every caller of nodeSnapshot shares this one backing array.
type nodesSnapshot struct {
	version int64
	nodes   []nodeState
}

const registerRounds = 16

func (x *providerEtcd) register(startCtx context.Context, addr string, rev int64) (int64, error) {
	for round := 0; round < registerRounds; round++ {
		free := x.freeNodeIds()
		if len(free) == 0 {
			return 0, fmt.Errorf("register node to etcd error: all %d node ids are in use",
				uuid.MaxNodeMax())
		}
		id := free[rand.IntN(len(free))]
		key := x.config.getMemberPath(id)
		s, _ := json.Marshal(x.config.init(addr, id))
		state := string(s)
		ok, err := x.createRegistration(startCtx, key, state)
		if err != nil {
			return 0, fmt.Errorf("register member %s: %w", key, err)
		}
		if !ok {
			if startCtx.Err() != nil {
				return 0, startCtx.Err()
			}
			nextRev, err := x.loadMembers(startCtx)
			if err != nil {
				return 0, err
			}
			rev = nextRev
			continue
		}
		x.parseWatch(mvccpb.PUT, key, s)
		x.logger = x.logger.With("node", id)
		x.logger.Info("register node to etcd success", "key", key, "val", state,
			"rounds", round+1)
		return rev, nil
	}
	return 0, fmt.Errorf("register node to etcd error: lost the id race %d times running",
		registerRounds)
}

func (x *providerEtcd) freeNodeIds() []uint64 {
	x.nodeChangeLocker.RLock()
	defer x.nodeChangeLocker.RUnlock()

	free := make([]uint64, 0, uuid.MaxNodeMax())
	for id := uint64(1); id <= uuid.MaxNodeMax(); id++ {
		if _, taken := x.nodeMap[id]; !taken {
			free = append(free, id)
		}
	}
	return free
}

func (x *providerEtcd) loadMembers(parent context.Context) (int64, error) {
	ctx, cancel := x.requestContextFrom(parent)
	defer cancel()
	rsp, err := x.client.Get(ctx, x.config.getMemberPrefix(), clientv3.WithPrefix())
	if err != nil {
		return 0, errors.Join(err, errors.New("first load node state err"))
	}
	x.nodeChangeLocker.Lock()
	x.nodeMap = make(map[uint64]nodeState, len(rsp.Kvs))
	for _, kv := range rsp.Kvs {
		x.applyMemberLocked(mvccpb.PUT, string(kv.Key), kv.Value)
	}
	x.publishNodesLocked()
	x.nodeChangeLocker.Unlock()
	return rsp.Header.Revision, nil
}

func (x *providerEtcd) watchMembers(ctx context.Context, rev int64) error {
	wch, cancel, err := x.openWatch(ctx, x.config.getMemberPrefix(), rev)
	if err != nil {
		return err
	}
	x.workers.Go(func() {
		for {
			var watchErr error
			for v := range wch {
				if err := v.Err(); err != nil {
					watchErr = err
					break
				}
				if len(v.Events) == 0 {
					continue
				}
				x.nodeChangeLocker.Lock()
				for _, kv := range v.Events {
					x.applyMemberLocked(kv.Type, string(kv.Kv.Key), kv.Kv.Value)
				}
				x.publishNodesLocked()
				x.nodeChangeLocker.Unlock()
				if x.clusterMemberChangedListener != nil {
					x.clusterMemberChangedListener()
				}
			}
			cancel()
			if x.stopping.Load() || x.client.Ctx().Err() != nil {
				return
			}
			x.logger.Warn("member watch lost, reloading member snapshot", "err", watchErr)
			nextRev, err := x.loadMembers(nil)
			if err != nil {
				if !x.stopping.Load() {
					x.logger.Error("member watch recovery failed to reload snapshot, stopping system", "err", err)
					x.stopSystemOnWatchLoss()
				}
				return
			}
			wch, cancel, err = x.openWatch(x.client.Ctx(), x.config.getMemberPrefix(), nextRev)
			if err != nil {
				if !x.stopping.Load() {
					x.logger.Error("member watch recovery failed to reopen watch, stopping system", "err", err)
					x.stopSystemOnWatchLoss()
				}
				return
			}
			if x.clusterMemberChangedListener != nil {
				x.clusterMemberChangedListener()
			}
		}
	})
	return nil
}

func (x *providerEtcd) stopSystemOnWatchLoss() {
	if x.stopping.Load() {
		return
	}
	if x.fail != nil {
		x.fail(errors.New("cluster member watch lost. will stop system"))
	}
}

func (x *providerEtcd) parseWatch(op mvccpb.Event_EventType, key string, value []byte) {
	x.nodeChangeLocker.Lock()
	defer x.nodeChangeLocker.Unlock()
	x.applyMemberLocked(op, key, value)
	x.publishNodesLocked()
}

// applyMemberLocked applies one member-key change to nodeMap. Hold nodeChangeLocker;
// caller must call publishNodesLocked before releasing it so version and snapshot update atomically.
func (x *providerEtcd) applyMemberLocked(op mvccpb.Event_EventType, key string, value []byte) {
	idStr, ok := strings.CutPrefix(key, x.config.getMemberPrefix())
	if !ok || idStr == "" || strings.IndexByte(idStr, '/') >= 0 {
		x.logger.Warn("watcher key has invalid member prefix, ignoring", "key", key)
		return
	}
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		x.logger.Warn("watcher key has invalid member id, ignoring", "key", key, "err", err)
		return
	}
	if op == mvccpb.DELETE {
		delete(x.nodeMap, id)
		return
	}
	a := nodeState{}
	if err := json.Unmarshal(value, &a); err != nil {
		delete(x.nodeMap, id)
		x.logger.Error("watcher key changed, but parse err, remove node", "node", id, "v", string(value), "err", err)
		return
	}
	x.nodeMap[id] = a
	x.logger.Info("watcher key changed, success", "key", id, "v", a)
}

// publishNodesLocked increments version and atomically publishes the paired snapshot.
// Hold nodeChangeLocker.
func (x *providerEtcd) publishNodesLocked() {
	x.version++
	nodes := make([]nodeState, 0, len(x.nodeMap))
	for _, state := range x.nodeMap {
		nodes = append(nodes, state)
	}
	x.nodes.Store(&nodesSnapshot{version: x.version, nodes: nodes})
}

func (x *providerEtcd) nodesVersion() int64 {
	if snap := x.nodes.Load(); snap != nil {
		return snap.version
	}
	return 0
}

func (x *providerEtcd) nodeSnapshot() ([]nodeState, int64) {
	if snap := x.nodes.Load(); snap != nil {
		return snap.nodes, snap.version
	}
	return nil, 0
}
