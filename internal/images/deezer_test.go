package images

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gabehf/koito/queue"
)

func testAlbum(title, artist, cover string) DeezerAlbum {
	return DeezerAlbum{
		Title:   title,
		Artist:  DeezerAlbumArtist{Name: artist},
		CoverXL: cover,
	}
}

// newTestDeezerClient creates a DeezerClient backed by an httptest server that serves
// album search results keyed by the q query parameter and counts total requests.
func newTestDeezerClient(t *testing.T, handler http.HandlerFunc) *DeezerClient {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := &DeezerClient{
		url:          srv.URL,
		userAgent:    "koito-test",
		requestQueue: queue.NewRequestQueue(100, 100),
	}
	t.Cleanup(c.Shutdown)
	return c
}

func newAlbumSearchClient(t *testing.T, results map[string][]DeezerAlbum) (*DeezerClient, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	c := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/search/album" {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(DeezerAlbumResponse{Data: results[r.URL.Query().Get("q")]})
	})
	return c, &requests
}

func TestGetAlbumImages(t *testing.T) {
	other := testAlbum("Pathways", "The Birthday Massacre", "other.jpg")
	right := testAlbum("Pathways", "Meltt", "meltt.jpg")
	emptyCover := testAlbum("Pathways", "Meltt", "")

	tests := []struct {
		name         string
		artists      []string
		album        string
		results      map[string][]DeezerAlbum
		want         string
		wantRequests int32
	}{
		{
			name:         "plain artist and title match",
			artists:      []string{"Meltt"},
			album:        "Pathways",
			results:      map[string][]DeezerAlbum{"Meltt Pathways": {right}},
			want:         "meltt.jpg",
			wantRequests: 1,
		},
		{
			name:         "title-only fallback skips other artists",
			artists:      []string{"Meltt"},
			album:        "Pathways",
			results:      map[string][]DeezerAlbum{"Pathways": {other, testAlbum("Pathways", "Arise Roots", "x.jpg"), right}},
			want:         "meltt.jpg",
			wantRequests: 2,
		},
		{
			name:         "returns error instead of another artist's album",
			artists:      []string{"Meltt"},
			album:        "Pathways",
			results:      map[string][]DeezerAlbum{"Meltt Pathways": {other}, "Pathways": {other}},
			want:         "",
			wantRequests: 2,
		},
		{
			name:         "matches any artist ignoring case",
			artists:      []string{"Someone Else", "meltt"},
			album:        "Pathways",
			results:      map[string][]DeezerAlbum{"meltt Pathways": {testAlbum("PATHWAYS", "Meltt", "meltt.jpg")}},
			want:         "meltt.jpg",
			wantRequests: 2,
		},
		{
			name:         "skips matching album with empty cover_xl",
			artists:      []string{"Meltt"},
			album:        "Pathways",
			results:      map[string][]DeezerAlbum{"Meltt Pathways": {emptyCover, right}},
			want:         "meltt.jpg",
			wantRequests: 1,
		},
		{
			name:         "empty album makes no requests",
			artists:      []string{"Meltt"},
			album:        "   ",
			results:      map[string][]DeezerAlbum{},
			want:         "",
			wantRequests: 0,
		},
		{
			name:         "empty artists make no requests",
			artists:      []string{},
			album:        "Pathways",
			results:      map[string][]DeezerAlbum{},
			want:         "",
			wantRequests: 0,
		},
		{
			name:         "whitespace-only artists make no requests",
			artists:      []string{"", "   "},
			album:        "Pathways",
			results:      map[string][]DeezerAlbum{},
			want:         "",
			wantRequests: 0,
		},
		{
			name:         "deduplicates artists ignoring case",
			artists:      []string{"Meltt", "meltt", "  MELTT  ", ""},
			album:        "Pathways",
			results:      map[string][]DeezerAlbum{},
			want:         "",
			wantRequests: 2, // "Meltt Pathways" + "Pathways"
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, requests := newAlbumSearchClient(t, tt.results)
			got, err := c.GetAlbumImages(context.Background(), tt.artists, tt.album)
			if got != tt.want {
				t.Errorf("GetAlbumImages() = %q, want %q", got, tt.want)
			}
			if (err != nil) != (tt.want == "") {
				t.Errorf("GetAlbumImages() error = %v, want error only when no image", err)
			}
			if gotReq := requests.Load(); gotReq != tt.wantRequests {
				t.Errorf("GetAlbumImages() made %d requests, want %d", gotReq, tt.wantRequests)
			}
		})
	}
}

func TestDeezerQueueNon2xxReturnsError(t *testing.T) {
	c := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	})

	_, err := c.GetAlbumImages(context.Background(), []string{"Meltt"}, "Pathways")
	if err == nil {
		t.Fatal("expected error for non-2xx response, got nil")
	}
	if !strings.Contains(err.Error(), "429") {
		t.Errorf("expected 429 status in error, got %q", err.Error())
	}
}

func TestDeezerAuthHeader(t *testing.T) {
	t.Run("sends Authorization header when configured", func(t *testing.T) {
		var gotAuth string
		c := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			json.NewEncoder(w).Encode(DeezerAlbumResponse{Data: []DeezerAlbum{testAlbum("Pathways", "Meltt", "meltt.jpg")}})
		})
		c.authHeader = "Bearer secret-key"

		_, err := c.GetAlbumImages(context.Background(), []string{"Meltt"}, "Pathways")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotAuth != "Bearer secret-key" {
			t.Errorf("Authorization header = %q, want %q", gotAuth, "Bearer secret-key")
		}
	})

	t.Run("omits Authorization header when unset", func(t *testing.T) {
		var gotAuth string
		c := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			json.NewEncoder(w).Encode(DeezerAlbumResponse{Data: []DeezerAlbum{testAlbum("Pathways", "Meltt", "meltt.jpg")}})
		})

		_, err := c.GetAlbumImages(context.Background(), []string{"Meltt"}, "Pathways")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotAuth != "" {
			t.Errorf("Authorization header = %q, want empty", gotAuth)
		}
	})
}
