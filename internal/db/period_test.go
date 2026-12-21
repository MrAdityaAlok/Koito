package db_test

import (
	"testing"
	"time"

	"github.com/gabehf/koito/internal/db"
	"github.com/stretchr/testify/require"
)

func TestListenActivityOptsToTimes(t *testing.T) {
	now := time.Now().In(time.UTC)
	startOfThisWeek := db.StartOfWeek(now)
	endOfThisWeek := startOfThisWeek.AddDate(0, 0, 7).Add(-time.Nanosecond)

	t.Run("StepWeek range 1 covers current ISO week", func(t *testing.T) {
		start, end := db.ListenActivityOptsToTimes(db.ListenActivityOpts{
			Step:     db.StepWeek,
			Range:    1,
			Timezone: time.UTC,
		})
		require.Equal(t, time.Monday, start.Weekday())
		require.Equal(t, startOfThisWeek, start)
		require.Equal(t, endOfThisWeek, end)
		require.True(t, start.Before(end))
	})

	t.Run("StepWeek range 4 covers 4 ISO weeks", func(t *testing.T) {
		start, end := db.ListenActivityOptsToTimes(db.ListenActivityOpts{
			Step:     db.StepWeek,
			Range:    4,
			Timezone: time.UTC,
		})
		require.Equal(t, time.Monday, start.Weekday())
		require.Equal(t, startOfThisWeek.AddDate(0, 0, -21), start)
		require.Equal(t, endOfThisWeek, end)
	})
}

func eod(t time.Time) time.Time {
	year, month, day := t.Date()
	loc := t.Location()
	return time.Date(year, month, day, 23, 59, 59, 0, loc)
}

func TestPeriodUnset(t *testing.T) {
	var p db.Period
	require.True(t, p.IsZero())
}

func bod(t time.Time) time.Time {
	year, month, day := t.Date()
	loc := t.Location()
	return time.Date(year, month, day, 0, 0, 0, 0, loc)
}
