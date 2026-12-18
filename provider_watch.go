package grain

import (
	"context"
	"errors"
	"fmt"

	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// openWatch waits for etcd's creation acknowledgement before reporting readiness.
// Only the handshake is bounded by startup and the ordinary RPC timeout.
func (x *providerEtcd) openWatch(start context.Context, prefix string, rev int64) (clientv3.WatchChan, context.CancelFunc, error) {
	handshake, stop := context.WithTimeout(start, x.config.etcdRequestTimeout)
	defer stop()
	lifetime, cancel := context.WithCancel(x.client.Ctx())
	detach := context.AfterFunc(handshake, cancel)
	ch := x.client.Watch(lifetime, prefix, clientv3.WithPrefix(), clientv3.WithRev(rev+1), clientv3.WithCreatedNotify())
	var err error
	select {
	case <-lifetime.Done():
		err = lifetime.Err()
	case first, ok := <-ch:
		switch {
		case !ok:
			err = errors.New("watch closed before creation")
		case first.Err() != nil:
			err = first.Err()
		case !first.Created:
			err = errors.New("missing watch creation acknowledgement")
		}
	}
	detach()
	if handshake.Err() != nil {
		err = handshake.Err()
	}
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("watch %q: %w", prefix, err)
	}
	return ch, cancel, nil
}

// A single goroutine owns known and delivers changes in revision order.
// Replaying only PUTs after compaction would retain peers deleted during the gap.
type eventWatch struct {
	provider *providerEtcd
	prefix   string
	apply    func(watchOp, string, []byte)
	known    map[string]struct{}
}

func (w *eventWatch) sync(ctx context.Context) (clientv3.WatchChan, context.CancelFunc, error) {
	x := w.provider
	request, cancel := context.WithTimeout(ctx, x.config.etcdRequestTimeout)
	snapshot, err := x.client.Get(request, w.prefix, clientv3.WithPrefix())
	cancel()
	if err != nil {
		return nil, nil, fmt.Errorf("load event subscriptions: %w", err)
	}
	changes, stop, err := x.openWatch(ctx, w.prefix, snapshot.Header.Revision)
	if err != nil {
		return nil, nil, err
	}
	current := make(map[string]struct{}, len(snapshot.Kvs))
	for _, kv := range snapshot.Kvs {
		key := string(kv.Key)
		current[key] = struct{}{}
		w.apply(watchPut, key, kv.Value)
	}
	for key := range w.known {
		if _, ok := current[key]; !ok {
			w.apply(watchDelete, key, nil)
		}
	}
	w.known = current
	return changes, stop, nil
}

func (w *eventWatch) run(life context.Context, ch clientv3.WatchChan, stop context.CancelFunc) {
	x := w.provider
	for {
		detach := context.AfterFunc(life, stop)
		var cause error
		for response := range ch {
			if cause = response.Err(); cause != nil {
				break
			}
			for _, event := range response.Events {
				key := string(event.Kv.Key)
				if event.Type == mvccpb.DELETE {
					delete(w.known, key)
					w.apply(watchDelete, key, nil)
				} else {
					w.known[key] = struct{}{}
					w.apply(watchPut, key, event.Kv.Value)
				}
			}
		}
		detach()
		stop()
		if x.stopping.Load() || life.Err() != nil {
			return
		}
		x.logger.Warn("event subscription watch lost, reloading snapshot", "err", cause)
		var err error
		ch, stop, err = w.sync(life)
		if err != nil {
			if !x.stopping.Load() && life.Err() == nil {
				x.fail(fmt.Errorf("restore event subscription watch: %w", err))
			}
			return
		}
	}
}

func (x *providerEtcd) watchEventStream(ctx context.Context, prefix string, f func(watchOp, string, []byte)) (context.CancelFunc, error) {
	w := &eventWatch{provider: x, prefix: prefix, apply: f}
	changes, stop, err := w.sync(ctx)
	if err != nil {
		return nil, err
	}
	life, cancel := context.WithCancel(x.client.Ctx())
	done := make(chan struct{})
	x.workers.Go(func() { defer close(done); defer cancel(); w.run(life, changes, stop) })
	return func() { cancel(); <-done }, nil
}
