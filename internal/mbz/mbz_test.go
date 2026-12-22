package mbz

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gabehf/koito/queue"
	"github.com/google/uuid"
)

func TestMusicBrainzRequestHonorsCancellation(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(canceled)
	}))
	defer server.Close()
	client := &MusicBrainzClient{url: server.URL, requestQueue: queue.NewRequestQueue(1, 1)}
	defer client.Shutdown()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := client.GetRelease(ctx, uuid.New())
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not start")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context cancellation, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("caller did not unblock")
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP request was not canceled")
	}
}
