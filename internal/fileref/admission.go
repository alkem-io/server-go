package fileref

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type copyMode struct{}

// Automated marks a copy operation that removes and counts unavailable locators.
func Automated(ctx context.Context, removed *int) context.Context {
	return context.WithValue(ctx, copyMode{}, removed)
}

type UnavailableReference struct{ ID uuid.UUID }

func (e *UnavailableReference) Error() string {
	return fmt.Sprintf("cannot attach file reference %s", e.ID)
}
func (e *UnavailableReference) Unwrap() error { return domain.ErrInvalid }

func Reject(ctx context.Context, id uuid.UUID) error {
	if removed, ok := ctx.Value(copyMode{}).(*int); ok {
		if removed != nil {
			*removed++
		}
		return nil
	}
	return &UnavailableReference{ID: id}
}

// AsCopy applies the copy policy while preserving any caller's removal counter.
func AsCopy(ctx context.Context) context.Context {
	if _, ok := ctx.Value(copyMode{}).(*int); ok {
		return ctx
	}
	return Automated(ctx, nil)
}

// Strict marks submitted fields in an otherwise automated copy.
func Strict(ctx context.Context) context.Context {
	return context.WithValue(ctx, copyMode{}, false)
}
