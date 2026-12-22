package handlers

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gabehf/koito/internal/catalog"
	"github.com/gabehf/koito/internal/db"
	"github.com/gabehf/koito/internal/images"
	"github.com/gabehf/koito/internal/logger"
	"github.com/gabehf/koito/internal/utils"
)

func RefreshArtistImageHandler(store db.ArtistStore) http.HandlerFunc {
	return refreshImageHandler(func(ctx context.Context, id int32) error {
		return catalog.RefreshArtistImage(ctx, store, id)
	})
}

func RefreshAlbumImageHandler(store db.AlbumStore) http.HandlerFunc {
	return refreshImageHandler(func(ctx context.Context, id int32) error {
		return catalog.RefreshAlbumImage(ctx, store, id)
	})
}

func refreshImageHandler(refresh func(context.Context, int32) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := utils.ParseIDParam(r, "id")
		if err != nil || id <= 0 {
			utils.WriteError(w, "invalid id", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		err = refresh(ctx, id)
		if err != nil {
			logger.FromContext(r.Context()).Warn().Err(err).Int32("id", id).Msg("Image refresh failed")
			switch {
			case errors.Is(err, db.ErrNotFound):
				utils.WriteError(w, "item not found", http.StatusNotFound)
			case errors.Is(err, catalog.ErrImageLookupConflict):
				utils.WriteError(w, "image or metadata changed during refresh; try again", http.StatusConflict)
			case errors.Is(err, images.ErrNotFound):
				utils.WriteError(w, "no image found", http.StatusNotFound)
			case errors.Is(err, images.ErrNoProviders):
				utils.WriteError(w, "no image providers enabled", http.StatusServiceUnavailable)
			case errors.Is(err, context.DeadlineExceeded):
				utils.WriteError(w, "image refresh timed out", http.StatusGatewayTimeout)
			default:
				utils.WriteError(w, "image refresh failed", http.StatusBadGateway)
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
