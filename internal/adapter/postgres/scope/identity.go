package scope

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
)

type IdentityLookupRow struct {
	ID                         uuid.UUID
	Email, FirstName, LastName string
	Phone, Language            *string
	Status                     string
	KratosIdentityID           uuid.UUID
	HasKratosIdentity          bool
}

type IdentityQueries struct{ q *sqlc.Queries }

func NewIdentityQueries(source *Source) IdentityQueries {
	return IdentityQueries{q: sqlc.New(poolQueries{source.pool})}
}

func (q IdentityQueries) LookupUserByEmail(ctx context.Context, email string) (IdentityLookupRow, error) {
	row, err := q.q.LookupIdentityUserByEmail(ctx, email)
	if err != nil {
		return IdentityLookupRow{}, err
	}
	return identityRow(row), nil
}

func (q IdentityQueries) LookupUserByKratosID(ctx context.Context, id uuid.UUID) (IdentityLookupRow, error) {
	row, err := q.q.LookupIdentityUserByKratosID(ctx, id)
	if err != nil {
		return IdentityLookupRow{}, err
	}
	return identityRow(sqlc.LookupIdentityUserByEmailRow(row)), nil
}

func identityRow(row sqlc.LookupIdentityUserByEmailRow) IdentityLookupRow {
	var language *string // the core.user_settings language key, absent when unset
	if row.Language != "" {
		language = &row.Language
	}
	return IdentityLookupRow{ID: row.ID, Email: row.Email, FirstName: row.FirstName, LastName: row.LastName, Phone: row.Phone, Language: language, Status: row.Status, KratosIdentityID: row.KratosIdentityID, HasKratosIdentity: row.HasKratosIdentity}
}
