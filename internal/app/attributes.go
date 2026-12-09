package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

// AttributeInput is one declared attribute value written whole (an About facet, guidelines, the application form).
type AttributeInput struct {
	Namespace string
	Name      string
	Value     json.RawMessage
}

// AttributeDeclaration is an attribute_type row as seen from one owner.
type AttributeDeclaration struct {
	Applicable     bool
	HasSchema      bool
	Storage        bool
	WritePrivilege string
}

// AttributeAdmission answers attribute rows as seen from an owner, and the compiled value schemas.
type AttributeAdmission interface {
	AttributeDeclarations(ctx context.Context, owner uuid.UUID, refs []AttributeInput) ([]AttributeDeclaration, error)
	Schemas() *kind.Schemas
}

type AttributeRepository interface {
	AttributeAdmission
	WriteAttributes(ctx context.Context, owner, author uuid.UUID, attributes []AttributeInput) error
}

// admitAttributes admits each value by its row: applicable to the owner (a value attribute, not a fact), not a
// dedicated storage carrier, normalized against its value_schema where it has one. It returns the normalized values
// and the distinct write privileges the rows declare (UPDATE where a row declares none).
func admitAttributes(ctx context.Context, repo AttributeAdmission, owner uuid.UUID, in []AttributeInput) ([]AttributeInput, []string, error) {
	if len(in) == 0 {
		return nil, nil, nil
	}
	refs := make([]AttributeInput, len(in))
	for i, a := range in {
		refs[i] = AttributeInput{Namespace: a.Namespace, Name: a.Name}
	}
	declarations, err := repo.AttributeDeclarations(ctx, owner, refs)
	if err != nil {
		return nil, nil, err
	}
	admitted := make([]AttributeInput, 0, len(in))
	var privileges []string
	for i, a := range in {
		d := declarations[i]
		if !d.Applicable || d.Storage || d.WritePrivilege == "internal" {
			return nil, nil, fmt.Errorf("attribute %s.%s is not writable here: %w", a.Namespace, a.Name, domain.ErrInvalid)
		}
		if d.HasSchema {
			if a.Value, err = repo.Schemas().Normalize(a.Namespace, a.Name, a.Value); err != nil {
				return nil, nil, fmt.Errorf("attribute %s.%s: %w: %w", a.Namespace, a.Name, domain.ErrInvalid, err)
			}
		}
		admitted = append(admitted, a)
		if !slices.Contains(privileges, d.WritePrivilege) {
			privileges = append(privileges, d.WritePrivilege)
		}
	}
	return admitted, privileges, nil
}
