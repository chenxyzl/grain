package grain

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func (x *providerEtcd) nodeExtData(subKey string) (string, error) {
	ctx, cancel := x.requestContext()
	defer cancel()
	key := x.config.getMemberExtDataPath(subKey, x.config.state.NodeId)
	rsp, err := x.client.Get(ctx, key)
	if err != nil {
		return "", err
	}
	for _, kv := range rsp.Kvs {
		return string(kv.Value), nil
	}
	return "", err
}

// SetNodeExtData writes node ext data bound to this node's lease, so it dies with the node.
func (x *providerEtcd) setNodeExtData(subKey string, val string) error {
	ctx, cancel := x.requestContext()
	defer cancel()
	key := x.config.getMemberExtDataPath(subKey, x.config.state.NodeId)
	_, err := x.client.Put(ctx, key, val, clientv3.WithLease(x.leaseId))
	return err
}

func (x *providerEtcd) removeNodeExtData(subKey string) error {
	_, err := x.deleteOwned(x.config.getMemberExtDataPath(subKey, x.config.state.NodeId))
	return err
}

// WatchNodeExtData delivers the snapshot and changes synchronously until
// cancellation or watch failure. The caller owns the goroutine running f.
func (x *providerEtcd) watchNodeExtData(ctx context.Context, subKey string, f func(NodeEvent)) error {
	key := x.config.getMemberExtDataPath(subKey)
	if subKey != "" {
		key += "/"
	}
	// Each exact subkey has a single node ID segment after its prefix.
	matches := func(k []byte) bool { return subKey == "" || !strings.Contains(strings.TrimPrefix(string(k), key), "/") }
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	detach := context.AfterFunc(x.client.Ctx(), cancel)
	defer detach()
	snapshotCtx, stop := context.WithTimeout(watchCtx, x.config.etcdRequestTimeout)
	rsp, err := x.client.Get(snapshotCtx, key, clientv3.WithPrefix())
	stop()
	if err != nil {
		return fmt.Errorf("load node data: %w", err)
	}
	for _, kv := range rsp.Kvs {
		if err := watchCtx.Err(); err != nil {
			return err
		}
		if !matches(kv.Key) {
			continue
		}
		f(NodeEvent{Type: NodePut, Key: string(kv.Key), Value: string(kv.Value)})
	}
	changes := x.client.Watch(watchCtx, key, clientv3.WithPrefix(), clientv3.WithRev(rsp.Header.Revision+1))
	for {
		select {
		case <-watchCtx.Done():
			return watchCtx.Err()
		case response, ok := <-changes:
			if !ok {
				if err := watchCtx.Err(); err != nil {
					return err
				}
				return errors.New("node data watch closed")
			}
			if err := response.Err(); err != nil {
				return err
			}
			for _, event := range response.Events {
				if err := watchCtx.Err(); err != nil {
					return err
				}
				if !matches(event.Kv.Key) {
					continue
				}
				kind := NodePut
				if event.Type == mvccpb.DELETE {
					kind = NodeDelete
				}
				f(NodeEvent{Type: kind, Key: string(event.Kv.Key), Value: string(event.Kv.Value)})
			}
		}
	}
}
