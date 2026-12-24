package testutil

import (
	"context"
	"errors"
	"testing"

	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// StalledKV stalls every etcd KV operation until its context expires and verifies every
// request carries a deadline.
type StalledKV struct {
	clientv3.KV
	T *testing.T
}

func (s StalledKV) wait(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok {
		s.T.Error("etcd request has no deadline")
		return errors.New("missing deadline")
	}
	<-ctx.Done()
	return ctx.Err()
}

func (s StalledKV) Put(ctx context.Context, _, _ string, _ ...clientv3.OpOption) (*clientv3.PutResponse, error) {
	return nil, s.wait(ctx)
}
func (s StalledKV) Get(ctx context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	return nil, s.wait(ctx)
}
func (s StalledKV) Delete(ctx context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.DeleteResponse, error) {
	return nil, s.wait(ctx)
}
func (s StalledKV) Txn(ctx context.Context) clientv3.Txn { return stalledTxn{s: s, ctx: ctx} }

type stalledTxn struct {
	s   StalledKV
	ctx context.Context
}

func (s stalledTxn) If(...clientv3.Cmp) clientv3.Txn        { return s }
func (s stalledTxn) Then(...clientv3.Op) clientv3.Txn       { return s }
func (s stalledTxn) Else(...clientv3.Op) clientv3.Txn       { return s }
func (s stalledTxn) Commit() (*clientv3.TxnResponse, error) { return nil, s.s.wait(s.ctx) }

// LosingThenWinningKV fails the first Txn (simulating an ID race loss), returns a snapshot
// at Revision 42 on Get, and succeeds on the second Txn.
type LosingThenWinningKV struct {
	clientv3.KV
	txnCalls int
}

type fakeRegisterTxn struct {
	kv  *LosingThenWinningKV
	ctx context.Context
}

func (f fakeRegisterTxn) If(...clientv3.Cmp) clientv3.Txn  { return f }
func (f fakeRegisterTxn) Then(...clientv3.Op) clientv3.Txn { return f }
func (f fakeRegisterTxn) Else(...clientv3.Op) clientv3.Txn { return f }
func (f fakeRegisterTxn) Commit() (*clientv3.TxnResponse, error) {
	f.kv.txnCalls++
	if f.kv.txnCalls == 1 {
		return &clientv3.TxnResponse{
			Succeeded: false,
			Responses: []*etcdserverpb.ResponseOp{
				{Response: &etcdserverpb.ResponseOp_ResponseRange{ResponseRange: &etcdserverpb.RangeResponse{}}},
			},
		}, nil
	}
	return &clientv3.TxnResponse{Succeeded: true}, nil
}

func (k *LosingThenWinningKV) Txn(ctx context.Context) clientv3.Txn {
	return fakeRegisterTxn{kv: k, ctx: ctx}
}

func (k *LosingThenWinningKV) Get(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	return &clientv3.GetResponse{
		Header: &etcdserverpb.ResponseHeader{Revision: 42},
		Kvs: []*mvccpb.KeyValue{
			{Key: []byte("/test/member/1"), Value: []byte(`{"NodeId":1,"Address":"10.0.0.1:9000"}`)},
		},
	}, nil
}

// WatchFixture implements clientv3.KV and clientv3.Watcher with test-controlled snapshot
// responses and watch channels.
type WatchFixture struct {
	clientv3.KV
	clientv3.Watcher
	Snapshots chan *clientv3.GetResponse
	Channels  chan chan clientv3.WatchResponse
}

func (w *WatchFixture) Get(ctx context.Context, _ string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	select {
	case resp := <-w.Snapshots:
		if resp == nil {
			return nil, errors.New("snapshot failed")
		}
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (w *WatchFixture) Watch(ctx context.Context, _ string, _ ...clientv3.OpOption) clientv3.WatchChan {
	ch := make(chan clientv3.WatchResponse, 8)
	ch <- clientv3.WatchResponse{Created: true}
	w.Channels <- ch
	return ch
}
