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

// registerRounds bounds register()'s claim retries; a round is only consumed by losing a race.
const registerRounds = 16

// register claims a node id with one create-only Txn on a free id, retrying (after refreshing
// the member set) if it loses. The free-id snapshot is only a HINT — correctness rests on
// setTxn's create-only compare, so a stale view costs a round, never a duplicate id. The
// candidate is RANDOM, not lowest-free: nodes booting together read near-identical snapshots,
// so lowest-free would aim them all at the same id and make the retry chain O(N) again.
func (x *providerEtcd) register(startCtx context.Context, addr string, rev int64) (int64, error) {
	for round := 0; round < registerRounds; round++ {
		free := x.freeNodeIds()
		if len(free) == 0 {
			// not a lost race but an operational limit: uuid's node field is 10 bits
			return 0, fmt.Errorf("register node to etcd error: all %d node ids are in use",
				uuid.MaxNodeMax())
		}
		id := free[rand.IntN(len(free))]
		key := x.config.getMemberPath(id)
		s, _ := json.Marshal(x.config.init(addr, id))
		state := string(s)
		ok, err := x.createRegistration(startCtx, key, state)
		// Never switch IDs on an ambiguous commit. Startup rollback revokes this lease.
		if err != nil {
			return 0, fmt.Errorf("register member %s: %w", key, err)
		}
		if !ok {
			// Another member won this ID.
			if startCtx.Err() != nil {
				return 0, startCtx.Err()
			}
			nextRev, err := x.loadMembers()
			if err != nil {
				return 0, err
			}
			rev = nextRev
			continue
		}
		// Add ourselves now instead of waiting for our own watch event: resolveAddress
		// must see this node among its candidates, or we route our own grains to peers.
		x.parseWatch(mvccpb.PUT, key, s)
		x.logger = x.logger.With("node", id)
		x.logger.Info("register node to etcd success", "key", key, "val", state,
			"rounds", round+1)
		return rev, nil
	}
	return 0, fmt.Errorf("register node to etcd error: lost the id race %d times running",
		registerRounds)
}

// freeNodeIds lists the ids in 1..MaxNodeMax that nodeMap does not show as taken; nodeMap is
// already keyed by id (parseWatch keeps the last path segment), so nothing needs parsing.
func (x *providerEtcd) freeNodeIds() []uint64 {
	x.nodeChangeLocker.RLock()
	defer x.nodeChangeLocker.RUnlock()

	free := make([]uint64, 0, uuid.MaxNodeMax())
	for id := uint64(1); id <= uuid.MaxNodeMax(); id++ {
		if _, taken := x.nodeMap[strconv.FormatUint(id, 10)]; !taken {
			free = append(free, id)
		}
	}
	return free
}

// loadMembers does the single Get of the member prefix that both the free-id search and the
// watch are built on, replacing nodeMap from it so departed nodes cannot linger across retries
// or watch-recovery reloads. Returns the snapshot revision so the watch anchors at rev+1.
func (x *providerEtcd) loadMembers() (int64, error) {
	ctx, cancel := x.requestContext()
	defer cancel()
	rsp, err := x.client.Get(ctx, x.config.getMemberPrefix(), clientv3.WithPrefix())
	if err != nil {
		return 0, errors.Join(err, errors.New("first load node state err"))
	}
	// One lock and one snapshot rebuild for the whole batch, not per key: republishing per key
	// would be O(members^2) and would briefly expose half-loaded node sets.
	x.nodeChangeLocker.Lock()
	x.nodeMap = make(map[string]nodeState, len(rsp.Kvs))
	if len(rsp.Kvs) == 0 {
		x.localProviderVersion.Add(1)
	}
	for _, kv := range rsp.Kvs {
		x.applyMemberLocked(mvccpb.PUT, string(kv.Key), kv.Value)
	}
	x.publishNodesLocked()
	x.nodeChangeLocker.Unlock()
	return rsp.Header.Revision, nil
}

// watchMembers starts the member watch at rev+1, rev being loadMembers()'s snapshot revision.
// Watch responses are applied in a single locked batch, and watch loss/compaction triggers a
// full snapshot reload + watch re-establishment before escalating to system shutdown.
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
			nextRev, err := x.loadMembers()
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

// stopSystemOnWatchLoss escalates an unrecoverable loss of the member watch. Guarded by
// `stopping` so a teardown-induced close does not try to stop the system again.
func (x *providerEtcd) stopSystemOnWatchLoss() {
	if x.stopping.Load() {
		return
	}
	if x.fail != nil {
		x.fail(errors.New("cluster member watch lost. will stop system"))
	}
}

// parseWatch applies one member-key change to nodeMap and republishes the snapshot. It never
// returns an error: a malformed value is logged and that node dropped, else one garbage value
// written by any peer bricks every joining node.
func (x *providerEtcd) parseWatch(op mvccpb.Event_EventType, key string, value []byte) {
	x.nodeChangeLocker.Lock()
	defer x.nodeChangeLocker.Unlock()
	x.applyMemberLocked(op, key, value)
	x.publishNodesLocked()
}

// applyMemberLocked applies one member-key change to nodeMap and bumps the version. Hold
// nodeChangeLocker; the caller must publishNodesLocked before releasing it.
func (x *providerEtcd) applyMemberLocked(op mvccpb.Event_EventType, key string, value []byte) {
	x.localProviderVersion.Add(1)
	// the member id is the last path segment; no need to split the whole key for it
	if i := strings.LastIndexByte(key, '/'); i >= 0 {
		key = key[i+1:]
	}
	if op == mvccpb.DELETE {
		delete(x.nodeMap, key)
		return
	}
	a := nodeState{}
	if err := json.Unmarshal(value, &a); err != nil {
		delete(x.nodeMap, key)
		x.logger.Error("watcher key changed, but parse err, remove node", "node", key, "v", string(value), "err", err)
		return
	}
	x.nodeMap[key] = a
	x.logger.Info("watcher key changed, success", "key", key, "v", a)
}

// publishNodesLocked rebuilds the immutable snapshot nodeSnapshot hands out. Hold nodeChangeLocker,
// so the published version and node set always belong together.
func (x *providerEtcd) publishNodesLocked() {
	nodes := make([]nodeState, 0, len(x.nodeMap))
	for _, state := range x.nodeMap {
		nodes = append(nodes, state)
	}
	x.nodes.Store(&nodesSnapshot{version: x.localProviderVersion.Load(), nodes: nodes})
}

func (x *providerEtcd) nodesVersion() int64 {
	// lock-free: version is atomic, so the cluster-send hot path avoids the RLock
	return x.localProviderVersion.Load()
}

// nodeSnapshot returns the current node set and the version it belongs to. Lock-free and
// allocation-free: it hands out the shared snapshot published by publishNodesLocked.
//
// The slice is READ-ONLY — every caller shares one backing array, so mutating it corrupts the
// routing table for the whole process.
//
// The returned version may lag nodesVersion() by an instant, which only costs a caller one
// extra cache miss; what matters is that version and nodes are mutually consistent, so an address
// cached against this version stays correct for exactly as long as this node set is current.
func (x *providerEtcd) nodeSnapshot() ([]nodeState, int64) {
	if snap := x.nodes.Load(); snap != nil {
		return snap.nodes, snap.version
	}
	// before start() published the first snapshot
	return nil, x.localProviderVersion.Load()
}
