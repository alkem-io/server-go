package app

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

var ErrTemplateNotReady = fmt.Errorf("TEMPLATE_NOT_READY: %w", domain.ErrInvalid)

type TemplateDefaultUnavailable struct {
	Slot string
	Err  error
}

func (e *TemplateDefaultUnavailable) Error() string {
	return fmt.Sprintf("DEFAULT_UNAVAILABLE %s: %v", e.Slot, e.Err)
}

func (e *TemplateDefaultUnavailable) Unwrap() error { return e.Err }

type TemplateUseState struct {
	Kind       AuthorizationEntityKind
	Readable   bool
	Ready      bool
	CapturedAt *time.Time
	Level      *int32
}

type TemplateDefaultSelection struct {
	Slot     string
	Template *uuid.UUID
}

type TemplateUseRepository interface {
	State(context.Context, uuid.UUID, uuid.UUID) (TemplateUseState, error)
	Default(context.Context, uuid.UUID, string, *uuid.UUID) (TemplateDefaultSelection, error)
}

func readTemplateUseState(ctx context.Context, tx TemplateUseRepository, actor, id uuid.UUID, expectedKind AuthorizationEntityKind) (TemplateUseState, error) {
	state, err := readTemplateState(ctx, tx, actor, id, expectedKind)
	if err == nil && !state.Ready {
		return TemplateUseState{}, ErrTemplateNotReady
	}
	return state, err
}

func readTemplateState(ctx context.Context, tx TemplateUseRepository, actor, id uuid.UUID, expectedKind AuthorizationEntityKind) (TemplateUseState, error) {
	state, err := tx.State(ctx, actor, id)
	if err != nil {
		return TemplateUseState{}, err
	}
	if !state.Readable {
		return TemplateUseState{}, domain.ErrNotFound
	}
	if expectedKind != "" && state.Kind != expectedKind {
		return TemplateUseState{}, domain.ErrInvalid
	}
	return state, nil
}
