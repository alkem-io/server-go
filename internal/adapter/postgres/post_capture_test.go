package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestCapturePostLimitsShareRemainingWork(t *testing.T) {
	pages := make([]app.PostPage, 100)
	for i := range pages {
		pages[i].Readable = true
	}
	done := make([]bool, len(pages))
	limits := capturePostLimits(pages, done, 100, 899)
	var total int64
	for _, limit := range limits {
		total += limit
	}
	require.EqualValues(t, 900, total, "the complete frontier shares one budget and one lookahead")
	for _, limit := range limits {
		require.EqualValues(t, 9, limit, "empty parents can finish in one bounded frontier batch")
	}
	require.Equal(t, []int64{1, 1, 1}, capturePostLimits(pages[:3], done[:3], 100, 0), "the SQL lookahead covers all three parents")
}

func TestCapturePostLimitsRefillAndCompletion(t *testing.T) {
	pages := []app.PostPage{
		{Readable: false},
		{Readable: true},
		{Readable: true, Rows: make([]*app.PostDocument, 101)},
		{Readable: true, Rows: make([]*app.PostDocument, 100)},
	}
	done := []bool{false, true, false, false}
	require.Equal(t, []int64{0, 0, 0, 101}, capturePostLimits(pages, done, 100, 500), "hidden rows still refill in batches")
	require.Equal(t, []int64{0, 0, 0, 1}, capturePostLimits(pages, done, 100, 0), "at the exact budget, one key distinguishes overflow from a complete empty tail")
	done[3] = true
	require.Nil(t, capturePostLimits(pages, done, 100, 0))
}
