package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

var ErrApplicationAnswerRequired = errors.New("a required application answer is missing")

// Apply submits the current form under the subject's APPLY verdict. The bound
// identity already proves that the requester can act for the effective actor.
func (s *MembershipService) Apply(ctx context.Context, actor, target uuid.UUID, answers json.RawMessage) (*RespondResult, error) {
	caller := ActorFrom(ctx)
	if err := writer(ctx); err != nil || caller.Effective != actor {
		return nil, domain.ErrForbidden
	}
	var id uuid.UUID
	err := s.Repo.WithMembership(ctx, func(ctx context.Context, tx MembershipTx) error {
		if err := requireDecisions(ctx, tx, []AuthorizationDemand{{target, "APPLY"}}); err != nil {
			return err
		}
		resource, err := tx.MembershipResource(ctx, target)
		if err != nil {
			return err
		}
		form, err := tx.ApplicationForm(ctx, target, actor)
		if errors.Is(err, domain.ErrNotFound) {
			return domain.ErrForbidden
		}
		if err != nil {
			return err
		}
		addresses, err := tx.InviteTargets(ctx, resource, []uuid.UUID{actor}, nil)
		if err != nil {
			return err
		}
		if err := admitApplication(ctx, tx, resource, actor, addresses[0]); err != nil {
			return err
		}
		snapshot, err := matchApplicationAnswers(tx, form, answers)
		if err != nil {
			return err
		}
		id = uuid.Must(uuid.NewV7())
		roles := []string{resource.EntryRole}
		if err := tx.CreateRequest(ctx, NewMembershipRequest{
			ID: id, Resource: target, Author: caller.Requester, Actor: &actor,
			Kind: "membership_application", Roles: roles, Answers: snapshot,
		}); err != nil {
			return err
		}
		fact, err := membershipFact(ctx, tx, "membership.requested.v1", target, roles,
			map[string]uuid.UUID{"effective": actor, "requester": caller.Requester},
			map[string]any{"request_id": id, "direction": "inbound", "language": nil})
		if err != nil {
			return err
		}
		return tx.Enqueue(ctx, fact)
	})
	if err != nil {
		return nil, err
	}
	return &RespondResult{Request: id, Resource: target}, nil
}

func admitApplication(ctx context.Context, tx MembershipTx, res MembershipResource, actor uuid.UUID, status InviteTarget) error {
	if status.Applied || status.Invited || status.Member {
		return fmt.Errorf("actor already has membership or an open request: %w", domain.ErrConflict)
	}
	if err := AdmitMembershipGrants(ctx, tx, actor, uuid.Nil, res.EntryRole, MembershipPlacement{res.ID, "apply"}); err != nil {
		return err
	}
	if res.ParentType != "space" || status.ParentMember {
		return nil
	}
	_, err := tx.MissingAncestors(ctx, res.ID, actor, res.EntryRole, true)
	return err
}

type ApplicationForm struct {
	Value            json.RawMessage
	MessageMaxLength int32
}

type applicationQuestionKey struct {
	Question  string  `json:"question"`
	SortOrder float64 `json:"sort_order"`
}

type applicationAnswer struct {
	applicationQuestionKey
	Value string `json:"value"`
}

type applicationQuestion struct {
	applicationQuestionKey
	Required  bool `json:"required"`
	MaxLength int  `json:"max_length"`
}

func matchApplicationAnswers(tx MembershipTx, form ApplicationForm, submitted json.RawMessage) (json.RawMessage, error) {
	answerJSON, err := tx.ValidateApplicationAnswers(submitted)
	if err != nil {
		return nil, &ValidationError{Message: "answers: expected an array of question, sort_order and value", Cause: err}
	}
	var answers []applicationAnswer
	if err := json.Unmarshal(answerJSON, &answers); err != nil {
		return nil, err
	}
	var current struct {
		Questions []applicationQuestion `json:"questions"`
	}
	if form.Value != nil {
		if err := json.Unmarshal(form.Value, &current); err != nil {
			return nil, fmt.Errorf("application form: %w", err)
		}
	}
	if form.MessageMaxLength > 0 && len(current.Questions) == 0 && len(answers) == 1 && answers[0].SortOrder == 0 {
		if utf8.RuneCountInString(answers[0].Value) > int(form.MessageMaxLength) {
			return nil, applicationAnswerError(0, "value", "message exceeds the configured maximum length")
		}
		return answerJSON, nil
	}
	if err := validateCurrentAnswers(current.Questions, answers); err != nil {
		return nil, err
	}
	slices.SortFunc(answers, func(a, b applicationAnswer) int {
		if order := cmp.Compare(a.SortOrder, b.SortOrder); order != 0 {
			return order
		}
		return cmp.Compare(a.Question, b.Question)
	})
	return json.Marshal(answers)
}

func validateCurrentAnswers(questions []applicationQuestion, answers []applicationAnswer) error {
	positions := make(map[applicationQuestionKey]int, len(answers))
	for i, answer := range answers {
		if _, duplicate := positions[answer.applicationQuestionKey]; duplicate {
			return applicationAnswerError(i, "question", "duplicate answer")
		}
		positions[answer.applicationQuestionKey] = i
	}
	matched := make([]bool, len(answers))
	for i, question := range questions {
		position, present := positions[question.applicationQuestionKey]
		if !present {
			if question.Required {
				return &ValidationError{Message: fmt.Sprintf("applicationForm.questions[%d]", i), Cause: errors.Join(ErrApplicationAnswerRequired, domain.ErrInvalid)}
			}
			continue
		}
		matched[position] = true
		value := answers[position].Value
		if question.Required && strings.TrimSpace(value) == "" {
			return &ValidationError{Message: fmt.Sprintf("answers[%d].value", position), Cause: errors.Join(ErrApplicationAnswerRequired, domain.ErrInvalid)}
		}
		if utf8.RuneCountInString(value) > question.MaxLength {
			return applicationAnswerError(position, "value", "answer exceeds the current maximum length")
		}
	}
	for i, exists := range matched {
		if !exists {
			return applicationAnswerError(i, "question", "question and sort_order must match the current form")
		}
	}
	return nil
}

func applicationAnswerError(i int, field, message string) error {
	return &ValidationError{Message: fmt.Sprintf("answers[%d].%s: %s", i, field, message), Cause: domain.ErrInvalid}
}
