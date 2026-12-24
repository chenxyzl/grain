package ringbuffer

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type Item struct {
	i int
}

func TestPushPop(t *testing.T) {
	rb := New[Item](1024, 1024)
	for i := 0; i < 5000; i++ {
		if r := rb.Push(Item{i}); r != PushOK {
			t.Fatalf("push %d: got %v want PushOK", i, r)
		}
		item, ok := rb.Pop()
		if ok {
			if item.i != i {
				t.Fatal("invalid item popped")
			}
		}
	}
}

func TestPopEmptyNonBlocking(t *testing.T) {
	rb := New[Item](4, 4)
	if _, ok := rb.Pop(); ok {
		t.Fatal("Pop on empty buffer must return ok=false")
	}
}

// Doubling several times must not disturb FIFO order.
func TestGrowPreservesFIFO(t *testing.T) {
	rb := New[Item](2, 1024)
	const n = 500
	for i := 0; i < n; i++ {
		if r := rb.Push(Item{i}); r != PushOK {
			t.Fatalf("push %d unexpectedly failed: %v (cap=%d)", i, r, rb.Cap())
		}
	}
	if rb.Len() != n {
		t.Fatalf("len=%d want %d", rb.Len(), n)
	}
	if rb.Cap() < n {
		t.Fatalf("cap=%d should have grown to >= %d", rb.Cap(), n)
	}
	for i := 0; i < n; i++ {
		item, ok := rb.Pop()
		if !ok || item.i != i {
			t.Fatalf("pop %d: got (%v,%v) want (%d,true)", i, item, ok, i)
		}
	}
	if _, ok := rb.Pop(); ok {
		t.Fatal("buffer should be empty")
	}
}

// Grow from a wrapped state (head > tail): exercises the two-segment linearizing copy.
func TestGrowAfterWrap(t *testing.T) {
	rb := New[Item](4, 1024)
	for i := 0; i < 4; i++ {
		rb.Push(Item{i})
	}
	rb.Pop()
	rb.Pop()
	// tail wraps to 2, so head(2) == tail(2), size == 4: full and wrapped
	rb.Push(Item{4})
	rb.Push(Item{5})
	// grows while wrapped; remaining logical order is 2,3,4,5
	if r := rb.Push(Item{6}); r != PushOK {
		t.Fatalf("push after wrap-grow failed: %v", r)
	}
	want := []int{2, 3, 4, 5, 6}
	for _, w := range want {
		item, ok := rb.Pop()
		if !ok || item.i != w {
			t.Fatalf("wrap-grow order: got (%v,%v) want %d", item, ok, w)
		}
	}
}

// At max capacity Push must drop the NEW item and leave the queued ones intact.
func TestOverflowDropsNewItem(t *testing.T) {
	rb := New[Item](2, 2) // init==max==2, never grows
	if rb.Push(Item{1}) != PushOK {
		t.Fatal("push 1 should be OK")
	}
	if rb.Push(Item{2}) != PushOK {
		t.Fatal("push 2 should be OK")
	}
	if r := rb.Push(Item{3}); r != PushOverflow {
		t.Fatalf("push 3 at max cap: got %v want PushOverflow", r)
	}
	if item, ok := rb.Pop(); !ok || item.i != 1 {
		t.Fatalf("got %v,%v want 1", item, ok)
	}
	if item, ok := rb.Pop(); !ok || item.i != 2 {
		t.Fatalf("got %v,%v want 2", item, ok)
	}
	if _, ok := rb.Pop(); ok {
		t.Fatal("only two items should have been enqueued")
	}
}

func TestGrowStopsAtMax(t *testing.T) {
	rb := New[Item](2, 5) // doubles 2->4->5(capped), then overflow
	for i := 0; i < 5; i++ {
		if r := rb.Push(Item{i}); r != PushOK {
			t.Fatalf("push %d: got %v want PushOK (cap=%d)", i, r, rb.Cap())
		}
	}
	if rb.Cap() != 5 {
		t.Fatalf("cap=%d want 5 (capped at max)", rb.Cap())
	}
	if r := rb.Push(Item{99}); r != PushOverflow {
		t.Fatalf("push at max: got %v want PushOverflow", r)
	}
}

// Push after Close must not enqueue, but pre-close items stay poppable.
func TestClosedReturnsPushClosed(t *testing.T) {
	rb := New[Item](4, 4)
	rb.Push(Item{1})
	rb.Close()
	if r := rb.Push(Item{2}); r != PushClosed {
		t.Fatalf("push after close: got %v want PushClosed", r)
	}
	if item, ok := rb.Pop(); !ok || item.i != 1 {
		t.Fatalf("got %v,%v want 1", item, ok)
	}
	if _, ok := rb.Pop(); ok {
		t.Fatal("closed push must not have enqueued item 2")
	}
}

// Many producers, one consumer, maxCap large enough to absorb the load: every message must
// arrive exactly once and nothing may overflow.
func TestMPSCNoLossWhenSized(t *testing.T) {
	const producers = 16
	const perProducer = 1000
	const total = producers * perProducer

	rb := New[int](32, 1<<20) // grows freely; no overflow expected

	var overflow atomic.Int64
	var wg sync.WaitGroup
	wg.Add(producers)
	for p := 0; p < producers; p++ {
		go func(base int) {
			defer wg.Done()
			for i := 0; i < perProducer; i++ {
				if rb.Push(base*perProducer+i) == PushOverflow {
					overflow.Add(1)
				}
			}
		}(p)
	}

	var received int64
	seen := make([]bool, total)
	consumerDone := make(chan struct{})
	producersDone := make(chan struct{})
	go func() {
		for {
			if v, ok := rb.Pop(); ok {
				if seen[v] {
					t.Errorf("duplicate value %d", v)
				}
				seen[v] = true
				received++
			} else {
				select {
				case <-producersDone:
					for {
						if v, ok := rb.Pop(); ok {
							if seen[v] {
								t.Errorf("duplicate value %d", v)
							}
							seen[v] = true
							received++
						} else {
							close(consumerDone)
							return
						}
					}
				default:
				}
			}
		}
	}()

	wg.Wait()
	close(producersDone)

	select {
	case <-consumerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("consumer did not finish")
	}
	if overflow.Load() != 0 {
		t.Fatalf("unexpected overflow count: %d", overflow.Load())
	}
	if received != total {
		t.Fatalf("received %d want %d", received, total)
	}
}

func TestShrinkAfterBurst(t *testing.T) {
	rb := New[Item](8, 1024)
	for i := range 200 {
		if r := rb.Push(Item{i}); r != PushOK {
			t.Fatalf("push %d: %v", i, r)
		}
	}
	if rb.Cap() < 200 {
		t.Fatalf("expected cap >= 200, got %d", rb.Cap())
	}
	for i := range 200 {
		item, ok := rb.Pop()
		if !ok || item.i != i {
			t.Fatalf("pop %d: got (%v,%v)", i, item, ok)
		}
	}
	if rb.Cap() != 8 {
		t.Fatalf("expected cap shrunk back to 8, got %d", rb.Cap())
	}
	// Verify queue still works normally after shrink.
	for i := range 20 {
		if r := rb.Push(Item{i + 1000}); r != PushOK {
			t.Fatalf("post-shrink push %d: %v", i, r)
		}
	}
	for i := range 20 {
		item, ok := rb.Pop()
		if !ok || item.i != i+1000 {
			t.Fatalf("post-shrink pop %d: got (%v,%v)", i, item, ok)
		}
	}
}

func BenchmarkPushPop(b *testing.B) {
	rb := New[Item](1024, 1024)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rb.Push(Item{i})
		item, ok := rb.Pop()
		if ok {
			if item.i != i {
				b.Error("invalid item popped")
			}
		}
	}
}
