package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

func TestAstraReviewOriginalBodyMutation(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	room, author, _ := modelRoom(t, pool)
	id, err := writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: "text", body: `{"body":"original","refs":{"actors":[],"subjects":[]}}`, txn: "original"})
	require.NoError(t, err)
	_, err = pool.Exec(context.Background(), `UPDATE message SET payload=jsonb_set(payload,'{body}','"overwritten without replacement"') WHERE id=$1`, id)
	require.Error(t, err, "original body must not be overwritten outside replacement/redaction")
}
