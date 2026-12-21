package grain

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func validateNodeExtSubKey(subKey string, allowEmpty bool) error {
	if subKey == "" {
		if allowEmpty {
			return nil
		}
		return errors.New("grain: empty node ext data subKey")
	}
	if strings.HasPrefix(subKey, "/") || strings.HasSuffix(subKey, "/") || strings.Contains(subKey, "//") {
		return fmt.Errorf("grain: invalid node ext data subKey %q", subKey)
	}
	return nil
}

func (x *providerEtcd) nodeExtData(subKey string) (string, bool, error) {
	ctx, cancel := x.requestContext()
	defer cancel()
	key := x.config.getMemberExtDataPath(subKey, x.config.state.NodeId)
	rsp, err := x.client.Get(ctx, key)
	if err != nil {
		return "", false, err
	}
	for _, kv := range rsp.Kvs {
		return string(kv.Value), true, nil
	}
	return "", false, nil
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

func (x *providerEtcd) parseNodeExtEvent(eventType NodeEventType, rawKey, value string) NodeEvent {
	ev := NodeEvent{Type: eventType, Key: rawKey, Value: value}
	prefix := x.config.getMemberExtDataPath("")
	if rest, ok := strings.CutPrefix(rawKey, prefix); ok {
		if i := strings.LastIndexByte(rest, '/'); i > 0 {
			ev.SubKey = rest[:i]
			if id, err := strconv.ParseUint(rest[i+1:], 10, 64); err == nil {
				ev.NodeID = id
			}
		}
	}
	return ev
}

// WatchNodeExtData delivers the snapshot and changes synchronously until
// cancellation or watch failure. The caller owns the goroutine running f.
func (x *providerEtcd) watchNodeExtData(ctx context.Context, subKey string, f func(NodeEvent)) error {
	if ctx == nil {
		return errors.New("grain: nil context")
	}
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
		f(x.parseNodeExtEvent(NodePut, string(kv.Key), string(kv.Value)))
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
				f(x.parseNodeExtEvent(kind, string(event.Kv.Key), string(event.Kv.Value)))
			}
		}
	}
}
