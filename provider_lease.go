package grain

import (
	"context"
	"errors"
	"fmt"

	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// Per-ID creation is serialized locally. A retry may recover a committed write
// only when the value and the current system's unique lease both match.
func (x *providerEtcd) setTxn(key, val string) (bool, error) {
	return x.createRegistration(x.client.Ctx(), key, val)
}

func (x *providerEtcd) createRegistration(parent context.Context, key, val string) (bool, error) {
	ctx, cancel := context.WithTimeout(parent, x.config.etcdRequestTimeout)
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

// A replacement can reuse a node ID before old cleanup finishes. Compare the
// lease in the delete transaction. Missing or replaced metadata needs no retry.
// Actor locks additionally compare the address and require a successful match.
func (x *providerEtcd) deleteOwned(key string, conditions ...clientv3.Cmp) (bool, error) {
	return x.deleteOwnedContext(nil, key, conditions...)
}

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
				//x.logger.Info("etcd alive")
				continue
			}
			// The channel closes both on a genuine lease loss and on our own teardown;
			// `stopping` is what distinguishes them.
			if !x.stopping.Load() && x.fail != nil {
				x.logger.Warn("lease expired or KeepAlive channel closed")
				x.fail(fmt.Errorf("cluster provider error. will stop system"))
			}
			return
		}
	})
}
