package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// ReadCapturePosts returns up to first+1 readable posts per parent, without a total.
// Hidden rows consume the shared capture budget. One extra key proves overflow.
// Capture order is by key and has no public cursor.
func (s *Store) ReadCapturePosts(ctx context.Context, parents []uuid.UUID, first int, remaining *int) ([]app.PostPage, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.PostPage, error) {
		requests := make([]app.PostReadRequest, len(parents))
		for i, parent := range parents {
			requests[i] = app.PostReadRequest{Key: parent.String(), PostFilter: app.PostFilter{Parent: &parent, Order: "MANUAL"},
				First: first, Fields: app.PostReadFields{ParentOnly: true, Selected: []string{"status"}}}
		}
		pages, err := s.ReadPosts(ctx, app.VerdictActor(ctx), requests)
		if err != nil {
			return nil, err
		}
		after := make([]uuid.UUID, len(parents))
		done := make([]bool, len(parents))
		for {
			limits := capturePostLimits(pages, done, first, *remaining)
			if limits == nil {
				return pages, nil
			}
			params := sqlc.ReadPostCaptureKeysParams{
				Parents: parents, AfterIds: after, Limits: limits, MaxKeys: int64(*remaining + 1),
			}
			keys, err := bound.q.ReadPostCaptureKeys(ctx, params)
			if err != nil {
				return nil, mapErr(err)
			}
			if len(keys) > *remaining {
				return nil, app.ErrVCIngestionLimit
			}
			*remaining -= len(keys)
			if err := s.capturePostBatch(ctx, keys, pages, after); err != nil {
				return nil, err
			}
			counts := make([]int64, len(parents))
			for _, key := range keys {
				counts[key.Position-1]++
			}
			for i, count := range counts {
				if len(pages[i].Rows) > first+1 {
					pages[i].Rows = pages[i].Rows[:first+1]
				}
				if count < params.Limits[i] {
					// No more candidate keys, even when the readable page is short.
					done[i] = true
				}
			}
		}
	})
}

func (s *Store) capturePostBatch(ctx context.Context, keys []sqlc.ReadPostCaptureKeysRow, pages []app.PostPage, after []uuid.UUID) error {
	requests := make([]app.PostReadRequest, len(keys))
	for i, key := range keys {
		parent := pages[key.Position-1].Parent
		requests[i] = app.PostReadRequest{Key: key.ID.String(), PostFilter: app.PostFilter{ID: &key.ID, Parent: parent, Order: "MANUAL"},
			First: 1, Fields: app.PostReadFields{Selected: []string{"status"}}}
		after[key.Position-1] = key.ID
	}
	read, err := s.ReadPosts(ctx, app.VerdictActor(ctx), requests)
	if err != nil {
		return err
	}
	for i, page := range read {
		position := keys[i].Position - 1
		pages[position].Rows = append(pages[position].Rows, page.Rows...)
	}
	return nil
}

// Share the budget across parents, probing each eligible parent at least once.
// SQL caps the whole batch at remaining+1 keys. Even at zero, a frontier
// with hundreds of empty parents can be checked in a single round trip.
func capturePostLimits(pages []app.PostPage, done []bool, first, remaining int) []int64 {
	eligible := 0
	for i, page := range pages {
		if !done[i] && page.Readable && len(page.Rows) <= first {
			eligible++
		}
	}
	if eligible == 0 {
		return nil
	}
	limits := make([]int64, len(pages))
	available := max(remaining+1, eligible)
	for i, page := range pages {
		if !done[i] && page.Readable && len(page.Rows) <= first {
			limit := min(first+1, available/eligible)
			limits[i] = int64(limit)
			available -= limit
			eligible--
		}
	}
	return limits
}
