package queue

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// TestMemoryQueueGlobalRateLimit verifies the rate limit is global across the
// pool, not per worker. With rate=10/sec and 5 workers, 16 tasks must take
// >~1s. The previous per-worker design gave 5*10=50/sec and would finish in
// ~0.3s.
func TestMemoryQueueGlobalRateLimit(t *testing.T) {
	const rate = 10
	const workers = 5
	const tasks = 16

	q := NewMemoryQueue[int](100, workers, rate)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var done int64
	q.StartWorkers(ctx, func(context.Context, int) error {
		atomic.AddInt64(&done, 1)
		return nil
	})

	start := time.Now()
	for i := 0; i < tasks; i++ {
		if err := q.Push(ctx, i); err != nil {
			t.Fatal(err)
		}
	}

	deadline := time.After(5 * time.Second)
	for atomic.LoadInt64(&done) < tasks {
		select {
		case <-deadline:
			t.Fatalf("only %d/%d tasks processed", atomic.LoadInt64(&done), tasks)
		case <-time.After(10 * time.Millisecond):
		}
	}

	if elapsed := time.Since(start); elapsed < time.Second {
		t.Fatalf("processed %d tasks in %v — global rate limit not enforced", tasks, elapsed)
	}
}

// TestMemoryQueueNoRateLimit confirms rate=0 disables throttling entirely.
func TestMemoryQueueNoRateLimit(t *testing.T) {
	q := NewMemoryQueue[int](100, 4, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var done int64
	q.StartWorkers(ctx, func(context.Context, int) error {
		atomic.AddInt64(&done, 1)
		return nil
	})

	for i := 0; i < 50; i++ {
		if err := q.Push(ctx, i); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.After(2 * time.Second)
	for atomic.LoadInt64(&done) < 50 {
		select {
		case <-deadline:
			t.Fatalf("only %d/50 processed with no rate limit", atomic.LoadInt64(&done))
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestCancelWhileRateLimitedFinalizesBufferedTasks(t *testing.T) {
	q := NewMemoryQueue[int](3, 1, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	handled := make(chan int, 3)
	q.StartWorkers(ctx, func(ctx context.Context, p int) error {
		if ctx.Err() == nil {
			t.Error("handler should receive canceled context")
		}
		handled <- p
		return nil
	})
	for i := 0; i < 3; i++ {
		if err := q.Push(ctx, i); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.After(500 * time.Millisecond)
	for q.Len() == 3 {
		select {
		case <-deadline:
			t.Fatal("worker did not dequeue")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	q.CloseAndWait()
	if len(handled) != 3 || q.Len() != 0 {
		t.Fatalf("handled %d, remaining %d", len(handled), q.Len())
	}
	for i := 0; i < 3; i++ {
		if got := <-handled; got != i {
			t.Fatalf("task %d, want %d", got, i)
		}
	}
	if err := q.Push(t.Context(), 4); err != ErrClosed {
		t.Fatal(err)
	}
}

func TestCloseReleasesBlockedPush(t *testing.T) {
	q := NewMemoryQueue[int](1, 1, 0)
	if err := q.Push(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	pushed := make(chan error, 1)
	go func() { pushed <- q.Push(t.Context(), 2) }()
	q.CloseAndWait()
	select {
	case err := <-pushed:
		if err != ErrClosed {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("producer still blocked")
	}
}
