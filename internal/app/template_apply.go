package app

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/text/cases"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/fileref"
	"github.com/alkem-io/server-go/internal/kind"
)

// ApplyTemplate applies the legacy callout flags and the stage
// policy in a single write transaction.
func (s *TemplateWriteService) ApplyTemplate(ctx context.Context, target, template uuid.UUID, mode string) (*CopyResult, error) {
	var addCallouts, deleteExistingCallouts bool
	switch mode {
	case "flow":
	case "add":
		addCallouts = true
	case "replace":
		addCallouts, deleteExistingCallouts = true, true
	case "delete":
		deleteExistingCallouts = true
	default:
		return nil, domain.ErrInvalid
	}
	result := &CopyResult{Root: target}
	var removed int
	var staged map[uuid.UUID]*preparedPostDocumentCopy
	if addCallouts && s.Documents != nil {
		var err error
		staged, err = s.prepareAppliedTemplateDocuments(ctx, target, template)
		if err != nil {
			return result, err
		}
	}
	err := s.Tx.WithTx(fileref.Automated(ctx, &removed), func(ctx context.Context, tx Transaction) error {
		result.Omissions = nil
		removed = 0
		state, err := admitTemplateApplication(ctx, tx, target, template)
		if err != nil {
			return err
		}
		handlers := kind.TemplateApplyHandlers[func(templateApplication, context.Context) error]{
			Section: templateApplication.section, Flow: templateApplication.flow,
		}
		handler := handlers.For(string(state.Kind))
		if handler == nil {
			return domain.ErrInvalid
		}
		return handler(templateApplication{tx: tx, documents: s.Documents, result: result, template: template, staged: staged,
			ready: state.Ready, add: addCallouts, retire: deleteExistingCallouts}, ctx)
	})
	if err == nil {
		recordFileOmissions(result, removed+stagedFileOmissions(staged))
	}
	return result, err
}

func admitTemplateApplication(ctx context.Context, tx Transaction, target, template uuid.UUID) (TemplateUseState, error) {
	if err := writer(ctx); err != nil {
		return TemplateUseState{}, err
	}
	if err := requireDemands(ctx, tx.TemplateWrites(), target, privilegeUpdate); err != nil {
		return TemplateUseState{}, err
	}
	return readTemplateState(ctx, tx.TemplateUse(), VerdictActor(ctx), template, "")
}

func (s *TemplateWriteService) prepareAppliedTemplateDocuments(ctx context.Context, target, template uuid.UUID) (map[uuid.UUID]*preparedPostDocumentCopy, error) {
	var snapshots []PostCopySnapshot
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		state, err := admitTemplateApplication(ctx, tx, target, template)
		if err != nil || state.Kind != "space" || !state.Ready {
			return err
		}
		bodies, err := tx.Graph().SpaceBodies(ctx, template, nil, false, true)
		if err != nil || len(bodies) != 1 || len(bodies[0].Body.Stages) == 0 || len(bodies[0].Body.Posts) == 0 {
			return err
		}
		set, err := tx.Stages().StageSet(ctx, &target, nil)
		if err != nil || set.OwnerType != "space" {
			return err
		}
		posts := make([]uuid.UUID, 0, len(bodies[0].Body.Posts))
		for _, post := range bodies[0].Body.Posts {
			posts = append(posts, post.Source)
		}
		snapshots, err = tx.DocumentCreation().PostCopySnapshots(ctx, posts, target, nil)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.Documents.stageSpaceTemplateSnapshots(ctx, snapshots)
}

type templateApplication struct {
	tx                 Transaction
	documents          *DocumentService
	result             *CopyResult
	template           uuid.UUID
	staged             map[uuid.UUID]*preparedPostDocumentCopy
	ready, add, retire bool
}

func (a templateApplication) section(ctx context.Context) error {
	// Guidelines use the replacement mode for the entire section.
	if !a.add || !a.retire {
		return domain.ErrInvalid
	}
	if !a.ready {
		return ErrTemplateNotReady
	}
	target := a.result.Root
	if _, err := a.tx.SpaceWrites().Subspace(ctx, target); err != nil {
		return err
	}
	repo := a.tx.TemplateWrites()
	section, err := repo.GuidelineSection(ctx, a.template)
	if err != nil {
		return err
	}
	admitted, err := admitTemplateSection(ctx, a.tx, target, section, true)
	if err != nil {
		return err
	}
	return repo.ReplaceGuidelineSection(ctx, target, a.template, ActorFrom(ctx).Effective, admitted)
}

func (a templateApplication) flow(ctx context.Context) error {
	if a.add && !a.ready {
		return ErrTemplateNotReady
	}
	tx, target := a.tx, a.result.Root
	graph, stages := tx.Graph(), tx.Stages()
	bodies, err := graph.SpaceBodies(ctx, a.template, nil, false, a.add)
	if err != nil {
		return err
	}
	if len(bodies) != 1 || len(bodies[0].Body.Stages) == 0 {
		return ErrTemplateNotReady
	}
	set, err := stages.StageSet(ctx, &target, nil)
	if err != nil {
		return err
	}
	if set.OwnerType != "space" {
		return domain.ErrInvalid
	}
	current, err := stages.Choices(ctx, set.ID)
	if err != nil {
		return err
	}
	schemas := tx.Attributes().Schemas()
	policy, err := DecodeStagePolicy(schemas, set.Settings, set.OwnerDefaults)
	if err != nil {
		return err
	}
	body := bodies[0]
	if err := body.Body.preparePhaseSidebars(set.Subspace); err != nil {
		return err
	}
	subjects, err := a.retireCallouts(ctx, target)
	if err != nil {
		return err
	}
	var flow templateFlow
	if err := flow.write(ctx, tx, set, policy, current, body); err != nil {
		return err
	}
	subjects = append(subjects, flow.reflowed...)
	subtrees := flow.reflowed
	if a.add {
		copied, err := appendSpaceTemplatePosts(ctx, graph, VerdictActor(ctx), a.template, body, flow.destinations, flow.order[0], a.result, a.documents, a.staged)
		if err != nil {
			return err
		}
		subjects = append(subjects, copied...)
		subtrees = append(subtrees, copied...)
	}
	return enqueueEntityChanged(ctx, tx, target, subjects, subtrees)
}

// retireCallouts retires the space's callouts when the application replaces them, and answers them.
func (a templateApplication) retireCallouts(ctx context.Context, target uuid.UUID) ([]uuid.UUID, error) {
	if !a.retire {
		return nil, nil
	}
	children, err := a.tx.Posts().PostChildren(ctx, target)
	if err != nil {
		return nil, err
	}
	ids := postPlacementIDs(children)
	return ids, RetireOwnedContent(ctx, a.tx, ids...)
}

type templateFlow struct {
	order        []uuid.UUID
	reflowed     []uuid.UUID
	destinations map[string]uuid.UUID
}

func (f *templateFlow) write(ctx context.Context, tx Transaction, set StageWriteSet, policy StagePolicy, current []ChoiceWriteValue, source SourceSpace) error {
	schemas := tx.Attributes().Schemas()
	incoming := source.Body.Stages
	f.destinations = make(map[string]uuid.UUID, len(incoming))
	var changes stageChoicePatch
	fold := cases.Fold()
	available := make(map[string][]ChoiceWriteValue, len(current))
	fixed := make(map[uuid.UUID]bool)
	unmatched := make(map[uuid.UUID]struct{})
	for i, stage := range current {
		protected, err := stageProtected(policy, i, stage)
		if err != nil {
			return err
		}
		name := fold.String(strings.TrimSpace(stage.Value))
		available[name] = append(available[name], stage)
		if protected {
			fixed[stage.ID] = true
			f.order = append(f.order, stage.ID)
		} else {
			unmatched[stage.ID] = struct{}{}
		}
	}
	for _, source := range incoming {
		name := fold.String(strings.TrimSpace(source.Value))
		if name == "" {
			return domain.ErrInvalid
		}
		candidates := available[name]
		stage := ChoiceWriteValue{ChoiceInput: source}
		edits := &changes.inserts
		var previous json.RawMessage
		if len(candidates) == 0 {
			stage.ID = uuid.Must(uuid.NewV7())
		} else {
			stage = candidates[0]
			previous = stage.Settings
			available[name] = candidates[1:]
			edits = &changes.updates
		}
		var next map[string]json.RawMessage
		if err := json.Unmarshal(source.Settings, &next); err != nil {
			return err
		}
		delete(next, "protected")
		if fixed[stage.ID] {
			var kept map[string]json.RawMessage
			if err := json.Unmarshal(previous, &kept); err != nil {
				return err
			}
			delete(kept, "sidebar")
			maps.DeleteFunc(next, func(key string, _ json.RawMessage) bool { return key != "sidebar" })
			next = maps.Collect(maps.All(next))
			maps.Copy(next, kept)
		} else {
			stage.Description = source.Description
			f.order = append(f.order, stage.ID)
		}
		// Both maps contain only values decoded from valid JSON above.
		raw, _ := json.Marshal(next)
		settings, err := schemas.Normalize("core", "stage", raw)
		if err != nil {
			return err
		}
		stage.Settings = settings
		*edits = append(*edits, stage)
		f.destinations[source.Value] = stage.ID
		delete(unmatched, stage.ID)
	}
	if err := checkStageCapacity(policy, len(current), len(f.order)); err != nil {
		return err
	}
	if len(f.order) == 0 {
		return domain.ErrInvalid
	}
	changes.order = f.order
	changes.reflow = f.order[0]
	changes.removed = slices.Collect(maps.Keys(unmatched))
	sortUUIDs(changes.removed)
	repo := tx.Stages()
	if err := changes.write(ctx, repo, set); err != nil {
		return err
	}
	f.reflowed = changes.reflowed
	if !set.Subspace {
		return repo.Touch(ctx, set.Owner)
	}
	// The first phase may be protected and absent from the source template.
	phases := slices.Concat(changes.updates, changes.inserts, current)
	first := slices.IndexFunc(phases, func(phase ChoiceWriteValue) bool { return phase.ID == f.order[0] })
	if first < 0 {
		return domain.ErrInvalid
	}
	return writeStageSidebar(ctx, tx, set.Owner, phases[first].Settings)
}
