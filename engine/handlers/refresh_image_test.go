package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gabehf/koito/internal/catalog"
	"github.com/gabehf/koito/internal/db"
	"github.com/gabehf/koito/internal/db/sqlite"
	"github.com/gabehf/koito/internal/images"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRefreshImageResponse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"success", nil, http.StatusNoContent},
		{"not found", images.ErrNotFound, http.StatusNotFound},
		{"conflict", catalog.ErrImageLookupConflict, http.StatusConflict},
		{"provider failure", errors.New("provider failed"), http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := chi.NewRouter()
			router.Post("/album/{id}/image/refresh", refreshImageHandler(func(_ context.Context, id int32) error {
				require.EqualValues(t, 1, id)
				return tc.err
			}))
			request := httptest.NewRequest(http.MethodPost, "/album/1/image/refresh", nil)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.Equal(t, tc.status, response.Code)
		})
	}
}

func TestRefreshArtworkWithDeezer(t *testing.T) {
	if os.Getenv("KOITO_TEST_REFRESH_CHILD") == "1" {
		testRefreshArtworkWithDeezer(t)
		return
	}
	cover, err := os.ReadFile("../../test_assets/yuu.jpg")
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Query().Get("q"), "Provider error") {
			http.Error(w, "provider unavailable", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/search/artist":
			require.NoError(t, json.NewEncoder(w).Encode(images.DeezerArtistResponse{
				Data: []images.DeezerArtist{{Name: "Artist", PictureXL: "http://" + r.Host + "/cover"}},
			}))
		case "/search/album":
			require.NoError(t, json.NewEncoder(w).Encode(images.DeezerAlbumResponse{
				Data: []images.DeezerAlbum{{Title: "Album", Artist: images.DeezerAlbumArtist{Name: "Artist"}, CoverXL: "http://" + r.Host + "/cover"}},
			}))
		case "/cover":
			w.Header().Set("Content-Type", "image/jpeg")
			_, err := w.Write(cover)
			require.NoError(t, err)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRefreshArtworkWithDeezer$", "-test.v")
	cmd.Env = append(os.Environ(), "KOITO_TEST_DEEZER_URL="+server.URL, "KOITO_TEST_REFRESH_CHILD=1")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
}

func testRefreshArtworkWithDeezer(t *testing.T) {
	ctx := context.Background()
	images.Initialize(images.ImageSourceOpts{EnableDeezer: true})
	defer images.Shutdown()
	for _, tc := range []struct {
		name   string
		image  uuid.UUID
		source string
		status int
	}{
		{"pending", uuid.Nil, "", http.StatusNoContent},
		{"unavailable", uuid.Nil, catalog.ImageSourceUnavailable, http.StatusNoContent},
		{"resolved", uuid.New(), "https://example.com/old.jpg", http.StatusNoContent},
		{"uploaded", uuid.New(), catalog.ImageSourceUserUpload, http.StatusNoContent},
		{"miss", uuid.New(), catalog.ImageSourceUserUpload, http.StatusNotFound},
		{"provider error", uuid.New(), catalog.ImageSourceUserUpload, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := sqlite.NewInMemory()
			require.NoError(t, err)
			defer store.Close(ctx)
			artistName, albumName := "Artist", "Album"
			if tc.status == http.StatusNotFound {
				artistName, albumName = "Missing artist", "Missing album"
			} else if tc.status == http.StatusBadGateway {
				artistName, albumName = "Provider error artist", "Provider error album"
			}
			artist, err := store.SaveArtist(ctx, db.SaveArtistOpts{Name: artistName, Image: tc.image, ImageSrc: tc.source})
			require.NoError(t, err)
			album, err := store.SaveAlbum(ctx, db.SaveAlbumOpts{Title: albumName, ArtistIDs: []int32{artist.ID}, Image: tc.image, ImageSrc: tc.source})
			require.NoError(t, err)
			router := chi.NewRouter()
			router.Post("/artist/{id}/image/refresh", RefreshArtistImageHandler(store))
			router.Post("/album/{id}/image/refresh", RefreshAlbumImageHandler(store))
			for _, entity := range []struct {
				kind string
				id   int32
				get  func(context.Context, int32) (*db.ImageState, error)
			}{
				{"artist", artist.ID, store.GetArtistImageState},
				{"album", album.ID, store.GetAlbumImageState},
			} {
				request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/%s/%d/image/refresh", entity.kind, entity.id), nil)
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				state, err := entity.get(ctx, entity.id)
				require.NoError(t, err)
				require.Equal(t, tc.status, response.Code, response.Body.String())
				if tc.status != http.StatusNoContent {
					require.Equal(t, tc.image, *state.Image)
					require.Equal(t, tc.source, state.Source)
				} else {
					require.NotNil(t, state.Image)
					require.NotEqual(t, tc.image, *state.Image)
					require.True(t, strings.HasSuffix(state.Source, "/cover"))
				}
			}
		})
	}
}
