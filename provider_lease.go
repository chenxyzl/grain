package grain

import (
	"context"
	"errors"
	"fmt"

	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func (x *providerEtcd) setTxn(key, val string) (bool, error) {
	return x.createRegistration(nil, key, val)
}

// createRegistration 通过 etcd 事务原子抢占键（仅当键不存在时绑定当前租约写入）。
// 若键已存在（Else 分支读回当前值），当且仅当值与当前租约都匹配本节点时视为已成功拥有（用于重试幂等）。
func (x *providerEtcd) createRegistration(parent context.Context, key, val string) (bool, error) {
	ctx, cancel := x.requestContextFrom(parent)
	defer cancel()
	res, err := x.client.Txn(ctx).If(clientv3.Compare(clientv3.CreateRevision(key), "=", 0)).
		Then(clientv3.OpPut(key, val, clientv3.WithLease(x.leaseId))).Else(clientv3.OpGet(key)).Commit()
	if err != nil {
		return false, err
	}
	if res.Succeeded {
		return true, nil
	}
	return x.ownsRegistration(res.Responses[0].GetResponseRange().Kvs, val), nil
}

func (x *providerEtcd) ownsRegistration(kvs []*mvccpb.KeyValue, val string) bool {
	return len(kvs) == 1 && x.leaseId != 0 && kvs[0].Lease == int64(x.leaseId) && string(kvs[0].Value) == val
}

func (x *providerEtcd) removeTxn(key, val string) (bool, error) {
	return x.deleteOwned(key, clientv3.Compare(clientv3.Value(key), "=", val))
}

func (x *providerEtcd) deleteOwned(key string, conditions ...clientv3.Cmp) (bool, error) {
	return x.deleteOwnedContext(nil, key, conditions...)
}

// deleteOwnedContext 按「当前租约匹配 + 调用方附加条件」做 CAS 删除，
// 确保旧节点或复用 NodeID 的过期租约绝不会误删新节点写入的数据。
func (x *providerEtcd) deleteOwnedContext(parent context.Context, key string, conditions ...clientv3.Cmp) (bool, error) {
	if x.leaseId == 0 {
		return false, errors.New("grain: missing etcd lease")
	}
	ctx, cancel := x.requestContextFrom(parent)
	defer cancel()
	conditions = append(conditions, clientv3.Compare(clientv3.LeaseValue(key), "=", int64(x.leaseId)))
	res, err := x.client.Txn(ctx).If(conditions...).Then(clientv3.OpDelete(key)).Commit()
	if err != nil {
		return false, err
	}
	return res.Succeeded, nil
}

func (x *providerEtcd) keepAlive(keepAliveChan <-chan *clientv3.LeaseKeepAliveResponse) {
	x.workers.Go(func() {
		for {
			_, ok := <-keepAliveChan
			if ok {
				continue
			}
			if !x.stopping.Load() && x.fail != nil {
				x.logger.Warn("lease expired or KeepAlive channel closed")
				x.fail(fmt.Errorf("cluster provider error. will stop system"))
			}
			return
		}
	})
}
