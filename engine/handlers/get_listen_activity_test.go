package handlers

import (
	"testing"
	"time"

	"github.com/gabehf/koito/internal/db"
	"github.com/stretchr/testify/require"
)

func TestProcessActivityStepWeek(t *testing.T) {
	now := time.Now().In(time.UTC)
	thisWeek := db.StartOfWeek(now)
	sundayOfThisWeek := thisWeek.AddDate(0, 0, 6)

	t.Run("range 1 returns single Monday-aligned bucket", func(t *testing.T) {
		got := processActivity(
			[]db.ListenActivityItem{
				{Start: thisWeek, Listens: 2},
				{Start: sundayOfThisWeek, Listens: 3},
			},
			db.ListenActivityOpts{Step: db.StepWeek, Range: 1, Timezone: time.UTC},
		)
		require.Len(t, got, 1)
		require.Equal(t, time.Monday, got[0].Start.Weekday())
		require.Equal(t, thisWeek, got[0].Start)
		require.Equal(t, int64(5), got[0].Listens)
	})

	t.Run("range 4 returns four consecutive Monday-aligned buckets", func(t *testing.T) {
		got := processActivity(
			nil,
			db.ListenActivityOpts{Step: db.StepWeek, Range: 4, Timezone: time.UTC},
		)
		require.Len(t, got, 4)
		for i, bucket := range got {
			require.Equal(t, time.Monday, bucket.Start.Weekday())
			require.Equal(t, thisWeek.AddDate(0, 0, -7*(3-i)), bucket.Start)
		}
	})
}
