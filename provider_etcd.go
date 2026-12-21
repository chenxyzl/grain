package grain

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"

	clientv3 "go.etcd.io/etcd/client/v3"
)

var _ clusterProvider = (*providerEtcd)(nil)

type providerEtcd struct {
	workers sync.WaitGroup
	config  *config

	clusterMemberChangedListener func()
	fail                         func(error)

	logger *slog.Logger

	client          *clientv3.Client
	leaseId         clientv3.LeaseID
	cancelKeepAlive context.CancelFunc
	cancelClient    context.CancelFunc

	// stopping lets the background goroutines (keepAlive, the watches) tell a deliberate teardown
	// from an etcd failure: a closed keepalive channel or a killed watch looks identical either way.
	stopping atomic.Bool

	nodeChangeLocker sync.RWMutex
	// localProviderVersion is bumped on every node-set change. Read lock-free via
	// nodesVersion on the cluster-send hot path; written under nodeChangeLocker so it stays
	// consistent with nodeMap.
	localProviderVersion atomic.Int64
	nodeMap              map[string]nodeState
	// nodes is an IMMUTABLE snapshot of nodeMap plus the version it belongs to, rebuilt under
	// nodeChangeLocker whenever nodeMap changes. nodeSnapshot hands it out as-is, so the read side is
	// lock-free and allocation-free.
	//
	// This exists because it is not a cold path. ClusterRef returns a FRESH ref whose
	// address cache is empty (and callers legitimately build one per message, keyed by player id),
	// so before this snapshot every cluster send copied the whole node table: 1.6us and 2.7KB for
	// a 10-node cluster, versus 207ns for an entire local send.
	nodes atomic.Pointer[nodesSnapshot]
}

func (x *providerEtcd) start(startCtx context.Context, fail func(error), clusterMemberChangedListener func(), addr string, config *config, logger *slog.Logger) error {
	x.logger = logger
	x.fail = fail
	x.clusterMemberChangedListener = clusterMemberChangedListener
	x.config = config
	// Under the lock and published before anything can read it: grpc is ALREADY serving when
	// Start() calls us, so an inbound envelope's nodeSnapshot/nodesVersion races these writes.
	x.nodeChangeLocker.Lock()
	x.localProviderVersion.Store(1) // 0 is direct[local] actor
	x.nodeMap = make(map[string]nodeState)
	x.publishNodesLocked()
	x.nodeChangeLocker.Unlock()
	lifetime, cancelClient := context.WithCancel(context.Background())
	detach := context.AfterFunc(startCtx, cancelClient)
	defer detach()
	etcdClient, err := clientv3.New(clientv3.Config{
		Context:     lifetime,
		Endpoints:   config.getClusterUrls(),
		DialTimeout: config.etcdDialTimeout,
		TLS:         config.etcdTLS,
		Username:    config.etcdUsername,
		Password:    config.etcdPassword,
	})
	if err != nil {
		cancelClient()
		return fmt.Errorf("create etcd client: %w", err)
	}
	x.client = etcdClient
	x.cancelClient = cancelClient
	// No failure below may leave the client, lease and keepalive running with this node's
	// member key published: peers would route real traffic for up to the lease TTL to a node
	// that never finished starting. Revoking the lease deletes the member key with it.
	started := false
	defer func() {
		if !started {
			// nothing of ours is running yet, so giving up the lease is unambiguously right
			x.stopping.Store(true)
			x.releaseEtcd(true)
		}
	}()
	grantCtx, grantCancel := x.requestContext()
	leaseResp, err := etcdClient.Grant(grantCtx, x.config.etcdLeaseTTLSecond)
	grantCancel()
	if err != nil {
		return fmt.Errorf("grant etcd lease: %w", err)
	}
	x.leaseId = leaseResp.ID
	ctx, cancel := context.WithCancel(context.Background())
	x.cancelKeepAlive = cancel
	keepAliveChan, err := etcdClient.KeepAlive(ctx, leaseResp.ID)
	if err != nil {
		return fmt.Errorf("start etcd lease keepalive: %w", err)
	}
	// Load the member set FIRST, then register, then watch. grpc is already accepting when
	// Start calls us, so any window where our member key is published while nodeMap is still
	// empty resolves cluster envelopes to no owner and drops them.
	rev, err := x.loadMembers()
	if err != nil {
		return err
	}
	// Keep the client alive for rollback once registration can publish a key.
	// The registration transaction itself still observes startCtx.
	if !detach() || startCtx.Err() != nil {
		return startCtx.Err()
	}
	rev, err = x.register(startCtx, addr, rev)
	if err != nil {
		return err
	}
	err = x.watchMembers(startCtx, rev)
	if err != nil {
		return err
	}
	x.keepAlive(keepAliveChan)
	started = true
	return nil
}

// releaseEtcd undoes whatever start() acquired: the keepalive context, the lease and the client.
// Called once, either on failed startup or at shutdown.
//
// revokeLease=true also removes every key bound to the lease — this node's member entry and all
// of its grain locks — which is correct once nothing is running here. revokeLease=false leaves the
// lease to expire on its own, and that is what keeps a still-running activation's lock held.
func (x *providerEtcd) releaseEtcd(revokeLease bool) {
	if x.cancelKeepAlive != nil {
		x.cancelKeepAlive()
		x.cancelKeepAlive = nil
	}
	if x.client != nil && x.leaseId != 0 {
		if revokeLease {
			ctx, cancel := context.WithTimeout(context.Background(), x.config.etcdDialTimeout)
			defer cancel()
			if _, err := x.client.Revoke(ctx, x.leaseId); err != nil {
				x.logger.Info("cluster provider etcd revoke lease err", "err", err)
			}
		} else {
			// Keepalive is already cancelled above, so the lease dies on its own after the TTL.
			// Until then this node's grain locks stay held — which is the point: an activation
			// that never stopped must not have its lock handed to a peer. The cost is that the
			// member key lingers too, so peers keep routing here for up to the TTL.
			x.logger.Warn("cluster provider etcd lease left to EXPIRE instead of revoked: "+
				"actors did not drain, so their grain locks stay held; peers may keep routing "+
				"to this node until the lease times out",
				"leaseTTLSecond", x.config.etcdLeaseTTLSecond)
		}

	}
	if x.client != nil {
		if err := x.client.Close(); err != nil {
			x.logger.Info("cluster provider etcd close client err", "err", err)
		}
	}
	if x.cancelClient != nil {
		x.cancelClient()
		x.cancelClient = nil
	}
	if x.client != nil {
		x.workers.Wait()
	}
}

func (x *providerEtcd) stop(revokeLease bool) {
	// flag the deliberate teardown BEFORE tearing anything down, so the background goroutines do
	// not mistake it for an etcd failure and stop the system again
	x.stopping.Store(true)
	x.releaseEtcd(revokeLease)
	x.logger.Info("cluster provider etcd stopped", "leaseRevoked", revokeLease)
}

func (x *providerEtcd) requestContext() (context.Context, context.CancelFunc) {
	return x.requestContextFrom(nil)
}

func (x *providerEtcd) requestContextFrom(parent context.Context) (context.Context, context.CancelFunc) {
	timeout := defaultEtcdRequestTimeout
	if x.config != nil && x.config.etcdRequestTimeout > 0 {
		timeout = x.config.etcdRequestTimeout
	}
	if parent == nil {
		return context.WithTimeout(x.client.Ctx(), timeout)
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	detach := context.AfterFunc(x.client.Ctx(), cancel)
	return ctx, func() {
		detach()
		cancel()
	}
}
