package app_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type slowMessageIndex struct{ deadline bool }

func (i *slowMessageIndex) ServesCurrent(ctx context.Context) (bool, error) {
	_, i.deadline = ctx.Deadline()
	return false, nil
}

func (i *slowMessageIndex) RankMessages(context.Context, app.MessageSearchQuery, []uuid.UUID) ([]app.MessageSearchHit, error) {
	return nil, nil
}

// A slow index is waited for as long as the caller waits: Matrix search sets no deadline of its own.
func TestMatrixMessageSearchUsesTheCallersContext(t *testing.T) {
	index := &slowMessageIndex{}
	_, err := app.MessageSearch{Index: index}.Search(context.Background(), app.MessageSearchQuery{Term: "x"})
	require.ErrorIs(t, err, domain.ErrUnavailable)
	require.False(t, index.deadline, "the index sees the caller's context, with no deadline added")
}
