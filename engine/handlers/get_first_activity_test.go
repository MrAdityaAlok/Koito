package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gabehf/koito/internal/db"
	"github.com/stretchr/testify/require"
)

type stubFirstListenStore struct {
	db.ListenStore
	unix int64
	err  error
}

func (s stubFirstListenStore) GetFirstListenUnix(ctx context.Context) (int64, error) {
	return s.unix, s.err
}

func TestFirstActivityHandler(t *testing.T) {
	t.Run("returns 200 with null time when no listens exist", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/apis/web/v1/first-activity", nil)
		rec := httptest.NewRecorder()

		FirstActivityHandler(stubFirstListenStore{err: db.ErrNotFound})(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		_, hasTime := body["time"]
		require.True(t, hasTime)
		require.Nil(t, body["time"])
	})

	t.Run("returns single 500 JSON error on db failure", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/apis/web/v1/first-activity", nil)
		rec := httptest.NewRecorder()

		FirstActivityHandler(stubFirstListenStore{err: errors.New("boom")})(rec, req)

		require.Equal(t, http.StatusInternalServerError, rec.Code)
		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Equal(t, "failed to get first listen activity", body["error"])
		_, hasTime := body["time"]
		require.False(t, hasTime)
	})

	t.Run("returns 200 with UTC time when listen exists", func(t *testing.T) {
		const ts int64 = 1700000000
		req := httptest.NewRequest(http.MethodGet, "/apis/web/v1/first-activity", nil)
		rec := httptest.NewRecorder()

		FirstActivityHandler(stubFirstListenStore{unix: ts})(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var body struct {
			Time *time.Time `json:"time"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.NotNil(t, body.Time)
		require.Equal(t, time.Unix(ts, 0).UTC(), *body.Time)
	})
}
