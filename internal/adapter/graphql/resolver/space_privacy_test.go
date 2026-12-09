package resolver

import (
	"context"
	"testing"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestBootSpaceAudiencePreservesAbsentBinding(t *testing.T) {
	handle, kind, status := "example", "space", "active"
	order := int32(0)
	for _, value := range []string{"", "PUBLIC", "REGISTERED", "RESTRICTED"} {
		t.Run(value, func(t *testing.T) {
			node := &app.NodeHeader{ID: uuid.New(), Type: "space", Handle: &handle,
				Kind: &kind, Status: &status, SortOrder: &order,
				Details: app.NodeDetails{Audience: value}}
			result := bootSpace(node, nil)
			if value == "" {
				require.Nil(t, result.Audience)
			} else {
				require.NotNil(t, result.Audience)
				require.Equal(t, model.Audience(value), *result.Audience)
			}
		})
	}
}

func TestSelectedSpaceStatusRequiresCapturedValue(t *testing.T) {
	id := uuid.New()
	header := &app.NodeHeader{ID: id, Details: app.NodeDetails{ReadFieldVerdicts: map[string]bool{"status": true}}}
	space := bootSpace(header, app.BootDocument{id: header})
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	field := graphql.CollectedField{Field: &ast.Field{Name: "status", Definition: schema.Types["Space"].Fields.ForName("status")}}
	ctx := graphql.WithFieldContext(t.Context(), &graphql.FieldContext{Field: field})
	next := func(context.Context) (any, error) {
		t.Fatal("selected status must come from the captured header")
		return nil, nil
	}

	got, err := Directives().SpaceField(ctx, space, next)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	require.Nil(t, got)

	status := "active"
	header.Status = &status
	got, err = Directives().SpaceField(ctx, space, next)
	require.NoError(t, err)
	require.Equal(t, model.SpaceStatusActive, got)
}
