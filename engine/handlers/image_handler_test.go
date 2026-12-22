package handlers_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gabehf/koito/engine/handlers"
	"github.com/gabehf/koito/internal/catalog"
	"github.com/gabehf/koito/internal/db"
	"github.com/gabehf/koito/internal/db/sqlite"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubImageStore struct {
	src   string
	err   error
	calls atomic.Int32
}

func (s *stubImageStore) ImageHasAssociation(context.Context, uuid.UUID) (bool, error) {
	return false, nil
}
func (s *stubImageStore) GetImageSource(context.Context, uuid.UUID) (string, error) {
	s.calls.Add(1)
	return s.src, s.err
}
func (s *stubImageStore) GetUserUploadedImageIDs(context.Context) ([]uuid.UUID, error) {
	return nil, nil
}

func TestPlaceholderImageHandler(t *testing.T) {
	r := chi.NewRouter()
	r.Get("/image/placeholder/{filename}", handlers.PlaceholderImageHandler())

	req := httptest.NewRequest(http.MethodGet, "/image/placeholder/128x128.webp", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "image/svg+xml", rec.Header().Get("Content-Type"))
	assert.Equal(t, "public, max-age=86400", rec.Header().Get("Cache-Control"))
	assert.Contains(t, rec.Body.String(), "<svg")
}

func TestImageHandlerNilAndNotFoundServePlaceholder(t *testing.T) {
	store := &stubImageStore{err: db.ErrNotFound}
	jobs := handlers.NewImageQueue()
	defer jobs.Shutdown()
	r := chi.NewRouter()
	r.Get("/image/{image_id}/{filename}", handlers.ImageHandler(store, jobs))

	for _, tc := range []struct {
		name      string
		url       string
		wantCalls int32
	}{
		{"nil UUID skips DB lookup", "/image/00000000-0000-0000-0000-000000000000/64x64.webp", 0},
		{"ErrNotFound serves SVG cleanly", "/image/" + uuid.NewString() + "/64x64.webp", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.calls.Store(0)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.url, nil))

			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, "image/svg+xml", rec.Header().Get("Content-Type"))
			assert.Equal(t, "public, max-age=86400", rec.Header().Get("Cache-Control"))
			assert.Contains(t, rec.Body.String(), "<svg")
			assert.Equal(t, tc.wantCalls, store.calls.Load())
		})
	}
}

func TestImageHandlerConcurrentFailuresAllReceiveSVG(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	}))
	defer srv.Close()

	store := &stubImageStore{src: srv.URL + "/missing.jpg"}
	jobs := handlers.NewImageQueue()
	defer jobs.Shutdown()
	r := chi.NewRouter()
	r.Get("/image/{image_id}/{filename}", handlers.ImageHandler(store, jobs))

	imgID := uuid.NewString()
	const n = 8
	var wg sync.WaitGroup
	wg.Add(n)
	for range n {
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/image/"+imgID+"/128x128.webp", nil))
			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, "image/svg+xml", rec.Header().Get("Content-Type"))
			assert.True(t, strings.Contains(rec.Body.String(), "<svg"), "expected SVG body, got empty/invalid response")
		}()
	}
	wg.Wait()
}

func TestEntityImageHandlerUnavailableAndNoProviders(t *testing.T) {
	store, err := sqlite.NewInMemory()
	require.NoError(t, err)
	defer store.Close(context.Background())

	// Artist marked 'NA' should serve placeholder with public cache header.
	naArtist, err := store.SaveArtist(context.Background(), db.SaveArtistOpts{
		Name:     "Unavailable Artist",
		ImageSrc: catalog.ImageSourceUnavailable,
	})
	require.NoError(t, err)
	assert.Contains(t, naArtist.Image.Small, "/image/placeholder/")

	// Artist with NULL/NULL should stay pending when no providers are enabled.
	pendingArtist, err := store.SaveArtist(context.Background(), db.SaveArtistOpts{
		Name: "Pending Artist",
	})
	require.NoError(t, err)
	assert.Contains(t, pendingArtist.Image.Small, "/image/artist/")

	r := chi.NewRouter()
	jobs := handlers.NewImageQueue()
	defer jobs.Shutdown()
	r.Get("/image/artist/{id}/{filename}", handlers.ArtistImageHandler(store, jobs))

	// Unavailable artist -> cacheable SVG.
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/image/artist/"+strconv.Itoa(int(naArtist.ID))+"/128x128.webp", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "public, max-age=86400", rec.Header().Get("Cache-Control"))
	assert.Contains(t, rec.Body.String(), "<svg")

	// Pending artist with no providers -> ErrNoProviders -> stays NULL/NULL with no-store.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/image/artist/"+strconv.Itoa(int(pendingArtist.ID))+"/128x128.webp", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Contains(t, rec.Body.String(), "<svg")

	reloaded, err := store.GetArtist(context.Background(), db.GetArtistOpts{ID: pendingArtist.ID})
	require.NoError(t, err)
	assert.Contains(t, reloaded.Image.Small, "/image/artist/", "no-providers lookup must not mark artist NA")
}

func TestParseImageIDFromURLNonUUID(t *testing.T) {
	assert.Nil(t, catalog.ParseImageIDFromURL("/image/placeholder/128x128.webp"))
	assert.Nil(t, catalog.ParseImageIDFromURL("/image/artist/42/128x128.webp"))
	assert.Nil(t, catalog.ParseImageIDFromURL("/image/album/42/128x128.webp"))
	assert.Nil(t, catalog.ParseImageIDFromURL("/image/00000000-0000-0000-0000-000000000000/128x128.webp"))
	id := uuid.New()
	got := catalog.ParseImageIDFromURL("/image/" + id.String() + "/128x128.webp")
	require.NotNil(t, got)
	assert.Equal(t, id, *got)
}
