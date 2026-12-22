package engine_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/gabehf/koito/internal/db"
	"github.com/gabehf/koito/internal/models"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRefreshRoutesAuthentication(t *testing.T) {
	ctx := context.Background()
	user, err := store.SaveUser(ctx, db.SaveUserOpts{Username: "refresh-test", Password: "password123", Role: models.UserRoleUser})
	require.NoError(t, err)
	session, err := store.SaveSession(ctx, user.ID, time.Now().Add(time.Hour), false)
	require.NoError(t, err)
	key, err := store.SaveApiKey(ctx, db.SaveApiKeyOpts{UserID: user.ID, Key: uuid.NewString()})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, store.DeleteSession(ctx, session.ID))
		require.NoError(t, store.DeleteApiKey(ctx, key.ID))
		require.NoError(t, store.Exec("DELETE FROM users WHERE id = ?", user.ID))
	})

	for _, path := range []string{"/apis/web/v1/artist/2147483647/image/refresh", "/apis/web/v1/album/2147483647/image/refresh"} {
		for _, tc := range []struct {
			name   string
			auth   string
			status int
		}{
			{"anonymous", "", http.StatusUnauthorized},
			{"session", "session", http.StatusNotFound},
			{"api key", "key", http.StatusNotFound},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				req, err := http.NewRequest(http.MethodPost, host()+path, nil)
				require.NoError(t, err)
				switch tc.auth {
				case "session":
					req.AddCookie(&http.Cookie{Name: "koito_session", Value: session.ID.String()})
				case "key":
					req.Header.Set("Authorization", "Token "+key.Key)
				}
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				defer resp.Body.Close()
				require.Equal(t, tc.status, resp.StatusCode)
			})
		}
	}
}
