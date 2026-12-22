package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gabehf/koito/internal/images"
	"github.com/gabehf/koito/internal/models"
	"github.com/gabehf/koito/queue"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestImageQueueDeduplicatesAndBoundsWork(t *testing.T) {
	q := newImageQueue(1, 1, time.Minute)
	defer q.Shutdown()
	started := make(chan struct{})
	release := make(chan struct{})
	secondDone := make(chan struct{})
	thirdDone := make(chan struct{})
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	q.enqueue(ctx, "album", 1, func(ctx context.Context) error {
		calls.Add(1)
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return ctx.Err()
	})
	<-started
	cancel()
	q.enqueue(ctx, "album", 1, func(context.Context) error {
		calls.Add(1)
		return nil
	})
	q.enqueue(ctx, "album", 2, func(context.Context) error {
		calls.Add(1)
		close(secondDone)
		return nil
	})
	q.enqueue(ctx, "album", 3, func(context.Context) error {
		calls.Add(1)
		return nil
	})
	q.mu.Lock()
	active := len(q.active)
	_, admitted := q.active["album:3"]
	q.mu.Unlock()
	require.Equal(t, 2, active)
	require.False(t, admitted)
	close(release)
	select {
	case <-secondDone:
	case <-time.After(2 * time.Second):
		t.Fatal("queued job did not run")
	}
	q.enqueue(context.Background(), "album", 3, func(context.Context) error {
		calls.Add(1)
		close(thirdDone)
		return nil
	})
	select {
	case <-thirdDone:
	case <-time.After(2 * time.Second):
		t.Fatal("rejected job was not retried")
	}
	q.Shutdown()
	require.EqualValues(t, 3, calls.Load())
}

func TestImageQueueBurstUsesSharedProviderLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newImageQueue(4, 100, time.Minute)
		provider := queue.NewRequestQueue(2, 2)
		defer provider.Shutdown()
		defer q.Shutdown()
		var requests, completed atomic.Int32
		for i := range 50 {
			q.enqueue(context.Background(), "album", int32(i+1), func(ctx context.Context) error {
				for range 2 {
					result := <-provider.Enqueue(ctx, func(_ *http.Client, done chan<- queue.RequestResult) {
						requests.Add(1)
						done <- queue.RequestResult{}
					})
					if result.Err != nil {
						return result.Err
					}
				}
				completed.Add(1)
				return nil
			})
		}
		synctest.Wait()
		require.EqualValues(t, 2, requests.Load())
		time.Sleep(10 * time.Second)
		synctest.Wait()
		require.EqualValues(t, 22, requests.Load())
		time.Sleep(39 * time.Second)
		synctest.Wait()
		require.EqualValues(t, 100, requests.Load())
		require.EqualValues(t, 50, completed.Load())
	})
}

func TestImageQueueCooldownAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newImageQueue(1, 1, time.Minute)
		var calls atomic.Int32
		fail := func(context.Context) error {
			calls.Add(1)
			return errors.New("temporary failure")
		}
		q.enqueue(context.Background(), "album", 1, fail)
		synctest.Wait()
		q.enqueue(context.Background(), "album", 1, fail)
		synctest.Wait()
		require.EqualValues(t, 1, calls.Load())
		time.Sleep(time.Minute)
		q.enqueue(context.Background(), "album", 1, fail)
		synctest.Wait()
		require.EqualValues(t, 2, calls.Load())

		started := make(chan struct{})
		stopped := make(chan struct{})
		q.enqueue(context.Background(), "artist", 1, func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			close(stopped)
			return ctx.Err()
		})
		<-started
		q.Shutdown()
		<-stopped
	})
}

func TestEntityImageHandlerReturnsBeforeLookupFinishes(t *testing.T) {
	q := newImageQueue(1, 1, time.Minute)
	defer q.Shutdown()
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	finished := make(chan struct{})
	var unavailable atomic.Bool
	handler := entityImageHandler("album", q, func(context.Context, int32) (models.ImageList, error) {
		if unavailable.Load() {
			return models.ImageList{Small: "/image/placeholder/128x128.webp"}, nil
		}
		return models.ImageList{Small: "/image/album/1/128x128.webp"}, nil
	}, func(ctx context.Context, _ int32) (uuid.UUID, string, error) {
		defer close(finished)
		started <- ctx
		select {
		case <-release:
		case <-ctx.Done():
			return uuid.Nil, "", ctx.Err()
		}
		unavailable.Store(true)
		return uuid.Nil, "", images.ErrNotFound
	}, nil)
	router := chi.NewRouter()
	router.Get("/image/album/{id}/{filename}", handler)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	request := httptest.NewRequest(http.MethodGet, "/image/album/1/128x128.webp", nil).WithContext(ctx)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	lookupCtx := <-started
	cancel()
	require.NoError(t, lookupCtx.Err())
	_, hasDeadline := lookupCtx.Deadline()
	require.False(t, hasDeadline)
	close(release)
	<-finished
	q.Shutdown()

	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/image/album/1/128x128.webp", nil))
	require.Equal(t, "public, max-age=86400", response.Header().Get("Cache-Control"))
}
