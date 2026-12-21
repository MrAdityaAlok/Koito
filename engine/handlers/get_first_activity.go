package handlers

import (
	"errors"
	"net/http"
	"time"

	"github.com/gabehf/koito/internal/db"
	"github.com/gabehf/koito/internal/logger"
	"github.com/gabehf/koito/internal/utils"
)

func FirstActivityHandler(store db.ListenStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		l := logger.FromContext(ctx)

		unix, err := store.GetFirstListenUnix(ctx)
		if errors.Is(err, db.ErrNotFound) {
			utils.WriteJSON(w, http.StatusOK, struct {
				Time *time.Time `json:"time"`
			}{
				Time: nil,
			})
			return
		}
		if err != nil {
			l.Debug().Err(err).Msg("Failed to get first listen unix")
			utils.WriteError(w, "failed to get first listen activity", http.StatusInternalServerError)
			return
		}

		t := time.Unix(unix, 0).UTC()
		utils.WriteJSON(w, http.StatusOK, struct {
			Time *time.Time `json:"time"`
		}{
			Time: &t,
		})
	}
}
