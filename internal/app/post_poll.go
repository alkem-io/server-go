package app

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

type PollOptionWrite struct {
	ID        *uuid.UUID
	Value     string
	SortOrder *int
}

type pollWriteSettings struct {
	authoring bool
	Status    string
	Deadline  *time.Time
	Min, Max  int
	AllowAdd  bool `json:"allow_add"`
}

const pollEditedFact = "post.poll_edited.v1"

type pollWriteChange struct {
	changed, optionAdded bool
	affected             []uuid.UUID
}

// pollTransaction makes each option/vote/status edit use the same choice-set,
// verdict, and reconcile fact.
func (s *PostService) pollTransaction(ctx context.Context, id uuid.UUID, privilege, notice string,
	edit func(context.Context, StageWriteRepository, uuid.UUID, []ChoiceWriteValue, pollWriteSettings, map[string]any) (pollWriteChange, error)) error {
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		state, err := postWriteState(ctx, tx, id, "READ")
		if err != nil {
			return err
		}
		r := tx.Stages()
		set, raw, err := r.PollSet(ctx, id)
		if err != nil {
			return err
		}
		raw, err = s.Schemas.Normalize("attribute_type_settings", "core/poll_option", raw)
		if err != nil {
			return invalidCarrier("poll settings", err)
		}
		settings := pollWriteSettings{authoring: state.Authoring}
		var values map[string]any
		if err := json.Unmarshal(raw, &settings); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &values); err != nil {
			return err
		}
		gate := privilege
		if gate == "" {
			gate = "UPDATE"
			if settings.AllowAdd && !settings.authoring { // a template's options are its editors' to write
				gate = "CONTRIBUTE"
			}
		}
		if !slices.Contains(state.Privileges, gate) {
			return domain.ErrForbidden
		}
		options, err := r.Choices(ctx, set)
		if err != nil {
			return err
		}
		change, err := edit(ctx, r, set, options, settings, values)
		if err != nil || !change.changed {
			return err
		}
		if notice == "" || state.Authoring {
			return postChanged(ctx, tx, id)
		}
		return postPollNotice(ctx, tx, id, notice, change.affected, change.optionAdded)
	})
}

func (s *PostService) Vote(ctx context.Context, id uuid.UUID, ids []uuid.UUID) error {
	if _, duplicate := firstDuplicate(ids); duplicate {
		return domain.ErrInvalid
	}
	notice, privilege := "", "READ" // withdrawing one's own ballot asks READ, as a reaction's withdrawal does
	if len(ids) != 0 {
		notice, privilege = "post.poll_voted.v1", "CONTRIBUTE"
	}
	return s.pollTransaction(ctx, id, privilege, notice, func(ctx context.Context, r StageWriteRepository, _ uuid.UUID,
		options []ChoiceWriteValue, p pollWriteSettings, _ map[string]any) (pollWriteChange, error) {
		if p.Status != "open" || p.Deadline != nil && !time.Now().Before(*p.Deadline) {
			return pollWriteChange{}, domain.ErrInvalid
		}
		if len(ids) > 0 && (len(ids) < p.Min || p.Max > 0 && len(ids) > p.Max) {
			return pollWriteChange{}, domain.ErrInvalid
		}
		if !choiceSetContains(ids, options, func(option ChoiceWriteValue) uuid.UUID { return option.ID }) {
			return pollWriteChange{}, domain.ErrInvalid
		}
		changed, _, err := r.ReplaceActorChoices(ctx, id, "poll_option", ids)
		return pollWriteChange{changed: changed}, err
	})
}

func (s *PostService) AddPollOption(ctx context.Context, id uuid.UUID, value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return domain.ErrInvalid
	}
	return s.pollTransaction(ctx, id, "", pollEditedFact, func(ctx context.Context, r StageWriteRepository, set uuid.UUID,
		options []ChoiceWriteValue, p pollWriteSettings, _ map[string]any) (pollWriteChange, error) {
		if p.Status != "open" || slices.ContainsFunc(options, func(option ChoiceWriteValue) bool { return option.Value == value }) {
			return pollWriteChange{}, domain.ErrInvalid
		}
		var order int32
		if len(options) > 0 {
			order = options[len(options)-1].SortOrder
			if order == math.MaxInt32 {
				return pollWriteChange{}, domain.ErrInvalid
			}
			order++
		}
		return pollWriteChange{changed: true, optionAdded: true}, r.InsertChoice(ctx, set, ChoiceWriteValue{ID: uuid.Must(uuid.NewV7()), ChoiceInput: ChoiceInput{
			Value: value, SortOrder: order, Settings: json.RawMessage("{}"),
		}})
	})
}

func (s *PostService) UpdatePollOptions(ctx context.Context, id uuid.UUID, input []PollOptionWrite) error {
	if len(input) < kind.PollMinOptions {
		return domain.ErrInvalid
	}
	return s.pollTransaction(ctx, id, "UPDATE", pollEditedFact, func(ctx context.Context, r StageWriteRepository, set uuid.UUID,
		old []ChoiceWriteValue, p pollWriteSettings, _ map[string]any) (pollWriteChange, error) {
		if p.Status != "open" {
			return pollWriteChange{}, domain.ErrInvalid
		}
		edits, removed, vacate, err := planPollOptions(old, input)
		if err != nil {
			return pollWriteChange{}, err
		}
		var affected []uuid.UUID
		if len(removed) > 0 {
			affected, err = r.ClearVotes(ctx, removed)
			if err != nil {
				return pollWriteChange{}, err
			}
			if err := r.DeleteChoices(ctx, set, removed); err != nil {
				return pollWriteChange{}, err
			}
		}
		if len(vacate) > 0 {
			if err := r.VacateChoiceValues(ctx, set, vacate); err != nil {
				return pollWriteChange{}, err
			}
		}
		changed := !slices.EqualFunc(edits, old, func(edit pollOptionEdit, previous ChoiceWriteValue) bool {
			return !edit.rename && edit.choice.ID == previous.ID
		})
		ids := make([]uuid.UUID, len(edits))
		for i, edit := range edits {
			ids[i] = edit.choice.ID
			switch {
			case edit.create:
				err = r.InsertChoice(ctx, set, edit.choice)
			case edit.rename:
				err = r.UpdateChoice(ctx, edit.choice)
			}
			if err != nil {
				return pollWriteChange{}, err
			}
		}
		return pollWriteChange{changed: changed, affected: affected}, r.ReorderChoices(ctx, set, ids, nil)
	})
}

type pollOptionEdit struct {
	choice         ChoiceWriteValue
	create, rename bool
}

func planPollOptions(old []ChoiceWriteValue, input []PollOptionWrite) ([]pollOptionEdit, []uuid.UUID, []uuid.UUID, error) {
	remaining := make(map[uuid.UUID]ChoiceWriteValue, len(old))
	for _, option := range old {
		remaining[option.ID] = option
	}
	edits := make([]pollOptionEdit, len(input))
	names := make(map[string]bool, len(input))
	renamed := make(map[string]uuid.UUID)
	orders := make(map[int]bool, len(input))
	for i, option := range input {
		value := strings.TrimSpace(option.Value)
		order := i
		if option.SortOrder != nil {
			order = *option.SortOrder
		}
		if value == "" || names[value] || orders[order] || order < math.MinInt32 || order > math.MaxInt32 {
			return nil, nil, nil, domain.ErrInvalid
		}
		names[value], orders[order] = true, true
		current := ChoiceWriteValue{ChoiceInput: ChoiceInput{Settings: json.RawMessage("{}")}}
		if option.ID == nil {
			current.ID = uuid.Must(uuid.NewV7())
		} else {
			var ok bool
			current, ok = remaining[*option.ID]
			if !ok {
				return nil, nil, nil, domain.ErrInvalid
			}
			delete(remaining, *option.ID)
			if current.Value != value {
				renamed[current.Value] = current.ID
			}
		}
		edits[i] = pollOptionEdit{choice: current, create: option.ID == nil, rename: current.Value != value}
		edits[i].choice.Value, edits[i].choice.SortOrder = value, int32(order)
	}
	slices.SortStableFunc(edits, func(a, b pollOptionEdit) int {
		return cmp.Compare(a.choice.SortOrder, b.choice.SortOrder)
	})
	var vacate []uuid.UUID
	for value, id := range renamed {
		if names[value] {
			vacate = append(vacate, id)
		}
	}
	return edits, slices.Collect(maps.Keys(remaining)), vacate, nil
}

func (s *PostService) SetPollStatus(ctx context.Context, id uuid.UUID, event string) error {
	status := map[string]string{"open": "open", "close": "closed", "reopen": "open"}[event]
	if status == "" {
		return domain.ErrInvalid
	}
	return s.pollTransaction(ctx, id, "UPDATE", pollEditedFact, func(ctx context.Context, r StageWriteRepository, set uuid.UUID,
		_ []ChoiceWriteValue, p pollWriteSettings, values map[string]any) (pollWriteChange, error) {
		if p.Status == status {
			return pollWriteChange{}, nil
		}
		values["status"] = status
		raw, err := json.Marshal(values)
		if err != nil {
			return pollWriteChange{}, err
		}
		return pollWriteChange{changed: true}, r.SaveChoiceSettings(ctx, set, raw)
	})
}

func (s *PostService) React(ctx context.Context, id uuid.UUID, emoji *string) error {
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		privilege := "READ"
		if emoji != nil {
			privilege = "CONTRIBUTE"
		}
		state, err := postWriteState(ctx, tx, id, privilege)
		if err != nil {
			return err
		}
		r := tx.Stages()
		var ids []uuid.UUID
		if emoji != nil {
			if state.Status != "published" {
				return domain.ErrInvalid
			}
			user, err := r.ActingUser(ctx)
			if err != nil {
				return err
			}
			if !user {
				return domain.ErrForbidden
			}
			choice, err := r.Reaction(ctx, id, *emoji)
			if err != nil {
				return err
			}
			ids = []uuid.UUID{choice}
		}
		changed, fresh, err := r.ReplaceActorChoices(ctx, id, "reaction", ids)
		if err != nil || !changed {
			return err
		}
		if !fresh {
			return postChanged(ctx, tx, id)
		}
		event, err := notificationOutcome(ctx, "post.reaction_added.v1", id, nil, nil,
			map[string]any{"post_id": id, "reaction": *emoji})
		if err != nil {
			return err
		}
		return postChanged(ctx, tx, id, event)
	})
}

func postPollNotice(ctx context.Context, tx Transaction, id uuid.UUID, name string, affected []uuid.UUID, optionAdded bool) error {
	fields := map[string]any{"post_id": id}
	if optionAdded {
		fields["option_added"] = true
	}
	if len(affected) != 0 {
		fields["affected_actor_ids"] = affected
	}
	event, err := notificationOutcome(ctx, name, id, nil, nil, fields)
	if err != nil {
		return err
	}
	return postChanged(ctx, tx, id, event)
}

func postChanged(ctx context.Context, tx Transaction, id uuid.UUID, outcomes ...kind.OutboxEvent) error {
	if err := tx.Stages().Touch(ctx, id); err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{
		"post_id": id, "refs": map[string][]uuid.UUID{"subjects": {id}},
	})
	if err != nil {
		return err
	}
	return tx.Enqueue(ctx, append(outcomes, kind.OutboxEvent{Kind: "post.changed.v1", AggregateID: id, Payload: payload}))
}

// notificationOutcome stamps the same actor pair and refs on the committed producer facts.
func notificationOutcome(ctx context.Context, name string, subject uuid.UUID, relatedActors, relatedSubjects []uuid.UUID, fields map[string]any) (kind.OutboxEvent, error) {
	actor := ActorFrom(ctx)
	attribution := map[string]uuid.UUID{"effective": actor.Effective}
	if actor.Requester != actor.Effective {
		attribution["initiator"] = actor.Requester
	}
	stamped := AttributedActor(ctx)
	actors := knownActors(append(relatedActors, stamped, actor.Effective, actor.Requester))
	fields["actor_id"], fields["attribution"], fields["occurred_at"] = stamped, attribution, time.Now().UTC()
	fields["refs"] = map[string][]uuid.UUID{"actors": actors, "subjects": append([]uuid.UUID{subject}, relatedSubjects...)}
	data, err := json.Marshal(fields)
	return kind.OutboxEvent{Kind: name, AggregateID: subject, Payload: data}, err
}
