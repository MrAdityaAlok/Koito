package queue

import (
	"context"
	"net/http"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// RequestResult holds the result of a queued request.
type RequestResult struct {
	Body []byte
	Err  error
}

// RequestFunc performs an HTTP request using the provided client and sends its result to done.
type RequestFunc func(client *http.Client, done chan<- RequestResult)

type queuedJob struct {
	ctx  context.Context
	fn   RequestFunc
	done chan RequestResult
}

type RequestQueue struct {
	client  *http.Client
	limiter *rate.Limiter
	queue   chan queuedJob
	admit   sync.RWMutex
	wg      sync.WaitGroup
	ctx     context.Context
	cancel  context.CancelFunc
}

// NewRequestQueue creates a rate-limited request queue (rps requests/sec, burst capacity).
func NewRequestQueue(rps int, burst int) *RequestQueue {
	ctx, cancel := context.WithCancel(context.Background())
	q := &RequestQueue{
		client:  &http.Client{Timeout: 10 * time.Second},
		limiter: rate.NewLimiter(rate.Every(time.Second/time.Duration(rps)), burst),
		queue:   make(chan queuedJob, 100),
		ctx:     ctx,
		cancel:  cancel,
	}
	q.start()
	return q
}

// Enqueue schedules job respecting both caller ctx cancellation and queue shutdown.
func (q *RequestQueue) Enqueue(ctx context.Context, job RequestFunc) <-chan RequestResult {
	resultChan := make(chan RequestResult, 1)
	// Coordinate with draining so shutdown cannot leave an accepted job stranded.
	q.admit.RLock()
	defer q.admit.RUnlock()
	if q.ctx.Err() != nil {
		resultChan <- RequestResult{Err: q.ctx.Err()}
		return resultChan
	}
	if ctx.Err() != nil {
		resultChan <- RequestResult{Err: ctx.Err()}
		return resultChan
	}

	item := queuedJob{ctx: ctx, fn: job, done: resultChan}
	select {
	case <-q.ctx.Done():
		resultChan <- RequestResult{Err: q.ctx.Err()}
	case <-ctx.Done():
		resultChan <- RequestResult{Err: ctx.Err()}
	case q.queue <- item:
	}
	return resultChan
}

func (q *RequestQueue) start() {
	q.wg.Add(1)
	go func() {
		defer q.wg.Done()
		for {
			select {
			case <-q.ctx.Done():
				q.drain()
				return
			case item := <-q.queue:
				if item.ctx.Err() != nil {
					item.done <- RequestResult{Err: item.ctx.Err()}
					continue
				}
				waitCtx, cancelWait := context.WithCancel(item.ctx)
				stop := context.AfterFunc(q.ctx, cancelWait)
				waitErr := q.limiter.Wait(waitCtx)
				stop()
				cancelWait()
				if waitErr != nil {
					if q.ctx.Err() != nil {
						item.done <- RequestResult{Err: q.ctx.Err()}
						q.drain()
						return
					}
					item.done <- RequestResult{Err: waitErr}
					continue
				}
				if q.ctx.Err() != nil {
					item.done <- RequestResult{Err: q.ctx.Err()}
					q.drain()
					return
				}
				if item.ctx.Err() != nil {
					item.done <- RequestResult{Err: item.ctx.Err()}
					continue
				}
				go item.fn(q.client, item.done)
			}
		}
	}()
}

// drain fails any queued jobs on shutdown so waiting callers never deadlock.
func (q *RequestQueue) drain() {
	q.admit.Lock()
	defer q.admit.Unlock()
	for {
		select {
		case item := <-q.queue:
			item.done <- RequestResult{Err: q.ctx.Err()}
		default:
			return
		}
	}
}

// Shutdown stops the queue and waits for the worker loop to exit.
func (q *RequestQueue) Shutdown() {
	q.cancel()
	q.wg.Wait()
}
