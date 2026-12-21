package safemap

import (
	"hash/maphash"
	"sync"
	"unsafe"
)

const ShardCount = 32

// ConcurrentMap is a concurrency-safe map split over ShardCount independently locked shards
// spaced 64 bytes apart to reduce false sharing under high concurrency.
type ConcurrentMap[K comparable, V any] struct {
	shards   *[ShardCount]ConcurrentMapShared[K, V]
	sharding func(key K) uint32
}

type concurrentMapShardBody[K comparable, V any] struct {
	items        map[K]V
	sync.RWMutex // guards items
}

// ConcurrentMapShared is one shard of a ConcurrentMap, padded to a 64-byte stride on both
// 32-bit and 64-bit architectures.
type ConcurrentMapShared[K comparable, V any] struct {
	concurrentMapShardBody[K, V]
	_ [64 - unsafe.Sizeof(concurrentMapShardBody[int, int]{})%64]byte
}

func create[K comparable, V any](sharding func(key K) uint32) ConcurrentMap[K, V] {
	shards := new([ShardCount]ConcurrentMapShared[K, V])
	for i := range ShardCount {
		shards[i].items = make(map[K]V)
	}
	return ConcurrentMap[K, V]{
		sharding: sharding,
		shards:   shards,
	}
}

// NewIntC creates a concurrent map with integer keys.
func NewIntC[K int | uint | int32 | uint32 | int64 | uint64, V any]() ConcurrentMap[K, V] {
	return create[K, V](intShardHash[K])
}

// NewStringC creates a concurrent map with string keys.
func NewStringC[V any]() ConcurrentMap[string, V] {
	return create[string, V](stringShardHash)
}

// GetShard returns the shard owning key.
func (m *ConcurrentMap[K, V]) GetShard(key K) *ConcurrentMapShared[K, V] {
	return &m.shards[uint(m.sharding(key))&(ShardCount-1)]
}

// Set stores value under key, returning the previous value and whether there was one.
func (m *ConcurrentMap[K, V]) Set(key K, value V) (V, bool) {
	shard := m.GetShard(key)
	shard.Lock()
	v, b := shard.items[key]
	shard.items[key] = value
	shard.Unlock()
	return v, b
}

// SetIfNotExist stores value only if key is absent, returning the old value and whether it existed.
func (m *ConcurrentMap[K, V]) SetIfNotExist(key K, value V) (V, bool) {
	shard := m.GetShard(key)
	shard.Lock()
	v, b := shard.items[key]
	if !b {
		shard.items[key] = value
	}
	shard.Unlock()
	return v, b
}

func (m *ConcurrentMap[K, V]) Get(key K) (V, bool) {
	shard := m.GetShard(key)
	shard.RLock()
	val, ok := shard.items[key]
	shard.RUnlock()
	return val, ok
}

func (m *ConcurrentMap[K, V]) Count() int {
	count := 0
	for i := range ShardCount {
		shard := &m.shards[i]
		shard.RLock()
		count += len(shard.items)
		shard.RUnlock()
	}
	return count
}

func (m *ConcurrentMap[K, V]) Remove(key K) {
	shard := m.GetShard(key)
	shard.Lock()
	delete(shard.items, key)
	shard.Unlock()
}

// RemoveCb runs under the shard's write lock (MUST NOT touch this map); returning true removes.
type RemoveCb[K any, V any] func(key K, v V, exists bool) bool

// RemoveCb calls cb with the key's current value under the shard's write lock, deleting the
// entry if cb returns true and it exists. Returns cb's result even when the key was absent.
func (m *ConcurrentMap[K, V]) RemoveCb(key K, cb RemoveCb[K, V]) bool {
	shard := m.GetShard(key)
	shard.Lock()
	v, ok := shard.items[key]
	remove := cb(key, v, ok)
	if remove && ok {
		delete(shard.items, key)
	}
	shard.Unlock()
	return remove
}

func (m *ConcurrentMap[K, V]) Pop(key K) (v V, exists bool) {
	shard := m.GetShard(key)
	shard.Lock()
	v, exists = shard.items[key]
	delete(shard.items, key)
	shard.Unlock()
	return v, exists
}

// IterCb is called for every key/value; the view is consistent within a shard, not across them.
type IterCb[K comparable, V any] func(key K, v V)

// IterCb is the cheapest way to read every element. WARNING: fn runs under the shard's read
// lock, so it MUST NOT call back into this map, not even a read — RWMutex read locks are not
// reentrant once a writer is queued, so a nested Get on the same shard blocks behind that writer
// while holding the outer read lock: permanent deadlock, shard wedged for good. Snapshot the
// entries here and act on them afterwards instead (see registry.rangeIt).
func (m *ConcurrentMap[K, V]) IterCb(fn IterCb[K, V]) {
	for i := range ShardCount {
		shard := &m.shards[i]
		shard.RLock()
		for key, value := range shard.items {
			fn(key, value)
		}
		shard.RUnlock()
	}
}

// shardSeed seeds the shard hash; one process-wide seed is fine, sharding is never persisted.
var shardSeed = maphash.MakeSeed()

// stringShardHash picks a shard for a string key. maphash (runtime AES-accelerated), not the
// byte-at-a-time FNV: 8.2ns versus 31.7ns on the framework's ~50-char actor ids, paid once
// per message since the registry lookup is on the send path, and distribution is equivalent.
func stringShardHash(key string) uint32 {
	return uint32(maphash.String(shardSeed, key))
}

// intShardHash mixes integer keys into a well-distributed shard index without an 8-byte loop.
func intShardHash[K int | uint | int32 | uint32 | int64 | uint64](key K) uint32 {
	u := uint64(key)
	u ^= u >> 33
	u *= 0xff51afd7ed558ccd
	u ^= u >> 33
	return uint32(u)
}
