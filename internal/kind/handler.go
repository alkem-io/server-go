// Package kind is the ONLY place kind-specific behaviour may live. A registry
// row (post_kind.handler / attribute_type.options.handler) names a handler;
// the app service looks it up and calls it directly — no anonymous
// subscription, no `switch kind` anywhere else. Rows without a handler get
// Default. A row naming an unregistered handler fails startup (Verify).
package kind

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// Blueprint is the self-contained create input of a node (also the template
// serialisation). Handlers validate, export and instantiate it.
type Blueprint = json.RawMessage

// Node is the minimal view of a spine row handlers receive.
type Node struct {
	ID         uuid.UUID
	EntityType string
	ParentID   uuid.UUID
	Kind       string
	Data       json.RawMessage
}

// OutboxEvent is a reliable side effect a handler asks the app service to
// write in the same transaction (outbox, never inline).
type OutboxEvent struct {
	Kind        string
	AggregateID uuid.UUID
	Payload     json.RawMessage
}

// Tx is the transaction handle handlers use for structural writes; it is an
// interface so the kind package never imports the postgres adapter.
type Tx interface {
	Exec(ctx context.Context, sql string, args ...any) error
}

// Created is the full input to PostHandler.SideEffects after a factory operation.
// Receipt is the copy_subtree documents[] entry for this specific node; nil for
// non-factory intents. When non-nil, Receipt.ID must equal Node.ID.
type Created struct {
	Node      Node
	Blueprint Blueprint
	Receipt   *domain.ReceiptDocument
}

type Operation string

const (
	OperationCreate Operation = "create"
	OperationUpdate Operation = "update"
)

var ErrValidateOperands = errors.New("invalid post validation operation operands")

type PostEdit struct {
	Settings json.RawMessage
	Content  json.RawMessage
}
type ValidateResult struct {
	Blueprint Blueprint
	Edit      *PostEdit
}

type ValidateInput struct {
	Operation Operation
	Current   *Node
	Edit      *PostEdit
	Blueprint Blueprint
	Parent    *Node
	Options   json.RawMessage
	Copy      bool
}

type ExportInput struct {
	ResponseReaders string
	RollUp          bool
}

type ExportFields struct {
	ResponseRead string
	RollUp       *bool
}

// PostHandler is the fixed lifecycle of a post kind.
type PostHandler interface {
	// Validate checks a blueprint beyond its JSON schema.
	Validate(ctx context.Context, input ValidateInput) (ValidateResult, error)
	// BeforeCreate runs inside the creating transaction (e.g. create the
	// document row, reserve a collab doc id).
	BeforeCreate(ctx context.Context, tx Tx, n Node, bp Blueprint) error
	// SideEffects returns the reliable side effects to enqueue as outbox rows in the same tx.
	// For factory-created nodes Receipt carries the persisted mapping; nil for non-factory intents.
	// A non-nil Receipt for a factory document must not be silently skipped.
	SideEffects(ctx context.Context, c Created) ([]OutboxEvent, error)
	// Export projects kind-owned fields into the captured blueprint.
	Export(ExportInput) ExportFields
	// Upgrade migrates a blueprint written at an older version.
	Upgrade(ctx context.Context, bp Blueprint, fromVersion int) (Blueprint, error)
	// Resolve computes read-time content for computed kinds; nil otherwise.
	Resolve(ctx context.Context, n Node) (json.RawMessage, error)
}

// AttributeHandler is the fixed lifecycle of an attribute type that needs
// more than the generic switches (privileges/realtime/clone/indexed).
type AttributeHandler interface {
	Validate(ctx context.Context, value json.RawMessage) error
	// Derive returns fields computed from the value (nil = none).
	Derive(ctx context.Context, value json.RawMessage) (json.RawMessage, error)
	// Project returns the search/feed projection of the value (nil = none).
	Project(ctx context.Context, value json.RawMessage) (json.RawMessage, error)
}

// Default is the no-op behaviour for rows without a handler.
type Default struct{}

func (Default) Validate(_ context.Context, input ValidateInput) (ValidateResult, error) {
	return validatePostOperation(input, func(input ValidateInput) (Blueprint, error) { return input.Blueprint, nil })
}

func validatePostOperation(input ValidateInput, create func(ValidateInput) (Blueprint, error)) (ValidateResult, error) {
	if err := input.check(); err != nil {
		return ValidateResult{}, err
	}
	if input.Operation == OperationUpdate {
		return ValidateResult{Edit: input.Edit}, nil
	}
	blueprint, err := create(input)
	return ValidateResult{Blueprint: blueprint}, err
}

func (input ValidateInput) check() error {
	switch input.Operation {
	case OperationCreate:
		if input.Current == nil && input.Edit == nil && len(input.Blueprint) > 0 {
			return nil
		}
	case OperationUpdate:
		if input.Current != nil && input.Edit != nil && len(input.Blueprint) == 0 {
			return nil
		}
	}
	return ErrValidateOperands
}

func (Default) BeforeCreate(context.Context, Tx, Node, Blueprint) error           { return nil }
func (Default) SideEffects(context.Context, Created) ([]OutboxEvent, error)       { return nil, nil }
func (Default) Export(ExportInput) ExportFields                                   { return ExportFields{} }
func (Default) Upgrade(_ context.Context, bp Blueprint, _ int) (Blueprint, error) { return bp, nil }
func (Default) Resolve(context.Context, Node) (json.RawMessage, error)            { return nil, nil }

// DefaultAttribute is the no-op attribute behaviour.
type DefaultAttribute struct{}

func (DefaultAttribute) Validate(context.Context, json.RawMessage) error { return nil }
func (DefaultAttribute) Derive(context.Context, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}
func (DefaultAttribute) Project(context.Context, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}
