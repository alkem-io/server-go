package app

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type MatrixRecipient struct {
	Actor   uuid.UUID
	Profile SyncProfile
}

type MatrixRecipientDirectory struct {
	Rows interface {
		ReadScope
		DirectoryActors(context.Context, DirectoryQuery) (allowed bool, page []DirectoryCursor, hasNext bool, err error)
	}
	Profiles NativeSyncProfiles
}

// A Matrix user directory search names its own page maximum like the other lists: 500 results, more is a full page of 500.
const recipientSearchLimit = 500

func (d *MatrixRecipientDirectory) Search(ctx context.Context, actor uuid.UUID, term string, limit int32) ([]MatrixRecipient, bool, error) {
	term = strings.TrimSpace(term)
	if term == "" {
		return nil, false, nil
	}
	limit = min(max(limit, 0), recipientSearchLimit)
	results := make([]MatrixRecipient, 0, limit)
	var limited bool
	err := d.Rows.WithReadScope(ctx, func(ctx context.Context) error {
		// a limit of 0 serves no result and only says whether one matches, as Synapse does
		allowed, rows, hasNext, err := d.Rows.DirectoryActors(ctx, DirectoryQuery{Types: []string{"user"}, Terms: &term, First: max(int(limit), 1)})
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrForbidden
		}
		if limited = hasNext || len(rows) > int(limit); len(rows) == 0 || limit == 0 {
			return nil
		}
		ids := make([]uuid.UUID, len(rows))
		for i, row := range rows {
			ids[i] = row.ID
		}
		profiles, err := d.Profiles.Profiles(ctx, actor, ids)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if profile, visible := profiles[id]; visible {
				results = append(results, MatrixRecipient{Actor: id, Profile: profile})
			}
		}
		return nil
	})
	return results, limited, err
}
