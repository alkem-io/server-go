package app

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

// FileAuthzCheckRequest is /internal/authz/file: the file verdict and nothing else (files are not entities; one
// route per kind), READ of the bytes, plus the exact-owner check when an occurrence is named. The
// actor is the forwarded credential's, or the stated actor a trusted cluster caller names (the WOPI routes);
// never both.
type FileAuthzCheckRequest struct {
	File       uuid.UUID          `json:"file"`
	Occurrence *FileAccessRequest `json:"occurrence,omitempty"`
	Actor      *uuid.UUID         `json:"actor,omitempty"`
}

func (r *FileAuthzCheckRequest) UnmarshalJSON(data []byte) error {
	type wire FileAuthzCheckRequest
	var value wire
	if _, err := DecodeStrictJSON(data, &value, "file", "occurrence", "actor"); err != nil {
		return err
	}
	*r = FileAuthzCheckRequest(value)
	return nil
}

// EntityAuthzCheckRequest is /internal/authz/entity: one privilege on one entity for the stated actor, which is required
// (callers state the actor: WOPI and collaboration's authzeval; a call that lost its actor is refused, never anonymous).
type EntityAuthzCheckRequest struct {
	Entity    uuid.UUID `json:"entity"`
	Privilege string    `json:"privilege"`
	Actor     uuid.UUID `json:"actor"`
}

func (r *EntityAuthzCheckRequest) UnmarshalJSON(data []byte) error {
	type wire EntityAuthzCheckRequest
	var value wire
	if _, err := DecodeStrictJSON(data, &value, "entity", "privilege", "actor"); err != nil {
		return err
	}
	*r = EntityAuthzCheckRequest(value)
	return nil
}

type EntityAuthzCheckService struct {
	Guard Guard
}

func (s *EntityAuthzCheckService) Check(ctx context.Context, request EntityAuthzCheckRequest) (bool, error) {
	privilege, err := credential.ParsePrivilege(request.Privilege)
	if request.Entity == uuid.Nil || err != nil || request.Actor == uuid.Nil {
		return false, domain.ErrInvalid
	}
	return s.Guard.CheckPrivilege(WithActor(ctx, ActorContext{Requester: request.Actor, Effective: request.Actor}), request.Actor, request.Entity, privilege)
}
