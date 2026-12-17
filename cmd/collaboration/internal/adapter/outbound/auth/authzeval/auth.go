// Package authzeval asks Core for each participant's document privileges.
package authzeval

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/sony/gobreaker/v2"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	corehttp "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type Adapter struct {
	core    *corehttp.FileCoreClient
	breaker *gobreaker.CircuitBreaker[bool]
}

func New(core *corehttp.FileCoreClient, failures int, timeout time.Duration, halfOpen uint32) *Adapter {
	return &Adapter{core: core, breaker: gobreaker.NewCircuitBreaker[bool](gobreaker.Settings{
		Name: "core-authorization", Timeout: timeout, MaxRequests: halfOpen,
		ReadyToTrip: func(c gobreaker.Counts) bool { return int(c.ConsecutiveFailures) >= failures },
	})}
}

func (a *Adapter) Evaluate(ctx context.Context, identity model.Identity, id model.DocumentID, privilege model.Privilege) (model.AuthDecision, error) {
	if identity.ActorID == nil {
		return model.AuthDecision{}, fmt.Errorf("missing gateway actor for Core authorization")
	}
	actor := entity.ActorOrAnonymous(*identity.ActorID)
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
		return a.core.EntityPrivilegeAs(ctx, document, grant, actor)
	})
	return model.AuthDecision{Allowed: allowed}, err
}

func (a *Adapter) PlaceFiles(ctx context.Context, document, actor uuid.UUID, files []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	return a.core.PlaceCollaborationFiles(ctx, document, actor, files)
}

func (a *Adapter) LiveAccess(ctx context.Context, req domain.LiveAccessRequest) (map[domain.LiveAccessPair]domain.LiveAccessLevel, error) {
	var levels map[domain.LiveAccessPair]domain.LiveAccessLevel
	_, err := a.breaker.Execute(func() (bool, error) {
		var err error
		levels, err = a.core.LiveAccess(ctx, req)
		return false, err
	})
	return levels, err
}
