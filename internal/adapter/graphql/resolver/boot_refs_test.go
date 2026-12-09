package resolver

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// Node-valued fields follow the one disclosure rule: a header carrying neither READ nor READ_META is the answer for an
// id that does not exist; READ_META alone serves the face card.
func TestNodeFieldsDiscloseExistenceByTheSameRule(t *testing.T) {
	id := uuid.New()
	header := func(privileges ...string) app.BootDocument {
		handle, name := "scope", "Scope"
		return app.BootDocument{id: &app.NodeHeader{ID: id, Type: "user", Handle: &handle, DisplayName: &name, Privileges: privileges, Details: app.NodeDetails{IsActor: true}}}
	}
	card := header("READ_META")
	scope := func(document app.BootDocument) error {
		_, err := (&templateResolver{}).Scope(context.Background(), &model.Template{Document: document, ScopeID: id})
		return err
	}

	for name, document := range map[string]app.BootDocument{"no header": {}, "no privilege": header(), "unrelated privilege": header("CREATE_POST")} {
		require.ErrorIs(t, scope(document), domain.ErrNotFound, name)
	}
	// READ_META alone serves the card from the scope field.
	require.NoError(t, scope(card))
}
