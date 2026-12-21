package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
)

func TestEntityChangedKindIsDeclared(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	enqueue := func(subject uuid.UUID, payload string) error {
		return f.store.WithTx(f.ctx, func(ctx context.Context, tx app.Transaction) error {
			return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: "entity.changed.v1", AggregateID: subject, Payload: json.RawMessage(payload)}})
		})
	}
	registry, err := LoadRegistryDeclarations(f.ctx, f.store.source, kind.GeneratedMirror())
	require.NoError(t, err)
	for _, subject := range []uuid.UUID{f.space, f.callout, f.doc, f.user, f.org} {
		require.NoError(t, enqueue(subject, `{"entity_id":"`+subject.String()+`","refs":{"subjects":["`+subject.String()+`"]}}`))
		var stamped []byte
		require.NoError(t, f.pool.QueryRow(f.ctx, `SELECT payload FROM outbox WHERE kind='entity.changed.v1' AND aggregate_id=$1`, subject).Scan(&stamped))
		require.JSONEq(t, `{"entity_id":"`+subject.String()+`","refs":{"subjects":["`+subject.String()+`"]},"authoring":false}`, string(stamped))
		require.NoError(t, registry.Schemas.Validate("entity", "changed.v1", stamped), "the stamped row satisfies the declaration")
	}
	scopeChange := `{"entity_id":"` + f.space.String() + `","refs":{"subjects":["` + f.space.String() + `"],"subtrees":["` + f.space.String() + `"]},"authoring":false}`
	require.NoError(t, registry.Schemas.Validate("entity", "changed.v1", []byte(scopeChange)))
	// The declaration is strict: Enqueue stamps but does not validate, so the declared schema itself is asserted.
	for _, payload := range []string{
		`{"entity_id":"` + f.space.String() + `","refs":{"subjects":["` + f.space.String() + `"]},"authoring":false,"extra":1}`,
		`{"entity_id":"` + f.space.String() + `","refs":{"subjects":["not-a-uuid"]},"authoring":false}`,
		`{"entity_id":"` + f.space.String() + `","refs":{"subjects":[]},"authoring":false}`,
	} {
		require.Error(t, registry.Schemas.Validate("entity", "changed.v1", []byte(payload)), payload)
	}
}
