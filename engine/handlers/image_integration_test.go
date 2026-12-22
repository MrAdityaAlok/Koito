package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gabehf/koito/imagecache"
	"github.com/gabehf/koito/internal/catalog"
	"github.com/gabehf/koito/internal/db"
	"github.com/gabehf/koito/internal/db/sqlite"
	"github.com/gabehf/koito/internal/images"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestLazyArtworkWithDeezer(t *testing.T) {
	if scenario := os.Getenv("KOITO_TEST_DEEZER_CHILD"); scenario != "" {
		testLazyArtworkWithDeezer(t, scenario)
		return
	}
	for _, scenario := range []string{"fetch", "upload", "metadata-miss", "metadata-image"} {
		t.Run(scenario, func(t *testing.T) {
			runLazyArtworkWithDeezer(t, scenario)
		})
	}
}

func runLazyArtworkWithDeezer(t *testing.T, scenario string) {
	t.Helper()
	cover, err := os.ReadFile("../../test_assets/yuu.jpg")
	require.NoError(t, err)
	release := make(chan struct{})
	started := make(chan struct{})
	var startOnce sync.Once
	var releaseOnce sync.Once
	var searches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/album":
			searches.Add(1)
			startOnce.Do(func() { close(started) })
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			result := images.DeezerAlbumResponse{}
			if scenario != "metadata-miss" {
				result.Data = []images.DeezerAlbum{{
					Title: "Album", Artist: images.DeezerAlbumArtist{Name: "Artist"}, CoverXL: "http://" + r.Host + "/cover",
				}}
			}
			err := json.NewEncoder(w).Encode(result)
			if err != nil {
				t.Error(err)
			}
		case "/cover":
			w.Header().Set("Content-Type", "image/jpeg")
			if _, err := w.Write(cover); err != nil {
				t.Error(err)
			}
		case "/release":
			releaseOnce.Do(func() { close(release) })
		case "/started":
			select {
			case <-started:
			case <-r.Context().Done():
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer func() {
		releaseOnce.Do(func() { close(release) })
		server.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLazyArtworkWithDeezer$", "-test.v")
	cmd.Env = append(os.Environ(), "KOITO_TEST_DEEZER_URL="+server.URL, "KOITO_TEST_DEEZER_CHILD="+scenario)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	if scenario != "metadata-miss" {
		require.EqualValues(t, 1, searches.Load(), "duplicate requests should share one lookup")
	}
}

func testLazyArtworkWithDeezer(t *testing.T, scenario string) {
	ctx := context.Background()
	store, err := sqlite.NewInMemory()
	require.NoError(t, err)
	defer store.Close(ctx)
	images.Initialize(images.ImageSourceOpts{EnableDeezer: true})
	defer images.Shutdown()
	jobs := NewImageQueue()
	defer jobs.Shutdown()

	artist, err := store.SaveArtist(ctx, db.SaveArtistOpts{Name: "Artist"})
	require.NoError(t, err)
	album, err := store.SaveAlbum(ctx, db.SaveAlbumOpts{Title: "Album", ArtistIDs: []int32{artist.ID}})
	require.NoError(t, err)
	router := chi.NewRouter()
	router.Get("/image/album/{id}/{filename}", AlbumImageHandler(store, jobs))
	path := album.Image.Small
	for range 2 {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, "image/svg+xml", rec.Header().Get("Content-Type"))
		require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(os.Getenv("KOITO_TEST_DEEZER_URL") + "/started")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	var uploadID uuid.UUID
	if scenario == "upload" {
		uploadID = uuid.New()
		file, err := os.Open("../../test_assets/yuu.jpg")
		require.NoError(t, err)
		require.NoError(t, imagecache.SaveImage(uploadID, file))
		require.NoError(t, file.Close())
		require.NoError(t, store.UpdateAlbum(ctx, db.UpdateAlbumOpts{
			ID: album.ID, Image: uploadID, ImageSrc: catalog.ImageSourceUserUpload,
		}))
	} else if scenario == "metadata-miss" || scenario == "metadata-image" {
		require.NoError(t, store.SaveAlbumAliases(ctx, album.ID, []string{"New album title"}, "Manual"))
	}
	resp, err = client.Post(os.Getenv("KOITO_TEST_DEEZER_URL")+"/release", "text/plain", nil)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Eventually(t, func() bool {
		jobs.mu.Lock()
		_, active := jobs.active[fmt.Sprintf("album:%d", album.ID)]
		jobs.mu.Unlock()
		if active {
			return false
		}
		current, err := store.GetAlbum(ctx, db.GetAlbumOpts{ID: album.ID})
		if err != nil {
			return false
		}
		if scenario == "metadata-miss" || scenario == "metadata-image" {
			return current.Image.Small == path
		}
		return catalog.ParseImageIDFromURL(current.Image.Small) != nil
	}, 5*time.Second, 10*time.Millisecond)
	if scenario == "metadata-miss" || scenario == "metadata-image" {
		return
	}
	if scenario == "upload" {
		current, err := store.GetAlbum(ctx, db.GetAlbumOpts{ID: album.ID})
		require.NoError(t, err)
		require.Equal(t, uploadID, *catalog.ParseImageIDFromURL(current.Image.Small))
	}

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "image/webp", rec.Header().Get("Content-Type"))
	require.NotEmpty(t, rec.Body.Bytes())
}

func TestMissingArtworkRecovery(t *testing.T) {
	cover, err := os.ReadFile("../../test_assets/yuu.jpg")
	require.NoError(t, err)
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(cover)
	}))
	defer server.Close()
	defer releaseOnce.Do(func() { close(release) })

	ctx := context.Background()
	store, err := sqlite.NewInMemory()
	require.NoError(t, err)
	defer store.Close(ctx)
	jobs := newImageQueue(1, 10, time.Minute)
	defer func() {
		releaseOnce.Do(func() { close(release) })
		jobs.Shutdown()
	}()
	artist, err := store.SaveArtist(ctx, db.SaveArtistOpts{Name: "Artist"})
	require.NoError(t, err)
	imgID := uuid.New()
	album, err := store.SaveAlbum(ctx, db.SaveAlbumOpts{
		Title: "Album", ArtistIDs: []int32{artist.ID}, Image: imgID, ImageSrc: server.URL,
	})
	require.NoError(t, err)
	router := chi.NewRouter()
	router.Get("/image/{image_id}/{filename}", ImageHandler(store, jobs))
	router.Get("/image/album/{id}/{filename}", AlbumImageHandler(store, jobs))
	paths := []string{
		"/image/" + imgID.String() + "/128x128.webp",
		fmt.Sprintf("/image/album/%d/128x128.webp", album.ID),
	}

	for _, path := range paths {
		response := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			response <- rec
		}()
		select {
		case rec := <-response:
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, "image/svg+xml", rec.Header().Get("Content-Type"))
			require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		case <-time.After(2 * time.Second):
			t.Fatal("image request blocked on recovery")
		}
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("recovery did not start")
	}
	require.EqualValues(t, 1, requests.Load())
	releaseOnce.Do(func() { close(release) })
	require.Eventually(t, func() bool {
		jobs.mu.Lock()
		defer jobs.mu.Unlock()
		_, active := jobs.active["image:"+imgID.String()]
		return !active
	}, 5*time.Second, 10*time.Millisecond)

	for _, path := range paths {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "image/webp", rec.Header().Get("Content-Type"))
		require.NotEmpty(t, rec.Body.Bytes())
	}
	require.EqualValues(t, 1, requests.Load())
}

func TestMissingArtworkRecoveryRetriesAfterFailure(t *testing.T) {
	cover, err := os.ReadFile("../../test_assets/yuu.jpg")
	require.NoError(t, err)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(cover)
	}))
	defer server.Close()

	ctx := context.Background()
	store, err := sqlite.NewInMemory()
	require.NoError(t, err)
	defer store.Close(ctx)
	jobs := newImageQueue(1, 10, time.Hour)
	defer jobs.Shutdown()
	imgID := uuid.New()
	_, err = store.SaveArtist(ctx, db.SaveArtistOpts{Name: "Artist", Image: imgID, ImageSrc: server.URL})
	require.NoError(t, err)
	router := chi.NewRouter()
	router.Get("/image/{image_id}/{filename}", ImageHandler(store, jobs))
	path := "/image/" + imgID.String() + "/128x128.webp"
	request := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	require.Equal(t, "no-store", request().Header().Get("Cache-Control"))
	key := "image:" + imgID.String()
	require.Eventually(t, func() bool {
		jobs.mu.Lock()
		defer jobs.mu.Unlock()
		_, failed := jobs.cooldowns[key]
		return failed
	}, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, "no-store", request().Header().Get("Cache-Control"))
	require.EqualValues(t, 1, requests.Load())
	jobs.mu.Lock()
	jobs.cooldowns[key] = time.Now().Add(-time.Second)
	jobs.mu.Unlock()
	require.Equal(t, "no-store", request().Header().Get("Cache-Control"))
	require.Eventually(t, func() bool {
		return request().Header().Get("Content-Type") == "image/webp"
	}, 5*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 2, requests.Load())
}

func TestMissingUploadedArtworkCannotBeRecovered(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.NewInMemory()
	require.NoError(t, err)
	defer store.Close(ctx)
	jobs := newImageQueue(1, 10, time.Minute)
	defer jobs.Shutdown()
	imgID := uuid.New()
	artist, err := store.SaveArtist(ctx, db.SaveArtistOpts{
		Name: "Artist", Image: imgID, ImageSrc: catalog.ImageSourceUserUpload,
	})
	require.NoError(t, err)
	router := chi.NewRouter()
	router.Get("/image/{image_id}/{filename}", ImageHandler(store, jobs))
	router.Get("/image/artist/{id}/{filename}", ArtistImageHandler(store, jobs))
	for _, path := range []string{
		"/image/" + imgID.String() + "/128x128.webp",
		fmt.Sprintf("/image/artist/%d/128x128.webp", artist.ID),
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "image/svg+xml", rec.Header().Get("Content-Type"))
		require.Equal(t, cacheControlPlaceholder, rec.Header().Get("Cache-Control"))
	}
	jobs.mu.Lock()
	defer jobs.mu.Unlock()
	require.Empty(t, jobs.active)
}
