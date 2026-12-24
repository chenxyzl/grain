package safemap

import (
	"hash/maphash"
	"sync"
	"unsafe"
)

const ShardCount = 32

// shardSeed seeds the shard hash; one process-wide seed is fine, sharding is never persisted.
var shardSeed = maphash.MakeSeed()

// ConcurrentMap is a concurrency-safe string-keyed map split over ShardCount independently
// locked shards spaced 64 bytes apart to eliminate false sharing under high concurrency.
type ConcurrentMap[V any] struct {
	shards *[ShardCount]ConcurrentMapShared[V]
}

type concurrentMapShardBody[V any] struct {
	items        map[string]V
	sync.RWMutex // guards items
}

// ConcurrentMapShared is one shard of a ConcurrentMap, padded to a 64-byte stride on both
// 32-bit and 64-bit architectures.
type ConcurrentMapShared[V any] struct {
	concurrentMapShardBody[V]
	_ [(64 - unsafe.Sizeof(concurrentMapShardBody[int]{})%64) % 64]byte
}

// NewStringC creates a concurrent map with string keys.
func NewStringC[V any]() ConcurrentMap[V] {
	shards := new([ShardCount]ConcurrentMapShared[V])
	for i := range ShardCount {
		shards[i].items = make(map[string]V)
	}
	return ConcurrentMap[V]{shards: shards}
}

// GetShard returns the shard owning key. Directly hashes with runtime AES-accelerated maphash
// without an indirect function pointer call.
func (m *ConcurrentMap[V]) GetShard(key string) *ConcurrentMapShared[V] {
	return &m.shards[uint(maphash.String(shardSeed, key))&(ShardCount-1)]
}

// Set stores value under key, returning the previous value and whether there was one.
func (m *ConcurrentMap[V]) Set(key string, value V) (V, bool) {
	shard := m.GetShard(key)
	shard.Lock()
	v, b := shard.items[key]
	shard.items[key] = value
	shard.Unlock()
	return v, b
}

// SetIfNotExist stores value only if key is absent, returning the old value and whether it existed.
func (m *ConcurrentMap[V]) SetIfNotExist(key string, value V) (V, bool) {
	shard := m.GetShard(key)
	shard.Lock()
	v, b := shard.items[key]
	if !b {
		shard.items[key] = value
	}
	shard.Unlock()
	return v, b
}

func (m *ConcurrentMap[V]) Get(key string) (V, bool) {
	shard := m.GetShard(key)
	shard.RLock()
	val, ok := shard.items[key]
	shard.RUnlock()
	return val, ok
}

func (m *ConcurrentMap[V]) Count() int {
	count := 0
	for i := range ShardCount {
		shard := &m.shards[i]
		shard.RLock()
		count += len(shard.items)
		shard.RUnlock()
	}
	return count
}

// RemoveCb runs under the shard's write lock (MUST NOT touch this map); returning true removes.
type RemoveCb[V any] func(key string, v V, exists bool) bool

// RemoveCb calls cb with the key's current value under the shard's write lock, deleting the
// entry if cb returns true and it exists. Returns cb's result even when the key was absent.
func (m *ConcurrentMap[V]) RemoveCb(key string, cb RemoveCb[V]) bool {
	shard := m.GetShard(key)
	shard.Lock()
	defer shard.Unlock()
	v, ok := shard.items[key]
	remove := cb(key, v, ok)
	if remove && ok {
		delete(shard.items, key)
	}
	return remove
}

// IterCb is called for every key/value; the view is consistent within a shard, not across them.
type IterCb[V any] func(key string, v V)

// IterCb is the cheapest way to read every element. WARNING: fn runs under the shard's read
// lock, so it MUST NOT call back into this map — snapshot here and act afterwards instead.
func (m *ConcurrentMap[V]) IterCb(fn IterCb[V]) {
	for i := range ShardCount {
		func(shard *ConcurrentMapShared[V]) {
			shard.RLock()
			defer shard.RUnlock()
			for key, value := range shard.items {
				fn(key, value)
			}
		}(&m.shards[i])
	}
}
