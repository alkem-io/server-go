package resolver

import (
	"context"
	"encoding/hex"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
)

// attestation serves a stored attestation; its claims are never read.
func attestation(a app.Attestation) *model.Attestation {
	result := &model.Attestation{ID: a.ID, Kind: a.Kind, Format: a.Format, Status: a.Status, IssuedAt: a.IssuedAt,
		ExpiresAt: a.ExpiresAt, VerifiedAt: a.VerifiedAt, PayloadFile: documentFile(a.Payload), IssuerExternal: a.IssuerExternal,
		Verification: a.Verification} // a NULL column is a nil RawMessage, served as null
	if a.SubjectHash != nil {
		hash := hex.EncodeToString(a.SubjectHash)
		result.SubjectHash = &hash
	}
	return result
}

// readAttestation is an attestation a signing mutation answers: its subject and issuer as the caller may read them.
func readAttestation(a app.Attestation) *model.Attestation {
	result := attestation(a)
	result.SubjectID, result.IssuerID = &a.Subject, a.Issuer
	return result
}

func (r *Resolver) Attestation() generated.AttestationResolver { return &attestationResolver{r} }

type attestationResolver struct{ *Resolver }

// Subject is the subject as node(id) answers it: each mutation that serves it answers only to a READ holder.
func (r *attestationResolver) Subject(ctx context.Context, obj *model.Attestation) (model.Node, error) {
	if obj.SubjectID == nil {
		return obj.Subject, nil
	}
	return (&queryResolver{r.Resolver}).Node(ctx, *obj.SubjectID)
}

func (r *attestationResolver) Issuer(ctx context.Context, obj *model.Attestation) (model.Actor, error) {
	if obj.IssuerID == nil {
		return obj.Issuer, nil
	}
	return reread(ctx, r.Svc, *obj.IssuerID, func(n *app.NodeHeader, headers map[uuid.UUID]*app.NodeHeader) (model.Actor, error) {
		return bootActor(n, headers), nil
	})
}
