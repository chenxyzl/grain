package safemap_test

import (
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/chenxyzl/grain/internal/safemap"
	"github.com/chenxyzl/grain/internal/uuid"
)

const parallelism = 100

var (
	maxIdx        int64 = 10000
	idx           int64 = 0
	testStringMap       = safemap.NewStringC[string]()
)

func init() {
	ids, _ := uuid.NewUUID(1)
	for i := int64(0); i < maxIdx; i++ {
		sv := strconv.Itoa(int(ids.Generate()))
		testStringMap.Set(sv, sv)
	}
}

func BenchmarkStringMapGet(b *testing.B) {
	b.ResetTimer()
	b.SetParallelism(parallelism)
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			v := atomic.AddInt64(&idx, 1) % maxIdx
			testStringMap.Get(strconv.Itoa(int(v)))
		}
	})
}

func BenchmarkStringMapSet(b *testing.B) {
	b.ResetTimer()
	b.SetParallelism(parallelism)
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			v := atomic.AddInt64(&idx, 1) % maxIdx
			s := strconv.Itoa(int(v))
			testStringMap.Set(s, s)
		}
	})
}
