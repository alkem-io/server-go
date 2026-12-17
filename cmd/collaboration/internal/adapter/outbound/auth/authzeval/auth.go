// Package authzeval asks Core for each participant's document privileges.
package authzeval

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/sony/gobreaker/v2"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	corehttp "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type Adapter struct {
	core    *corehttp.FileCoreClient
	breaker *gobreaker.CircuitBreaker[bool]
}

// callerGone is a Core call that failed because the caller's own context ended.
// It says nothing about Core's health, so the breaker every admission shares
// does not count it.
type callerGone struct{ error }

func (e callerGone) Unwrap() error { return e.error }

func New(core *corehttp.FileCoreClient, failures int, timeout time.Duration, halfOpen uint32) *Adapter {
	return &Adapter{core: core, breaker: gobreaker.NewCircuitBreaker[bool](gobreaker.Settings{
		Name: "core-authorization", Timeout: timeout, MaxRequests: halfOpen,
		ReadyToTrip: func(c gobreaker.Counts) bool { return int(c.ConsecutiveFailures) >= failures },
		IsExcluded: func(err error) bool {
			var gone callerGone
			return errors.As(err, &gone)
		},
	})}
}

func (a *Adapter) Evaluate(ctx context.Context, identity model.Identity, id model.DocumentID, privilege model.Privilege) (model.AuthDecision, error) {
	if identity.ActorID == nil {
		return model.AuthDecision{}, fmt.Errorf("missing gateway actor for Core authorization")
	}
	actor := *identity.ActorID
	if actor == uuid.Nil {
		actor = entity.AnonymousActorID
	}
	document, err := uuid.Parse(string(id))
	if err != nil {
		return model.AuthDecision{}, nil
	}
	var grant string
	switch privilege {
	case model.PrivilegeRead:
		grant = "READ"
	case model.PrivilegeUpdateContent:
		grant = "UPDATE_CONTENT"
	default:
		return model.AuthDecision{}, fmt.Errorf("unsupported collaboration privilege %q", privilege)
	}
	allowed, err := a.breaker.Execute(func() (bool, error) {
		allowed, err := a.core.EntityPrivilegeAs(ctx, document, grant, actor)
		return allowed, excludeCallerCancellation(ctx, err)
	})
	return model.AuthDecision{Allowed: allowed}, err
}

func (a *Adapter) PlaceFiles(ctx context.Context, document, actor uuid.UUID, files []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	return a.core.PlaceCollaborationFiles(ctx, document, actor, files)
}

func (a *Adapter) LiveAccess(ctx context.Context, req app.LiveAccessRequest) (map[app.LiveAccessPair]app.LiveAccessLevel, error) {
	var levels map[app.LiveAccessPair]app.LiveAccessLevel
	_, err := a.breaker.Execute(func() (bool, error) {
		var err error
		levels, err = a.core.LiveAccess(ctx, req)
		return false, excludeCallerCancellation(ctx, err)
	})
	return levels, err
}

func excludeCallerCancellation(ctx context.Context, err error) error {
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return callerGone{err}
	}
	return err
}
