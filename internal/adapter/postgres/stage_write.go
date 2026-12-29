package postgres

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type stageWrites struct{ *BoundStore }

func (t *transaction) Stages() app.StageWriteRepository { return stageWrites{t.BoundStore} }

func (r stageWrites) StageSet(ctx context.Context, owner, stage *uuid.UUID) (app.StageWriteSet, error) {
	row, err := r.q.StageWriteSet(ctx, sqlc.StageWriteSetParams{Owner: owner, Stage: stage})
	if err != nil {
		return app.StageWriteSet{}, mapErr(err)
	}
	ownerType := app.AuthorizationEntityType(row.EntityType)
	return app.StageWriteSet{ID: row.ID, Owner: *row.OwnerEntityID, OwnerType: ownerType, Settings: row.Settings, Subspace: row.Subspace, Current: row.CurrentStageID,
		OwnerDefaults: r.registry.TypeOption(ownerType, "stage_settings")}, nil
}

func (r stageWrites) Placement(ctx context.Context, parent uuid.UUID) (app.StagePlacement, error) {
	row, err := r.q.PostPlacementSet(ctx, parent)
	if err != nil {
		return app.StagePlacement{}, mapErr(err)
	}
	var options struct {
		Move struct{ Requires, Target string } `json:"stage_move"`
	}
	if err := json.Unmarshal(row.Options, &options); err != nil {
		return app.StagePlacement{}, err
	}
	if options.Move.Requires == "" || options.Move.Target != "self" && options.Move.Target != "stage_owner" {
		return app.StagePlacement{}, domain.ErrInvalid
	}
	return app.StagePlacement{Owner: *row.OwnerEntityID, Set: row.ID, Target: options.Move.Target, Requires: options.Move.Requires,
		Current: row.CurrentStageID}, nil
}

func (r stageWrites) Choices(ctx context.Context, set uuid.UUID) ([]app.ChoiceWriteValue, error) {
	rows, err := r.q.WriteChoiceValues(ctx, set)
	slices.SortFunc(rows, func(a, b sqlc.WriteChoiceValuesRow) int {
		return cmp.Or(cmp.Compare(a.SortOrder, b.SortOrder), slices.Compare(a.ID[:], b.ID[:]))
	})
	choices := make([]app.ChoiceWriteValue, len(rows))
	for i, row := range rows {
		choices[i] = app.ChoiceWriteValue{ID: row.ID, ChoiceInput: app.ChoiceInput{
			Value: row.Value, Description: row.Description, SortOrder: row.SortOrder, Settings: row.Settings}}
	}
	return choices, mapErr(err)
}

func (r stageWrites) InsertChoice(ctx context.Context, set uuid.UUID, in app.ChoiceWriteValue) error {
	value, description, settings, err := r.admitChoiceText(ctx, r.q.ChoiceSetOwner, set, &in.Value, in.Description, in.Settings)
	if err != nil {
		return err
	}
	return mapErr(r.q.InsertWriteChoice(ctx, sqlc.InsertWriteChoiceParams{ID: in.ID, SetID: set, Value: *value,
		Description: description, SortOrder: in.SortOrder, Settings: settings}))
}

func (r stageWrites) UpdateChoice(ctx context.Context, in app.ChoiceWriteValue) error {
	value, description, settings, err := r.admitChoiceText(ctx, r.q.ChoiceOwner, in.ID, &in.Value, in.Description, in.Settings)
	if err != nil {
		return err
	}
	return mapErr(r.q.UpdateWriteChoice(ctx, sqlc.UpdateWriteChoiceParams{ID: in.ID, Value: *value,
		Description: description, Settings: settings}))
}

func (r stageWrites) VacateChoiceValues(ctx context.Context, set uuid.UUID, ids []uuid.UUID) error {
	return mapErr(r.q.VacateTemplateChoiceValues(ctx, sqlc.VacateTemplateChoiceValuesParams{Owner: set, Ids: ids}))
}

func (r stageWrites) PatchStage(ctx context.Context, id uuid.UUID, name, description *string, settings json.RawMessage) error {
	name, description, settings, err := r.admitChoiceText(ctx, r.q.ChoiceOwner, id, name, description, settings)
	if err != nil {
		return err
	}
	return mapErr(r.q.PatchWriteStage(ctx, sqlc.PatchWriteStageParams{ID: id, Name: name, Description: description, Settings: settings}))
}

func (r stageWrites) PatchFirstSubspaceStage(ctx context.Context, owner uuid.UUID, settings json.RawMessage) (bool, error) {
	patched, err := r.q.PatchFirstSubspaceStage(ctx, sqlc.PatchFirstSubspaceStageParams{Owner: owner, Settings: settings})
	return patched > 0, mapErr(err)
}

func (r stageWrites) admitChoiceText(ctx context.Context, ownerOf func(context.Context, uuid.UUID) (*uuid.UUID, error),
	id uuid.UUID, value, description *string, settings json.RawMessage,
) (*string, *string, json.RawMessage, error) {
	ids := r.mentionedFiles(append(texts(value, description), string(settings))...)
	if len(ids) == 0 {
		return value, description, settings, nil
	}
	owner, err := ownerOf(ctx, id)
	if err != nil {
		return nil, nil, nil, mapErr(err)
	}
	if owner == nil {
		return nil, nil, nil, domain.ErrInvalid
	}
	if _, err := r.copyTextFiles(ctx, *owner, ids); err != nil {
		return nil, nil, nil, err
	}
	return r.rewriteTextPointer(*owner, value), r.rewriteTextPointer(*owner, description),
		json.RawMessage(r.rewriteFileText(*owner, string(settings))), nil
}

func (r stageWrites) DeleteChoices(ctx context.Context, set uuid.UUID, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	return mapErr(r.q.DeleteWriteChoices(ctx, sqlc.DeleteWriteChoicesParams{SetID: set, Ids: ids}))
}

func (r stageWrites) ReorderChoices(ctx context.Context, set uuid.UUID, ids, sidebarSources []uuid.UUID) error {
	if err := r.q.ReorderWriteChoices(ctx, sqlc.ReorderWriteChoicesParams{SetID: set, Ids: ids}); err != nil || sidebarSources == nil {
		return mapErr(err)
	}
	return mapErr(r.moveSidebars(ctx, set, ids, sidebarSources))
}

// moveSidebars gives the choice at each position the sidebar its source choice held at the first read, or none where the
// source holds none; a choice whose settings a concurrent writer changed is read again and given the same sidebar.
func (r stageWrites) moveSidebars(ctx context.Context, set uuid.UUID, ids, sources []uuid.UUID) error {
	sourceOf := make(map[uuid.UUID]uuid.UUID, len(ids))
	for i, id := range ids[:min(len(ids), len(sources))] {
		sourceOf[id] = sources[i]
	}
	sidebars := make(map[uuid.UUID]json.RawMessage, len(sources))
	_, err := rewriteStoredJSON(ctx, func(ctx context.Context, missed []uuid.UUID) ([]uuid.UUID, [][]byte, error) {
		first, read := missed == nil, missed
		if first {
			read = append(slices.Clone(ids), sources...)
		}
		rows, err := r.q.WriteChoiceSettings(ctx, sqlc.WriteChoiceSettingsParams{SetID: set, Ids: read})
		var keys []uuid.UUID
		var values [][]byte
		for _, row := range rows {
			if first && slices.Contains(sources, row.ID) {
				var settings map[string]json.RawMessage
				if err := json.Unmarshal(row.Settings, &settings); err != nil {
					return nil, nil, err
				}
				sidebars[row.ID] = settings["sidebar"] // nil where the source holds none
			}
			if _, moved := sourceOf[row.ID]; moved {
				keys, values = append(keys, row.ID), append(values, row.Settings)
			}
		}
		return keys, values, err
	}, func(id uuid.UUID, settings map[string]json.RawMessage) (bool, error) {
		sidebar, found := sidebars[sourceOf[id]]
		current, held := settings["sidebar"]
		switch {
		case !found || (sidebar == nil && !held) || (sidebar != nil && held && bytes.Equal(current, sidebar)):
			return false, nil
		case sidebar == nil:
			delete(settings, "sidebar")
		default:
			settings["sidebar"] = sidebar
		}
		return true, nil
	}, func(ctx context.Context, keys []uuid.UUID, observed, next [][]byte) ([]uuid.UUID, error) {
		return r.q.SetWriteChoiceSettings(ctx, sqlc.SetWriteChoiceSettingsParams{Ids: keys, Observed: observed, Next: next})
	})
	return err
}

func (r stageWrites) Reflow(ctx context.Context, source, destination uuid.UUID) ([]uuid.UUID, error) {
	reflowed, err := r.q.ReflowStagePosts(ctx, sqlc.ReflowStagePostsParams{Source: source, Destination: destination})
	return reflowed, mapErr(err)
}

func (r stageWrites) SetCurrent(ctx context.Context, space, stage uuid.UUID) error {
	return mapErr(r.q.SelectStageForSpace(ctx, sqlc.SelectStageForSpaceParams{Space: space, Stage: stage}))
}

func (r stageWrites) Touch(ctx context.Context, ids ...uuid.UUID) error {
	return mapErr(r.q.TouchContentOwners(ctx, ids))
}

func (r stageWrites) PollSet(ctx context.Context, post uuid.UUID) (uuid.UUID, json.RawMessage, error) {
	row, err := r.q.PollWriteSet(ctx, post)
	return row.ID, row.Settings, mapErr(err)
}

func (r stageWrites) Reaction(ctx context.Context, post uuid.UUID, value string) (uuid.UUID, error) {
	rows, err := r.q.ReactionChoices(ctx, post)
	if err != nil {
		return uuid.Nil, mapErr(err)
	}
	for _, row := range rows {
		if row.Value == value {
			return row.ID, nil
		}
	}
	return uuid.Nil, domain.ErrInvalid
}

func (r stageWrites) ActingUser(ctx context.Context) (bool, error) {
	ok, err := r.q.ActingUser(ctx)
	return ok, mapErr(err)
}

func (r stageWrites) ReplaceActorChoices(ctx context.Context, post uuid.UUID, typ string, ids []uuid.UUID) (changed, fresh bool, err error) {
	if ids == nil {
		ids = []uuid.UUID{}
	}
	deleted, err := r.q.RemoveActorChoices(ctx, sqlc.RemoveActorChoicesParams{Post: post, ChoiceType: typ, Keep: ids})
	if err != nil || len(ids) == 0 {
		return deleted != 0, false, mapErr(err)
	}
	added, err := r.q.AddActorChoices(ctx, sqlc.AddActorChoicesParams{Post: post, Ids: ids})
	return added != 0 || deleted != 0, added != 0 && deleted == 0, mapErr(err)
}

func (r stageWrites) ClearVotes(ctx context.Context, ids []uuid.UUID) ([]uuid.UUID, error) {
	affected, err := r.q.ClearChoiceVotes(ctx, ids)
	return affected, mapErr(err)
}

func (r stageWrites) SaveChoiceSettings(ctx context.Context, id uuid.UUID, settings json.RawMessage) error {
	_, _, settings, err := r.admitChoiceText(ctx, r.q.ChoiceSetOwner, id, nil, nil, settings)
	if err != nil {
		return err
	}
	return mapErr(r.q.WriteChoiceSetSettings(ctx, sqlc.WriteChoiceSetSettingsParams{ID: id, Settings: settings}))
}
