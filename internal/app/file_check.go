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
	// Read runs the one verdict statement with the actor binding in the same trip and no transaction frame
	// (Store.WithQueryRead). Nil reads it in an ordinary read transaction.
	Read func(context.Context, func(context.Context) error) error
}

func (s *EntityAuthzCheckService) Check(ctx context.Context, request EntityAuthzCheckRequest) (allowed bool, err error) {
	if request.Entity == uuid.Nil || request.Privilege == "" || request.Actor == uuid.Nil {
		return false, domain.ErrInvalid
	}
	ctx = WithActor(ctx, ActorContext{Requester: request.Actor, Effective: request.Actor})
	if s.Read == nil {
		return s.verdict(ctx, request)
	}
	err = s.Read(context.WithValue(ctx, SingleStatementReadKey{}, true), func(ctx context.Context) (err error) {
		allowed, err = s.verdict(ctx, request)
		return err
	})
	return allowed, err
}

func (s *EntityAuthzCheckService) verdict(ctx context.Context, request EntityAuthzCheckRequest) (bool, error) {
	privilege, err := credential.ParsePrivilege(request.Privilege)
	if err != nil {
		// No one holds a privilege the schema does not declare. The verdict still binds the stated actor, asked with no
		// declared question, so the denial comes from the same evaluation as any other.
		_, err = s.Guard.CheckPrivileges(ctx, request.Actor, []uuid.UUID{request.Entity}, nil)
		return false, err
	}
	return s.Guard.CheckPrivilege(ctx, request.Actor, request.Entity, privilege)
}
