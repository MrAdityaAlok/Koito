package queue

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestRequestQueueShutdownUnblocksCaller(t *testing.T) {
	q := NewRequestQueue(1, 1)
	ctx := context.Background()

	// Saturate limiter with an instant job.
	<-q.Enqueue(ctx, func(_ *http.Client, done chan<- RequestResult) {
		done <- RequestResult{}
	})

	// Enqueue a second job that will wait on the limiter, then shut down immediately.
	ch := q.Enqueue(ctx, func(_ *http.Client, done chan<- RequestResult) {
		done <- RequestResult{Body: []byte("should-not-run")}
	})

	q.Shutdown()

	select {
	case res := <-ch:
		if res.Err == nil {
			t.Fatal("expected cancellation error on shutdown, got nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("caller deadlocked waiting on shutdown queue")
	}
}

func TestRequestQueueCallerCancellationSkipsJob(t *testing.T) {
	q := NewRequestQueue(100, 100)
	defer q.Shutdown()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	ran := false
	ch := q.Enqueue(ctx, func(_ *http.Client, done chan<- RequestResult) {
		ran = true
		done <- RequestResult{}
	})

	res := <-ch
	if res.Err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", res.Err)
	}
	if ran {
		t.Fatal("cancelled job should not have executed")
	}
}
