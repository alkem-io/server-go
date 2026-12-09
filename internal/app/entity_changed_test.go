package app

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/kind"
)

type entityChangedRecorder []kind.OutboxEvent

func (r *entityChangedRecorder) Enqueue(_ context.Context, events []kind.OutboxEvent) error {
	*r = append(*r, events...)
	return nil
}

func TestEntityChangedPayload(t *testing.T) {
	id, other := uuid.New(), uuid.New()
	var recorded entityChangedRecorder
	for range 2 {
		require.NoError(t, EntityChanged(t.Context(), &recorded, id, other, uuid.Nil, id, other))
	}
	require.Len(t, recorded, 2)
	require.Equal(t, recorded[0], recorded[1], "the same ids yield the same fact")
	require.Equal(t, "entity.changed.v1", recorded[0].Kind)
	require.Equal(t, id, recorded[0].AggregateID)
	require.JSONEq(t, `{"entity_id":"`+id.String()+`","refs":{"subjects":["`+id.String()+`","`+other.String()+`"]}}`, string(recorded[0].Payload),
		"subjects are unique, the aggregate first, a nil id dropped")
}
