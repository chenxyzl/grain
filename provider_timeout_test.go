package grain

import (
	"context"
	"errors"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
)

type stalledKV struct {
	clientv3.KV
	t *testing.T
}

func (s stalledKV) wait(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok {
		s.t.Error("etcd request has no deadline")
		return errors.New("missing deadline")
	}
	<-ctx.Done()
	return ctx.Err()
}
func (s stalledKV) Put(ctx context.Context, _, _ string, _ ...clientv3.OpOption) (*clientv3.PutResponse, error) {
	return nil, s.wait(ctx)
}
func (s stalledKV) Get(ctx context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	return nil, s.wait(ctx)
}
func (s stalledKV) Delete(ctx context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.DeleteResponse, error) {
	return nil, s.wait(ctx)
}
func (s stalledKV) Txn(ctx context.Context) clientv3.Txn { return stalledTxn{s: s, ctx: ctx} }

type stalledTxn struct {
	s   stalledKV
	ctx context.Context
}

func (s stalledTxn) If(...clientv3.Cmp) clientv3.Txn        { return s }
func (s stalledTxn) Then(...clientv3.Op) clientv3.Txn       { return s }
func (s stalledTxn) Else(...clientv3.Op) clientv3.Txn       { return s }
func (s stalledTxn) Commit() (*clientv3.TxnResponse, error) { return nil, s.s.wait(s.ctx) }

func TestEtcdRequestsHaveDeadlines(t *testing.T) {
	client := clientv3.NewCtxClient(context.Background())
	client.KV = stalledKV{t: t}
	p := &providerEtcd{client: client, leaseId: 1, logger: discardLogger(), config: newConfig("test", "1", nil, WithEtcdRequestTimeout(time.Millisecond))}
	calls := map[string]func() error{
		"register event":   func() error { return p.registerEventStream(t.Context(), "key", "value") },
		"unregister event": func() error { return p.unregisterEventStream(t.Context(), "key") },
		"event snapshot":   func() error { _, err := p.watchEventStream(t.Context(), "key", nil); return err },
		"member snapshot":  func() error { _, err := p.loadMembers(); return err },
		"get ext":          func() error { _, _, err := p.nodeExtData("key"); return err },
		"put ext":          func() error { return p.setNodeExtData("key", "value") },
		"delete ext":       func() error { return p.removeNodeExtData("key") },
		"ext snapshot":     func() error { return p.watchNodeExtData(t.Context(), "key", nil) },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			if err := call(); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %v", err)
			}
		})
	}
	ok, err := p.setTxn("key", "value")
	if ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if ok, err = p.removeTxn("key", "value"); ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("timed-out transaction succeeded")
	}
}
