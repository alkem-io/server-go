package resolver

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
)

func (r *mutationResolver) VerifyAttestation(ctx context.Context, id uuid.UUID) (*model.Attestation, error) {
	verified, err := r.Svc.Document.VerifyAttestation(ctx, id)
	if err != nil {
		return nil, err
	}
	return readAttestation(verified), nil
}

func (r *mutationResolver) CompleteSignature(ctx context.Context, attestation uuid.UUID) (*model.Attestation, error) {
	completed, err := r.Svc.Document.CompleteSignature(ctx, attestation)
	if err != nil || completed == nil {
		return nil, err
	}
	return readAttestation(*completed), nil
}

func (r *mutationResolver) RequestSignature(ctx context.Context, subject uuid.UUID) (*model.SignatureSession, error) {
	session, err := r.Svc.Document.RequestSignature(ctx, subject)
	if err != nil {
		return nil, err
	}
	return &model.SignatureSession{Attestation: readAttestation(session.Attestation), Preview: documentFile(&session.Preview),
		RedirectURL: &session.RedirectURL, ExpiresAt: session.ExpiresAt}, nil
}
