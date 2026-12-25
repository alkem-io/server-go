package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

type spaceWrites struct{ *transaction }

func (t *transaction) SpaceWrites() app.SpaceWriteRepository { return spaceWrites{t} }

func (r spaceWrites) DeleteSpacePlan(ctx context.Context, id uuid.UUID) (app.DeleteBlockerRows, error) {
	return r.readDeleteBlockers(ctx, sqlc.DeletePreflightRowsParams{Node: id, SpaceRetirement: true})
}

func (r spaceWrites) RelocateDeletedSpace(ctx context.Context, space uuid.UUID, subtree []uuid.UUID, actor uuid.UUID) (*uuid.UUID, error) {
	row, err := r.q.RelocateDeletedSpace(ctx, sqlc.RelocateDeletedSpaceParams{Space: space, Ids: subtree, Actor: actor})
	if err != nil {
		return nil, mapErr(err)
	}
	// A retiring space can hold roles outside its tree.
	r.recordAccessChange(accessSubtree, entity.PlatformID)
	var changes adminChanges
	for _, admin := range row.Admins {
		changes.pair(admin, row.ParentID)
	}
	return row.AccountID, mapErr(changes.follow(ctx, r.BoundStore))
}

func (r spaceWrites) Subspace(ctx context.Context, id uuid.UUID) (*uuid.UUID, error) {
	row, err := r.q.SpaceWriteParent(ctx, id)
	if err != nil {
		return nil, mapErr(err)
	}
	if !row.ParentIsSpace {
		return nil, nil
	}
	return &row.Parent, nil
}

func (r spaceWrites) Children(ctx context.Context, parent uuid.UUID) (map[uuid.UUID]int32, error) {
	rows, err := r.q.SubspaceSortOrders(ctx, parent)
	if err != nil {
		return nil, mapErr(err)
	}
	children := make(map[uuid.UUID]int32, len(rows))
	for _, row := range rows {
		children[row.ID] = row.SortOrder
	}
	return children, nil
}

func (r spaceWrites) SetPinned(ctx context.Context, id uuid.UUID, pinned bool) error {
	return mapErr(r.q.SetSubspacePinned(ctx, sqlc.SetSubspacePinnedParams{ID: id, Pinned: pinned}))
}

func (r spaceWrites) SetSortOrders(ctx context.Context, ids []uuid.UUID, orders []int32) error {
	return mapErr(r.q.SetSubspaceSortOrders(ctx, sqlc.SetSubspaceSortOrdersParams{Ids: ids, Orders: orders}))
}

func (r spaceWrites) TemplateSlot(ctx context.Context, owner uuid.UUID, slot string, stage *uuid.UUID) (app.TemplateSlotRule, error) {
	row, err := r.q.TemplateSlotRule(ctx, sqlc.TemplateSlotRuleParams{Owner: owner, Slot: slot, Stage: stage})
	if errors.Is(err, pgx.ErrNoRows) {
		return app.TemplateSlotRule{}, nil // an undeclared slot is owned by nobody
	}
	if err != nil {
		return app.TemplateSlotRule{}, mapErr(err)
	}
	return app.TemplateSlotRule{Kind: app.AuthorizationEntityKind(row.Kind), Level: row.Level, Owned: row.Owned}, nil
}

func (r spaceWrites) BindTemplateDefault(ctx context.Context, owner uuid.UUID, slot string, stage, template *uuid.UUID) error {
	if stage != nil {
		if template == nil {
			return mapErr(r.q.ClearStageTemplateDefault(ctx, *stage))
		}
		return mapErr(r.q.BindStageTemplateDefault(ctx, sqlc.BindStageTemplateDefaultParams{Stage: *stage, Template: *template}))
	}
	if template == nil {
		return mapErr(r.q.ClearTemplateDefault(ctx, sqlc.ClearTemplateDefaultParams{Owner: owner, Slot: slot}))
	}
	return mapErr(r.q.BindTemplateDefault(ctx, sqlc.BindTemplateDefaultParams{Owner: owner, Slot: slot, Template: *template}))
}

func (r spaceWrites) SpaceHandleChange(ctx context.Context, id uuid.UUID, handle string) ([]string, bool, bool, error) {
	row, err := r.q.SpaceHandleChange(ctx, sqlc.SpaceHandleChangeParams{ID: id, Handle: handle})
	return row.Privileges, row.ChangingSubspace, row.Changing, mapErr(err)
}

// Update writes a validated space edit; the settings split back into fact rows and core.space_settings here, the one
// place that knows facts.
func (r spaceWrites) Update(ctx context.Context, id uuid.UUID, u app.SpaceUpdate) ([]kind.OutboxEvent, error) {
	events, err := writeProfilePatch(ctx, r.BoundStore, id, u.Profile)
	if err != nil {
		return nil, mapErr(err)
	}
	steps := []func(context.Context) error{
		func(ctx context.Context) error { return spaceHandleTaken(renameActor(ctx, r.db, id, u.Handle)) },
		func(ctx context.Context) error { return replaceTags(ctx, r.db, id, u.Tags) },
		func(ctx context.Context) error { return r.facts(ctx, id, u.Facts) },
		func(ctx context.Context) error {
			owned, err := ownTexts(ctx, r.BoundStore, id, u.Core)
			if err != nil {
				return err
			}
			return r.q.TouchSpace(ctx, sqlc.TouchSpaceParams{ID: id, Settings: owned[0]})
		},
	}
	if u.Profile != nil && u.Profile.DisplayName != nil {
		steps = append(steps, func(ctx context.Context) error {
			return r.q.RenameContentRooms(ctx, sqlc.RenameContentRoomsParams{Owner: id, Name: *u.Profile.DisplayName})
		})
	}
	for _, step := range steps {
		if err := step(ctx); err != nil {
			return nil, mapErr(err)
		}
	}
	return events, nil
}

// facts maps the typed SpaceFacts onto typed fact rows; a value outside a fact's declared domain is invalid.
func (r spaceWrites) facts(ctx context.Context, id uuid.UUID, f app.SpaceFacts) error {
	params := sqlc.UpsertSpaceFactsParams{ID: id, BooleanFacts: []string{}, Booleans: []bool{}, StringFacts: []string{}, Strings: []string{}}
	for fact, value := range map[string]*bool{"allow_callouts": f.AllowCallouts, "allow_guests": f.AllowGuests,
		"allow_platform_support_as_admin": f.AllowPlatformSupportAsAdmin, "allow_subspaces": f.AllowSubspaces,
		"inherit_membership": f.InheritMembership, "subspace_invites": f.SubspaceInvites} {
		if value != nil {
			params.BooleanFacts, params.Booleans = append(params.BooleanFacts, fact), append(params.Booleans, *value)
		}
	}
	if f.MembershipPolicy != nil {
		params.StringFacts, params.Strings = append(params.StringFacts, "membership_policy"), append(params.Strings, *f.MembershipPolicy)
	}
	want := len(params.BooleanFacts) + len(params.StringFacts)
	if want == 0 {
		return nil
	}
	written, err := r.q.UpsertSpaceFacts(ctx, params)
	if err != nil {
		return err
	}
	if written != int64(want) {
		return fmt.Errorf("space settings: %d of %d facts are declared values: %w", written, want, domain.ErrInvalid)
	}
	r.recordAccessChange(accessSubtree, id)
	return nil
}

// SetAudience maps the API audience onto the parent rights policy fact.
func (r spaceWrites) SetAudience(ctx context.Context, id uuid.UUID, audience string) error {
	policy := ""
	for fact, value := range spaceAudience {
		if value == audience {
			policy = fact
		}
	}
	if policy == "" {
		return fmt.Errorf("audience %q: %w", audience, domain.ErrInvalid)
	}
	n, err := r.q.SetSpaceAudience(ctx, sqlc.SetSpaceAudienceParams{ID: id, ParentRightsPolicy: policy})
	if err == nil && n != 1 {
		return fmt.Errorf("audience of %s: not a space: %w", id, domain.ErrNotFound)
	}
	r.recordAccessChange(accessSubtree, id)
	return mapErr(err)
}
