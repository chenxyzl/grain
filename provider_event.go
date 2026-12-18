package grain

import (
	clientv3 "go.etcd.io/etcd/client/v3"
)

// registerEventStream puts path=val bound to this node's lease, so the entry dies with the node.
func (x *providerEtcd) registerEventStream(path string, val string) error {
	ctx, cancel := x.requestContext()
	defer cancel()
	_, err := x.client.Put(ctx, path, val, clientv3.WithLease(x.leaseId))
	return err
}

func (x *providerEtcd) unregisterEventStream(path string) error {
	_, err := x.deleteOwned(path)
	return err
}
