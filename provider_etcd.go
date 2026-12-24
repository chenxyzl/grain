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

	// stopping lets background goroutines distinguish deliberate teardown from etcd failures.
	stopping atomic.Bool

	nodeChangeLocker sync.RWMutex
	version          int64 // protected by nodeChangeLocker; published atomically inside nodes
	nodeMap          map[uint64]nodeState
	// nodes holds the immutable snapshot + version pair so readers never observe a version
	// ahead of its corresponding node slice.
	nodes atomic.Pointer[nodesSnapshot]
}

func (x *providerEtcd) start(startCtx context.Context, fail func(error), clusterMemberChangedListener func(), addr string, config *config, logger *slog.Logger) error {
	x.logger = logger
	x.fail = fail
	x.clusterMemberChangedListener = clusterMemberChangedListener
	x.config = config
	x.nodeChangeLocker.Lock()
	x.version = 0
	x.nodeMap = make(map[uint64]nodeState)
	x.publishNodesLocked() // publishes version 1 (0 reserved for uninitialized)
	x.nodeChangeLocker.Unlock()

	lifetime, cancelClient := context.WithCancel(context.Background())
	detach := context.AfterFunc(startCtx, cancelClient)
	defer detach()
	etcdClient, err := clientv3.New(clientv3.Config{
		Context:     lifetime,
		Endpoints:   config.clusterUrls,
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
	started := false
	defer func() {
		if !started {
			detach()
			x.stopping.Store(true)
			x.releaseEtcd(true)
		}
	}()
	grantCtx, grantCancel := x.requestContextFrom(startCtx)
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
	// KeepAlive 已建立，后续 loadMembers/register/watchMembers 各自通过 requestContextFrom(startCtx)
	// 响应启动取消，此处解除 startCtx -> cancelClient 绑定，确保回滚时先 Revoke 租约再取消 client。
	if !detach() || startCtx.Err() != nil {
		return startCtx.Err()
	}
	rev, err := x.loadMembers(startCtx)
	if err != nil {
		return err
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

// releaseEtcd 按严格顺序释放 etcd 资源：
// 1. 停止 KeepAlive 续约；2. 若允许则主动 Revoke 租约（必须在 cancelClient 之前完成）；
// 3. 取消 client 生命周期并关闭连接；4. 等待所有后台 watch/keepAlive 协程彻底退出。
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
			x.logger.Warn("cluster provider etcd lease left to EXPIRE instead of revoked: "+
				"actors did not drain, so their grain locks stay held; peers may keep routing "+
				"to this node until the lease times out",
				"leaseTTLSecond", x.config.etcdLeaseTTLSecond)
		}
	}
	if x.cancelClient != nil {
		x.cancelClient()
		x.cancelClient = nil
	}
	if x.client != nil {
		if err := x.client.Close(); err != nil {
			x.logger.Info("cluster provider etcd close client err", "err", err)
		}
	}
	x.workers.Wait()
}

func (x *providerEtcd) stop(revokeLease bool) {
	x.stopping.Store(true)
	x.releaseEtcd(revokeLease)
	x.logger.Info("cluster provider etcd stopped", "leaseRevoked", revokeLease)
}

func (x *providerEtcd) requestContextFrom(parent context.Context) (context.Context, context.CancelFunc) {
	timeout := x.config.etcdRequestTimeout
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
