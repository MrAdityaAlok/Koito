package handlers

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gabehf/koito/internal/db"
	"github.com/gabehf/koito/internal/images"
	"github.com/gabehf/koito/internal/logger"
)

const (
	imageWorkers       = 4
	imageQueueCapacity = 100
	maxImageCooldowns  = 1024
)

type imageJob struct {
	ctx context.Context
	key string
	run func(context.Context) error
}

// ImageQueue limits concurrent lazy image lookups and deduplicates queued and running jobs.
type ImageQueue struct {
	ctx       context.Context
	cancel    context.CancelFunc
	jobs      chan imageJob
	wg        sync.WaitGroup
	mu        sync.Mutex
	active    map[string]struct{}
	cooldowns map[string]time.Time
	cooldown  time.Duration
}

func NewImageQueue() *ImageQueue {
	return newImageQueue(imageWorkers, imageQueueCapacity, entityRetryCooldown)
}

func newImageQueue(workers, capacity int, cooldown time.Duration) *ImageQueue {
	ctx, cancel := context.WithCancel(context.Background())
	q := &ImageQueue{
		ctx:       ctx,
		cancel:    cancel,
		jobs:      make(chan imageJob, capacity),
		active:    make(map[string]struct{}),
		cooldowns: make(map[string]time.Time),
		cooldown:  cooldown,
	}
	for range workers {
		q.wg.Add(1)
		go q.work()
	}
	return q
}

func (q *ImageQueue) enqueue(ctx context.Context, kind string, id int32, run func(context.Context) error) {
	q.enqueueKey(ctx, fmt.Sprintf("%s:%d", kind, id), run)
}

func (q *ImageQueue) enqueueKey(ctx context.Context, key string, run func(context.Context) error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx.Err() != nil {
		logger.FromContext(ctx).Warn().Str("entity", key).Msg("Image lookup queue is stopped")
		return
	}
	if _, ok := q.active[key]; ok {
		return
	}
	if until, ok := q.cooldowns[key]; ok {
		if time.Now().Before(until) {
			return
		}
		delete(q.cooldowns, key)
	}
	select {
	case q.jobs <- imageJob{ctx: context.WithoutCancel(ctx), key: key, run: run}:
		q.active[key] = struct{}{}
	default:
		logger.FromContext(ctx).Warn().Str("entity", key).Msg("Image job queue is full; retry requires another request")
	}
}

func (q *ImageQueue) work() {
	defer q.wg.Done()
	for {
		select {
		case <-q.ctx.Done():
			return
		case job := <-q.jobs:
			if q.ctx.Err() != nil {
				return
			}
			ctx, cancel := context.WithCancel(job.ctx)
			stop := context.AfterFunc(q.ctx, cancel)
			err := job.run(ctx)
			stop()
			cancel()

			q.mu.Lock()
			delete(q.active, job.key)
			if err != nil && !errors.Is(err, images.ErrNotFound) && !errors.Is(err, db.ErrNotFound) && q.ctx.Err() == nil {
				now := time.Now()
				if len(q.cooldowns) >= maxImageCooldowns {
					var oldestKey string
					var oldest time.Time
					for key, until := range q.cooldowns {
						if !now.Before(until) {
							delete(q.cooldowns, key)
						} else if oldestKey == "" || until.Before(oldest) {
							oldestKey, oldest = key, until
						}
					}
					if len(q.cooldowns) >= maxImageCooldowns {
						delete(q.cooldowns, oldestKey)
					}
				}
				q.cooldowns[job.key] = now.Add(q.cooldown)
				logger.FromContext(ctx).Warn().Err(err).Str("entity", job.key).Msg("Image job failed; retry requires another request")
			}
			q.mu.Unlock()
		}
	}
}

// Shutdown cancels running lookups and discards queued jobs.
func (q *ImageQueue) Shutdown() {
	q.cancel()
	q.wg.Wait()
}
