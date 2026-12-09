package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

type attributes struct{ *transaction }

func (t *transaction) Attributes() app.AttributeRepository { return attributes{t} }

func (r attributes) AttributeDeclarations(ctx context.Context, owner uuid.UUID, refs []app.AttributeInput) ([]app.AttributeDeclaration, error) {
	return attributeDeclarations(ctx, r.q, owner, refs)
}

func (r attributes) Schemas() *kind.Schemas { return r.schemas }

func (r attributes) WriteAttributes(ctx context.Context, owner, author uuid.UUID, values []app.AttributeInput) error {
	return r.writeAttributes(ctx, owner, author, values)
}

// AttributeDeclarations serves an intent that admits its attributes before its own write transaction (updateActor).
func (s *Store) AttributeDeclarations(ctx context.Context, owner uuid.UUID, refs []app.AttributeInput) ([]app.AttributeDeclaration, error) {
	var out []app.AttributeDeclaration
	err := s.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) (err error) {
		out, err = attributeDeclarations(ctx, bound.q, owner, refs)
		return err
	})
	return out, err
}

func (s *Store) Schemas() *kind.Schemas { return s.schemas }

func attributeDeclarations(ctx context.Context, q *sqlc.Queries, owner uuid.UUID, refs []app.AttributeInput) ([]app.AttributeDeclaration, error) {
	params := sqlc.AttributeDeclarationsParams{Owner: owner, Namespaces: make([]string, len(refs)), Names: make([]string, len(refs))}
	for i, ref := range refs {
		params.Namespaces[i], params.Names[i] = ref.Namespace, ref.Name
	}
	rows, err := q.AttributeDeclarations(ctx, params)
	if err != nil {
		return nil, mapErr(err)
	}
	if len(rows) != len(refs) {
		return nil, fmt.Errorf("attribute declarations: %d answers for %d attributes: %w", len(rows), len(refs), domain.ErrNotFound)
	}
	out := make([]app.AttributeDeclaration, len(rows))
	for i, row := range rows {
		out[i] = app.AttributeDeclaration{Applicable: row.Applicable, HasSchema: row.HasSchema, Storage: row.Storage, WritePrivilege: row.WritePrivilege}
	}
	return out, nil
}

func (s *BoundStore) writeAttributes(ctx context.Context, owner, author uuid.UUID, values []app.AttributeInput) error {
	if len(values) == 0 {
		return nil
	}
	params := sqlc.UpsertEntityAttributesParams{ID: owner, Author: author}
	mentions := make([]string, 0, len(values))
	for _, a := range values {
		params.Namespaces, params.Names = append(params.Namespaces, a.Namespace), append(params.Names, a.Name)
		params.AttributeValues = append(params.AttributeValues, a.Value)
		mentions = append(mentions, string(a.Value))
	}
	owned, err := s.ownFileTexts(ctx, owner, mentions)
	if err != nil {
		return err
	}
	for i, body := range owned {
		if body != mentions[i] {
			params.AttributeValues[i] = []byte(body)
		}
	}
	if err := s.q.UpsertEntityAttributes(ctx, params); err != nil {
		return mapErr(err)
	}
	return s.referenceMentionedFiles(ctx, owner, owned...)
}
