// Package authzeval asks Core for each participant's document privileges.
package authzeval

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	corehttp "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// Adapter asks Core on every call, under the caller's context.
type Adapter struct {
	core *corehttp.FileCoreClient
}

func New(core *corehttp.FileCoreClient) *Adapter {
	return &Adapter{core: core}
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
	allowed, err := a.core.EntityPrivilegeAs(ctx, document, grant, actor)
	return model.AuthDecision{Allowed: allowed}, err
}

func (a *Adapter) PlaceFiles(ctx context.Context, document, actor uuid.UUID, files []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	return a.core.PlaceCollaborationFiles(ctx, document, actor, files)
}

func (a *Adapter) LiveAccess(ctx context.Context, req domain.LiveAccessRequest, answered func(context.Context, map[domain.LiveAccessPair]domain.LiveAccessLevel)) error {
	return a.core.LiveAccessEach(ctx, req, answered)
}
