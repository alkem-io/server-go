package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

type PostPlacementRow struct {
	ID    uuid.UUID
	Stage *uuid.UUID
}

func postPlacementIDs(rows []PostPlacementRow) []uuid.UUID {
	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	return ids
}

type PostRetirementNode struct {
	ID    uuid.UUID
	Type  string
	Depth int32
}

var (
	ErrPostFormTransfer          = errors.New("a callout with a Form cannot be transferred")
	ErrPostTransferIneligible    = errors.New("this post cannot be transferred to another space")
	ErrOfficeDocumentsNotAllowed = errors.New("the destination space does not allow Office documents")
)

type PostMove struct {
	From, To   *PostStage
	FromParent *uuid.UUID
}

type PostMoveFields struct{ From, To bool }

var formResponseDeleteOwners = []string{"content-full-access", "support"}

func (s *PostService) Delete(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	var parent uuid.UUID
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		state, err := authorizePostDeletion(ctx, tx, id)
		if err != nil {
			return err
		}
		parent = state.Parent
		if err := RetireOwnedContent(ctx, tx, id); err != nil {
			return err
		}
		if err := EntityChanged(ctx, tx, id); err != nil { // the projection removes the entries under the tombstone
			return err
		}
		if err := tx.Stages().Touch(ctx, parent); err != nil {
			return err
		}
		if state.Kind != "form_response" {
			return tx.Audit().Append(ctx, &audit.Write{Category: "entity_tombstoned", Action: "deletePost", SubjectID: &id,
				InitiatorRole: audit.InitiatorSelf, Outcome: audit.OutcomeCommitted})
		}
		// A form response is recorded only when an owning platform role moderated it, never its submitter's withdrawal.
		role, err := tx.Audit().AuthorisingRole(ctx, &state.Author, formResponseDeleteOwners...)
		if err != nil || role == "" {
			return err
		}
		payload, _ := json.Marshal(map[string]uuid.UUID{"formId": parent})
		return tx.Audit().Append(ctx, &audit.Write{Category: "platform_resource", Action: "delete_form_response", SubjectID: &id,
			InitiatorRole: role, Outcome: "resource_deleted", Payload: payload})
	})
	return parent, err
}

func authorizePostDeletion(ctx context.Context, tx Transaction, id uuid.UUID) (*PostWriteState, error) {
	if err := writer(ctx); err != nil {
		return nil, err
	}
	state, err := tx.Posts().State(ctx, VerdictActor(ctx), id)
	if err != nil {
		return nil, err
	}
	readable := slices.Contains(state.Privileges, "READ")
	if state.Kind == "form_response" && state.Author != VerdictActor(ctx) && state.Space != nil {
		// Moderation is bound to the collaboration's CREATE.
		err := requireDemands(ctx, tx.Stages(), *state.Space, "CREATE")
		if !readable && errors.Is(err, domain.ErrForbidden) {
			return nil, domain.ErrNotFound
		}
		return state, err
	}
	if !readable {
		return nil, domain.ErrNotFound
	}
	if !slices.Contains(state.Privileges, "DELETE") {
		return nil, domain.ErrForbidden
	}
	return state, nil
}

func RetireOwnedContent(ctx context.Context, tx Transaction, ids ...uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	tree, err := tx.Posts().RetirementTree(ctx, ids...)
	if err != nil {
		return err
	}
	return retireContentInTx(ctx, tx, tree, RemoveDocument)
}

func retireContentInTx(ctx context.Context, tx Transaction, tree []PostRetirementNode, mode DocumentRemoval) error {
	var documents []uuid.UUID
	retired := make([]PostRetirementNode, 0, len(tree))
	for _, node := range tree {
		switch node.Type {
		case "document":
			documents = append(documents, node.ID)
		case "post", "room", "space", "template", "innovation_pack", "innovation_hub", "knowledge_base":
			retired = append(retired, node)
		default:
			return domain.ErrInvalid
		}
	}
	if err := retireDocuments(ctx, tx, documents, mode); err != nil {
		return err
	}
	return tx.Posts().Tombstone(ctx, retired)
}

//nolint:gocyclo // one ordered transaction admits the move, builds selected stage results and applies the placement.
func (s *PostService) Move(ctx context.Context, id uuid.UUID, parent, stage *uuid.UUID, fields PostMoveFields) (PostMove, error) {
	var result PostMove
	if parent == nil && stage == nil || parent != nil && *parent == id {
		return result, domain.ErrInvalid
	}
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if err := writer(ctx); err != nil {
			return err
		}
		state, err := tx.Posts().State(ctx, VerdictActor(ctx), id, "READ")
		if err != nil {
			return err
		}
		destination := *cmp.Or(parent, &state.Parent)
		placement, destinationRoot, choices, err := postMovePlacement(ctx, tx, state, destination, stage)
		if err != nil {
			return err
		}
		reparented := destination != state.Parent
		unchangedStage := sameStage(placement, state.Stage)
		if fields.From {
			result.From, err = mutationStage(ctx, tx.Stages(), state.Stage, choices)
			if err != nil {
				return err
			}
		}
		if fields.To {
			if fields.From && unchangedStage {
				result.To = result.From
			} else {
				result.To, err = mutationStage(ctx, tx.Stages(), placement, choices)
				if err != nil {
					return err
				}
			}
		}
		if !reparented && unchangedStage {
			return nil
		}
		if err := tx.Posts().Move(ctx, id, destination, placement, destinationRoot, reparented); err != nil {
			return err
		}
		if reparented {
			result.FromParent = postParent(state)
			if _, err := MovePostDocumentFiles(ctx, tx, id); err != nil {
				return err
			}
		}
		return tx.Stages().Touch(ctx, state.Parent)
	})
	return result, err
}

func postMovePlacement(ctx context.Context, tx Transaction, state *PostWriteState, destination uuid.UUID, stage *uuid.UUID) (*uuid.UUID, *uuid.UUID, []ChoiceWriteValue, error) {
	if !slices.Contains(state.Privileges, "READ") {
		return nil, nil, nil, domain.ErrNotFound
	}
	if state.Kind == "form_response" {
		return nil, nil, nil, domain.ErrInvalid
	}
	stages := tx.Stages()
	var set uuid.UUID
	var destinationRoot, current *uuid.UUID
	var from *PostStage
	if destination == state.Parent {
		var err error
		set, err = authorizeStageMove(ctx, stages, state)
		if err != nil || stage == nil {
			return state.Stage, nil, nil, err
		}
	} else {
		target, err := tx.PostCreation().PlacementTarget(ctx, destination, postCreationGate(state.Kind, state.BoardFraming))
		if err != nil {
			return nil, nil, nil, err
		}
		destinationRoot, err = admitReparent(ctx, tx, state, destination, target)
		if err != nil {
			return nil, nil, nil, err
		}
		if stage == nil && !postNeedsStage(target.Type, target.Kind, state.Kind) {
			return nil, destinationRoot, nil, nil
		}
		placement, err := stages.Placement(ctx, destination)
		if err != nil {
			return nil, nil, nil, err
		}
		set, current = placement.Set, placement.Current
		if from, err = mutationStage(ctx, stages, state.Stage, nil); err != nil {
			return nil, nil, nil, err
		}
	}
	choices, err := stages.Choices(ctx, set)
	if err != nil {
		return nil, nil, nil, err
	}
	// A reparented post without a chosen phase keeps the destination's phase of its own phase's name, case-insensitively
	// (empty without one), else takes the destination's current phase, else the first (legacy classification.service.ts:198-224,
	// resolveDefaultTags :217-221 with resolveDefaultSelectedValue).
	name := cmp.Or(from, &PostStage{}).Name
	if i := slices.IndexFunc(choices, func(c ChoiceWriteValue) bool { return strings.EqualFold(c.Value, name) }); i >= 0 {
		stage = cmp.Or(stage, &choices[i].ID)
	}
	choice := postStageChoice(choices, cmp.Or(stage, current))
	if choice == nil {
		return nil, nil, nil, domain.ErrInvalid
	}
	return &choice.ID, destinationRoot, choices, nil
}

func authorizeStageMove(ctx context.Context, r StageWriteRepository, state *PostWriteState) (uuid.UUID, error) {
	if state.Authoring {
		return uuid.Nil, domain.ErrInvalid
	}
	placement, err := r.Placement(ctx, state.Parent)
	if err != nil {
		return uuid.Nil, err
	}
	if placement.Target == "stage_owner" {
		return placement.Set, requireDemands(ctx, r, placement.Owner, placement.Requires)
	}
	return placement.Set, requireVisiblePostAction(ctx, r, AuthorizationDemand{state.ID, AuthorizationPrivilege(placement.Requires)})
}

// A local reparent stays inside one space. A transfer between spaces takes the transfer path instead.
func admitReparent(ctx context.Context, tx Transaction, state *PostWriteState, destination uuid.UUID, target *PostCreationParent) (*uuid.UUID, error) {
	creation := tx.PostCreation()
	from, errFrom := moveContainer(ctx, tx, state.Space, state.Parent)
	to, errTo := moveContainer(ctx, tx, target.Space, destination)
	if err := errors.Join(errFrom, errTo); err != nil {
		return nil, err
	}
	if from != to {
		return admitPostTransfer(ctx, tx, state, destination, target)
	}
	if state.Authoring {
		return nil, domain.ErrInvalid
	}
	if err := admitLocalReparent(ctx, creation, state, destination, target.Operation); err != nil {
		return nil, err
	}
	if target.Type != state.ParentType || target.Type == "knowledge_base" && cmp.Or(state.BoardFraming, state.Kind) == "form" {
		return nil, domain.ErrInvalid
	}
	if target.Type != "post" {
		return nil, nil
	}
	if err := admitResponse(ctx, creation, destination, target, state.Kind, "", state.Author, true); err != nil {
		return nil, err
	}
	if state.Kind == "document" {
		if err := AdmitPostResponseDocument(target.AllowedResponseTypes, target.responsePolicy(false), state.ResponseDocumentType); err != nil {
			return nil, err
		}
	}
	tree, err := tx.Posts().RetirementTree(ctx, state.ID)
	if err != nil {
		return nil, err
	}
	for _, child := range tree {
		if child.ID == destination {
			return nil, domain.ErrInvalid
		}
	}
	return nil, nil
}

func admitLocalReparent(ctx context.Context, auth BoundAuthorization, state *PostWriteState, destination uuid.UUID, create string) error {
	move := AuthorizationDemand{state.ID, "MOVE"}
	if state.ParentType == "post" {
		return requireVisiblePostAction(ctx, auth, move)
	}
	demands := []AuthorizationDemand{{destination, "READ"}, move}
	if create != "" {
		demands = append(demands, AuthorizationDemand{destination, AuthorizationPrivilege(create)})
	}
	if err := requireDecisions(ctx, auth, demands); err != nil {
		return err
	}
	if create == "" {
		return domain.ErrForbidden
	}
	return nil
}

// State already disclosed the source post, so this demand checks only the action.
func requireVisiblePostAction(ctx context.Context, auth BoundAuthorization, demand AuthorizationDemand) error {
	decisions, err := auth.EvaluateAuthorization(ctx, []AuthorizationDemand{demand}, false)
	if err != nil {
		return err
	}
	if len(decisions) != 1 || !decisions[0].Allowed {
		return domain.ErrForbidden
	}
	return nil
}

func admitPostTransfer(ctx context.Context, tx Transaction, state *PostWriteState, destination uuid.UUID, target *PostCreationParent) (*uuid.UUID, error) {
	if state.Space == nil || target.Type != "space" || target.RootSpace == nil {
		if err := requireDemands(ctx, tx.PostCreation(), destination); err != nil {
			return nil, err
		}
		return nil, ErrPostTransferIneligible
	}
	if err := requireDecisions(ctx, tx.PostCreation(), []AuthorizationDemand{
		{destination, "READ"}, {*state.Space, "READ"},
		{entity.PlatformID, "TRANSFER_RESOURCE_OFFER"}, {entity.PlatformID, "TRANSFER_RESOURCE_ACCEPT"},
	}); err != nil {
		return nil, err
	}
	if state.Authoring || state.ParentType == "post" || target.AuthoringScope != nil {
		return nil, ErrPostTransferIneligible
	}
	eligible, entitled, err := tx.Posts().TransferChecks(ctx, state.ID, destination)
	switch {
	case err != nil:
		return nil, err
	case !eligible && kind.PostContentProjection(state.Kind) == kind.ContentForm:
		return nil, ErrPostFormTransfer
	case !eligible:
		return nil, ErrPostTransferIneligible
	case !entitled:
		return nil, ErrOfficeDocumentsNotAllowed
	}
	return target.RootSpace, nil
}

// moveContainer is a parent's container for a move: its nearest Space, else the parent's own parent.
func moveContainer(ctx context.Context, tx Transaction, space *uuid.UUID, parent uuid.UUID) (uuid.UUID, error) {
	if space != nil {
		return *space, nil
	}
	ancestors, err := tx.Entities().FindAncestors(ctx, parent)
	container := uuid.Nil
	for _, ancestor := range ancestors {
		if ancestor.Depth == 1 {
			container = ancestor.ID
		}
	}
	return container, err
}

// postParent is a moved post's former parent when it is a Post (MovePostResult.fromParent); a category or Space has none.
func postParent(state *PostWriteState) *uuid.UUID {
	if state.ParentType == "post" {
		return &state.Parent
	}
	return nil
}

func sameStage(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func mutationStage(ctx context.Context, r StageWriteRepository, id *uuid.UUID, choices []ChoiceWriteValue) (*PostStage, error) {
	if id == nil {
		return nil, nil
	}
	choice := postStageChoice(choices, id)
	if choice == nil {
		set, err := r.StageSet(ctx, nil, id)
		if err != nil {
			return nil, err
		}
		stages, err := r.Choices(ctx, set.ID)
		if err != nil {
			return nil, err
		}
		choice = postStageChoice(stages, id)
		if choice == nil {
			return nil, domain.ErrNotFound
		}
	}
	return &PostStage{ID: choice.ID, Name: choice.Value, Description: choice.Description, SortOrder: int(choice.SortOrder)}, nil
}

func (s *PostService) ReorderPosts(ctx context.Context, parent uuid.UUID, ids []uuid.UUID) (uuid.UUID, error) {
	if _, duplicate := firstDuplicate(ids); duplicate {
		return uuid.Nil, domain.ErrInvalid
	}
	owner := parent
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if err := writer(ctx); err != nil {
			return err
		}
		selected, stage, err := authorizePostOrder(ctx, tx.Stages(), parent)
		if err != nil {
			return err
		}
		owner = selected
		children, err := tx.Posts().PostChildren(ctx, owner)
		if err != nil {
			return err
		}
		slots := make([]int, 0, len(ids))
		ordered := postPlacementIDs(children)
		for i, child := range children {
			if (stage == nil || sameStage(child.Stage, stage)) && slices.Contains(ids, child.ID) {
				slots = append(slots, i)
			}
		}
		if len(slots) != len(ids) {
			return domain.ErrNotFound
		}
		for i, slot := range slots {
			ordered[slot] = ids[i]
		}
		return tx.Posts().SetPostOrder(ctx, ordered)
	})
	return owner, err
}

func authorizePostOrder(ctx context.Context, r StageWriteRepository, parent uuid.UUID) (uuid.UUID, *uuid.UUID, error) {
	gate := "UPDATE"
	owner := parent
	var stage *uuid.UUID
	set, err := r.StageSet(ctx, nil, &parent)
	switch {
	case err == nil:
		owner, stage = set.Owner, &parent
	case errors.Is(err, domain.ErrNotFound):
		set, err = r.StageSet(ctx, &parent, nil)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return uuid.Nil, nil, err
		}
	default:
		return uuid.Nil, nil, err
	}
	if set.OwnerType == "post" {
		gate = "MOVE_TASK"
	}
	return owner, stage, requireDemands(ctx, r, owner, gate)
}
