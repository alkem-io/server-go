package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/text/cases"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

const genericStageSidebar = `["intent","createPost","applicationButton","search","index"]`

type ChoiceWriteValue struct {
	ID uuid.UUID
	ChoiceInput
}

// stageChoicePatch writes stage choices after the intent authorizes and plans the change.
// Removed stages reflow before their rows and defaults are deleted.
type stageChoicePatch struct {
	inserts, updates []ChoiceWriteValue
	removed, order   []uuid.UUID
	reflowed         []uuid.UUID
	reflow           uuid.UUID
}

func (p *stageChoicePatch) write(ctx context.Context, repo StageWriteRepository, set StageWriteSet) error {
	for _, stage := range p.inserts {
		if err := repo.InsertChoice(ctx, set.ID, stage); err != nil {
			return err
		}
	}
	for _, stage := range p.updates {
		if err := repo.UpdateChoice(ctx, stage); err != nil {
			return err
		}
	}
	for _, id := range p.removed {
		moved, err := repo.Reflow(ctx, id, p.reflow)
		if err != nil {
			return err
		}
		p.reflowed = append(p.reflowed, moved...)
	}
	if err := repo.DeleteChoices(ctx, set.ID, p.removed); err != nil {
		return err
	}
	if p.order != nil {
		if err := repo.ReorderChoices(ctx, set.ID, p.order, nil); err != nil {
			return err
		}
		if set.Current == nil {
			return repo.SetCurrent(ctx, set.Owner, p.order[0])
		}
	}
	return nil
}

func stageProtected(policy StagePolicy, index int, stage ChoiceWriteValue) (bool, error) {
	var settings struct {
		Protected bool `json:"protected"`
	}
	err := json.Unmarshal(stage.Settings, &settings)
	return index < policy.ProtectedFirst || settings.Protected, err
}

func choiceSetContains[T any](ids []uuid.UUID, choices []T, choiceID func(T) uuid.UUID) bool {
	for _, id := range ids {
		if !slices.ContainsFunc(choices, func(choice T) bool { return choiceID(choice) == id }) {
			return false
		}
	}
	return true
}

type StageWriteSet struct {
	ID, Owner     uuid.UUID
	OwnerType     AuthorizationEntityType
	Subspace      bool
	Settings      json.RawMessage
	OwnerDefaults json.RawMessage
	Current       *uuid.UUID
}

type StagePlacement struct {
	Owner, Set       uuid.UUID
	Requires, Target string
	Current          *uuid.UUID // the owning space's current phase, when it is one of Set's phases
}

type StageWriteRepository interface {
	BoundAuthorization
	StageSet(ctx context.Context, owner, stage *uuid.UUID) (StageWriteSet, error)
	Placement(ctx context.Context, parent uuid.UUID) (StagePlacement, error)
	Choices(ctx context.Context, set uuid.UUID) ([]ChoiceWriteValue, error)
	InsertChoice(ctx context.Context, set uuid.UUID, choice ChoiceWriteValue) error
	UpdateChoice(ctx context.Context, choice ChoiceWriteValue) error
	VacateChoiceValues(ctx context.Context, set uuid.UUID, ids []uuid.UUID) error
	PatchStage(ctx context.Context, id uuid.UUID, name, description *string, settings json.RawMessage) error
	DeleteChoices(ctx context.Context, set uuid.UUID, ids []uuid.UUID) error
	ReorderChoices(ctx context.Context, set uuid.UUID, ids, sidebarSources []uuid.UUID) error
	Reflow(ctx context.Context, source, destination uuid.UUID) ([]uuid.UUID, error)
	SetCurrent(ctx context.Context, space, stage uuid.UUID) error
	Touch(ctx context.Context, ids ...uuid.UUID) error
	PollSet(ctx context.Context, post uuid.UUID) (uuid.UUID, json.RawMessage, error)
	Reaction(ctx context.Context, post uuid.UUID, value string) (uuid.UUID, error)
	ActingUser(context.Context) (bool, error)
	ReplaceActorChoices(ctx context.Context, post uuid.UUID, typ string, ids []uuid.UUID) (changed, fresh bool, err error)
	ClearVotes(ctx context.Context, ids []uuid.UUID) ([]uuid.UUID, error)
	SaveChoiceSettings(ctx context.Context, id uuid.UUID, settings json.RawMessage) error
}

type StageWriteInput struct {
	ID          *uuid.UUID
	Name        *string
	Description *string
	Settings    map[string]any
}

type TaskColumnSet struct {
	Set     StageWriteSet
	Policy  StagePolicy
	Columns []ChoiceWriteValue
}

func (s *PostService) decodeTaskColumns(posts map[uuid.UUID]*PostDocument) error {
	for _, post := range posts {
		if set := post.BoardColumns; set != nil {
			policy, err := DecodeStagePolicy(s.Schemas, set.Set.Settings, set.Set.OwnerDefaults)
			if err != nil {
				return err
			}
			set.Policy = policy
		}
	}
	return nil
}

func checkStageCapacity(policy StagePolicy, previous, next int) error {
	// Imported sets above max remain editable and can shrink.
	if next < policy.Min || next > previous && policy.Max != nil && next > *policy.Max {
		return fmt.Errorf("stage count %d outside the declared bounds: %w", next, domain.ErrInvalid)
	}
	return nil
}

func stageWriteGate(ctx context.Context, tx Transaction, owner, stage *uuid.UUID) (StageWriteSet, error) {
	if err := writer(ctx); err != nil {
		return StageWriteSet{}, err
	}
	r := tx.Stages()
	set, err := r.StageSet(ctx, owner, stage)
	if err != nil {
		return set, err
	}
	privilege := privilegeUpdate
	if set.OwnerType == "space" {
		privilege = "UPDATE_INNOVATION_FLOW"
	}
	return set, requireDemands(ctx, r, set.Owner, privilege)
}

// editStageChoices supplies one admitted set and touches its owner only after the edit succeeds.
func (s *PostService) editStageChoices(ctx context.Context, owner, stage *uuid.UUID,
	edit func(context.Context, Transaction, StageWriteRepository, StageWriteSet, []ChoiceWriteValue) error) (uuid.UUID, error) {
	var id uuid.UUID
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		set, err := stageWriteGate(ctx, tx, owner, stage)
		if err != nil {
			return err
		}
		id = set.Owner
		r := tx.Stages()
		choices, err := r.Choices(ctx, set.ID)
		if err != nil {
			return err
		}
		if err := edit(ctx, tx, r, set, choices); err != nil {
			return err
		}
		return r.Touch(ctx, id)
	})
	return id, err
}

func (s *PostService) UpsertStage(ctx context.Context, owner uuid.UUID, in StageWriteInput) error {
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if name == "" {
			return domain.ErrInvalid
		}
		in.Name = &name
	} else if in.ID == nil {
		return domain.ErrInvalid
	}
	_, err := s.editStageChoices(ctx, &owner, nil, func(ctx context.Context, tx Transaction, r StageWriteRepository, set StageWriteSet, stages []ChoiceWriteValue) error {
		stage, previous, err := stageWriteValue(s.Schemas, set, stages, in)
		if err != nil {
			return err
		}
		updatesDisplayedSidebar := set.Subspace && (len(stages) == 0 || stages[0].ID == stage.ID)
		stage.Settings, err = s.stageSettings(previous, in.Settings, in.ID != nil)
		if err != nil {
			return err
		}
		if in.ID == nil {
			err = r.InsertChoice(ctx, set.ID, stage)
		} else {
			err = r.PatchStage(ctx, stage.ID, in.Name, in.Description, stage.Settings)
		}
		_, hasSidebar := in.Settings["sidebar"]
		if err == nil && updatesDisplayedSidebar && (in.ID == nil || hasSidebar) {
			return writeStageSidebar(ctx, tx, set.Owner, stage.Settings)
		}
		return err
	})
	return err
}

func stageWriteValue(schemas *kind.Schemas, set StageWriteSet, stages []ChoiceWriteValue, in StageWriteInput) (ChoiceWriteValue, map[string]any, error) {
	stage := ChoiceWriteValue{ChoiceInput: ChoiceInput{Description: in.Description}}
	if in.Name != nil {
		stage.Value = *in.Name
	}
	fold := cases.Fold()
	name := fold.String(stage.Value)
	i := -1
	for j, stage := range stages {
		if in.ID != nil && stage.ID == *in.ID {
			i = j
		} else if in.Name != nil && fold.String(strings.TrimSpace(stage.Value)) == name {
			return stage, nil, fmt.Errorf("duplicate stage name %q: %w", *in.Name, domain.ErrInvalid)
		}
	}
	previous := map[string]any{}
	if in.ID != nil {
		if i == -1 {
			return stage, nil, domain.ErrNotFound
		}
		stage.ID = *in.ID
		if err := json.Unmarshal(stages[i].Settings, &previous); err != nil {
			return stage, nil, err
		}
	} else {
		policy, err := DecodeStagePolicy(schemas, set.Settings, set.OwnerDefaults)
		if err != nil {
			return stage, nil, err
		}
		if err := checkStageCapacity(policy, len(stages), len(stages)+1); err != nil {
			return stage, nil, err
		}
		if set.OwnerType == "space" {
			previous["sidebar"] = json.RawMessage(genericStageSidebar)
		}
		stage.ID = uuid.Must(uuid.NewV7())
		if len(stages) > 0 {
			stage.SortOrder = stages[len(stages)-1].SortOrder + 1
		}
	}
	return stage, previous, nil
}

func (s *PostService) stageSettings(previous, patch map[string]any, partial bool) (json.RawMessage, error) {
	changed := make(map[string]any, len(patch))
	for key, value := range patch {
		switch {
		case key == "protected":
			protected, ok := value.(bool)
			wasProtected, _ := previous[key].(bool)
			if !ok || protected != wasProtected {
				return nil, invalidCarrier("stage protection is system-owned", domain.ErrInvalid)
			}
		case value == nil:
			delete(previous, key)
			changed[key] = nil
		default:
			previous[key] = value
			changed[key] = value
		}
	}
	raw, err := json.Marshal(previous)
	if err != nil {
		return nil, err
	}
	normalized, err := s.Schemas.Normalize("core", "stage", raw)
	if err != nil {
		return nil, invalidCarrier("stage settings", err)
	}
	if partial {
		return json.Marshal(changed)
	}
	return normalized, nil
}

func stageSidebar(settings json.RawMessage) (json.RawMessage, error) {
	var phase struct{ Sidebar json.RawMessage }
	err := json.Unmarshal(settings, &phase)
	if phase.Sidebar == nil {
		phase.Sidebar = json.RawMessage("null")
	}
	return phase.Sidebar, err
}

// Keep the first-phase value available to clients that select only Space.settings.
func writeStageSidebar(ctx context.Context, tx Transaction, owner uuid.UUID, settings json.RawMessage) error {
	sidebar, err := stageSidebar(settings)
	if err != nil {
		return err
	}
	_, err = tx.SpaceWrites().Update(ctx, owner, SpaceUpdate{Core: fmt.Appendf(nil, `{"subspace_sidebar":%s}`, sidebar)})
	return err
}

func (s *PostService) DeleteStage(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	return s.editStageChoices(ctx, nil, &id, func(ctx context.Context, tx Transaction, r StageWriteRepository, set StageWriteSet, stages []ChoiceWriteValue) error {
		i := slices.IndexFunc(stages, func(stage ChoiceWriteValue) bool { return stage.ID == id })
		if i == -1 {
			return domain.ErrNotFound
		}
		policy, err := DecodeStagePolicy(s.Schemas, set.Settings, set.OwnerDefaults)
		if err != nil {
			return err
		}
		protected, err := stageProtected(policy, i, stages[i])
		if err != nil {
			return err
		}
		if protected {
			return fmt.Errorf("stage is protected: %w", domain.ErrInvalid)
		}
		if err := checkStageCapacity(policy, len(stages), len(stages)-1); err != nil {
			return err
		}
		first := stages[0].ID
		if first == id {
			first = stages[1].ID
			if set.Subspace {
				sidebar, err := stageSidebar(stages[0].Settings)
				if err != nil {
					return err
				}
				if err := r.PatchStage(ctx, first, nil, nil, fmt.Appendf(nil, `{"sidebar":%s}`, sidebar)); err != nil {
					return err
				}
			}
		}
		patch := stageChoicePatch{removed: []uuid.UUID{id}, reflow: first}
		if err := patch.write(ctx, r, set); err != nil || len(patch.reflowed) == 0 {
			return err
		}
		return EntitySubtreesChanged(ctx, tx, patch.reflowed[0], patch.reflowed[1:]...)
	})
}

func (s *PostService) ReorderStages(ctx context.Context, owner uuid.UUID, ids []uuid.UUID) error {
	if _, duplicate := firstDuplicate(ids); duplicate {
		return domain.ErrInvalid
	}
	_, err := s.editStageChoices(ctx, &owner, nil, func(ctx context.Context, _ Transaction, r StageWriteRepository, set StageWriteSet, stages []ChoiceWriteValue) error {
		if len(stages) != len(ids) {
			return domain.ErrInvalid
		}
		for _, stage := range stages {
			if !slices.Contains(ids, stage.ID) {
				return domain.ErrNotFound
			}
		}
		var sidebarSources []uuid.UUID
		if set.Subspace {
			// The list of each rank stays at that rank while phases move.
			sidebarSources = make([]uuid.UUID, len(stages))
			for i, stage := range stages {
				sidebarSources[i] = stage.ID
			}
		}
		return r.ReorderChoices(ctx, set.ID, ids, sidebarSources)
	})
	return err
}

func (s *PostService) SetCurrentStage(ctx context.Context, space, stage uuid.UUID) error {
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		set, err := stageWriteGate(ctx, tx, nil, &stage)
		if err != nil {
			return err
		}
		if set.OwnerType != "space" || set.Owner != space {
			return domain.ErrInvalid
		}
		if err := tx.Stages().SetCurrent(ctx, space, stage); err != nil {
			return err
		}
		return tx.Stages().Touch(ctx, space)
	})
}
