package queue

import (
	"context"
	"errors"
	"sync"
	"time"
)

var ErrClosed = errors.New("memory queue closed")

type MemoryQueue[T any] struct {
	ch       chan T
	workers  int
	rate     int
	queueTyp string
	stopped  chan struct{}
	stopOnce sync.Once
	pushes   sync.RWMutex
	pool     sync.WaitGroup
}

func NewMemoryQueue[T any](size, workers, rateLimitPerSec int) *MemoryQueue[T] {
	if size <= 0 {
		size = 100
	}
	if workers <= 0 {
		workers = 10
	}
	return &MemoryQueue[T]{
		ch:       make(chan T, size),
		workers:  workers,
		rate:     rateLimitPerSec,
		queueTyp: "memory",
		stopped:  make(chan struct{}),
	}
}

func (q *MemoryQueue[T]) Push(ctx context.Context, p T) error {
	q.pushes.RLock()
	defer q.pushes.RUnlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-q.stopped:
		return ErrClosed
	default:
	}
	select {
	case q.ch <- p:
		return nil
	case <-q.stopped:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// CloseAndWait stops admission and joins every worker. Close stopped first
// to release producers that are waiting for buffer space, then close ch only
// after all in-flight sends have returned.
func (q *MemoryQueue[T]) CloseAndWait() {
	q.stopOnce.Do(func() {
		close(q.stopped)
		q.pushes.Lock()
		close(q.ch)
		q.pushes.Unlock()
	})
	q.pool.Wait()
}

func (q *MemoryQueue[T]) StartWorkers(ctx context.Context, handler WorkerHandler[T]) {
	// A single shared ticker throttles the whole pool: every interval emits one
	// tick, and only one worker can receive it, so the global dispatch rate is
	// q.rate/sec regardless of worker count. A per-worker ticker (the previous
	// design) would have multiplied the effective rate by q.workers.
	var ticker *time.Ticker
	if q.rate > 0 {
		ticker = time.NewTicker(time.Second / time.Duration(q.rate))
	}

	for i := 0; i < q.workers; i++ {
		q.pool.Go(func() {
			for p := range q.ch {
				if ticker != nil {
					select {
					case <-ticker.C:
					case <-ctx.Done():
					}
				}
				// Even after cancellation the handler owns finalization of
				// buffered or rate-limited tasks. It must honor ctx.Err().
				_ = handler(ctx, p)
			}
		})
	}
	go func() {
		select {
		case <-ctx.Done():
			q.CloseAndWait()
		case <-q.stopped:
			q.pool.Wait()
		}
		if ticker != nil {
			ticker.Stop()
		}
	}()
}

func (q *MemoryQueue[T]) Len() int { return len(q.ch) }

func (q *MemoryQueue[T]) Workers() int { return q.workers }

func (q *MemoryQueue[T]) Type() string { return q.queueTyp }

func (q *MemoryQueue[T]) RateLimitPerSec() int { return q.rate }
