package grain

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/chenxyzl/grain/internal/testutil"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func TestEtcdRequestsHaveDeadlines(t *testing.T) {
	client := clientv3.NewCtxClient(context.Background())
	client.KV = testutil.StalledKV{T: t}
	p := &providerEtcd{client: client, leaseId: 1, logger: discardLogger(), config: newConfig("test", "1", nil, WithEtcdRequestTimeout(time.Millisecond))}
	calls := map[string]func() error{
		"register event":   func() error { return p.registerEventStream(t.Context(), "key", "value") },
		"unregister event": func() error { return p.unregisterEventStream(t.Context(), "key") },
		"event snapshot":   func() error { _, err := p.watchEventStream(t.Context(), "key", nil); return err },
		"member snapshot":  func() error { _, err := p.loadMembers(t.Context()); return err },
		"get ext":          func() error { _, _, err := p.nodeExtData(t.Context(), "key"); return err },
		"put ext":          func() error { return p.setNodeExtData(t.Context(), "key", "value") },
		"delete ext":       func() error { return p.removeNodeExtData(t.Context(), "key") },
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
