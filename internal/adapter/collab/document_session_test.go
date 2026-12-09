package collab

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestCancelledOpenDoesNotReturnAnEditorURL(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	provider := &Sessions{PublicBase: "https://collab.example/documents"}
	url, err := provider.EditorURL(ctx, app.DocumentSessionState{ID: uuid.New()})
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, url)
}
