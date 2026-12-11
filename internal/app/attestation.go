package app

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

// Attestation is an attestation row as stored, as the signing paths serve it: never its claims.
type Attestation struct {
	ID, Subject                  uuid.UUID
	Kind, Format, Status         string
	SubjectHash                  []byte
	Issuer                       *uuid.UUID
	IssuerExternal, Verification json.RawMessage
	IssuedAt                     time.Time
	ExpiresAt, VerifiedAt        *time.Time
	Payload                      *DocumentFileFace
	Past                         bool   // the pending attempt's deadline has passed, by the database's clock
	Journey, JourneyReason       string // the pending attempt's journey as its session holds it, "" for none
}

// SigningRepository reads and writes the signing attempts.
type SigningRepository interface {
	Attestation(ctx context.Context, id uuid.UUID) (Attestation, error)
	RecordVerification(ctx context.Context, id uuid.UUID, verification json.RawMessage) (time.Time, error)
	SigningGate(ctx context.Context, subject uuid.UUID) (SigningGate, error)
	OpenSigningAttempt(ctx context.Context, subject uuid.UUID, session []byte) (uuid.UUID, time.Time, error)
	EndSigningAttempt(ctx context.Context, attempt SigningEnd) (ended bool, err error)
	OverdueSigningAttempts(ctx context.Context, after *OverdueAttempt) ([]OverdueAttempt, error)
}

// TrustGateway is cmd/file's two signing routes, one call per intent; unset, or no signer mounted there, is
// UNAVAILABLE.
type TrustGateway interface {
	Start(ctx context.Context, document uuid.UUID, start SigningStart) (SigningJourney, error)
	Verify(ctx context.Context, file uuid.UUID) (integrity bool, reasons []string, err error)
}

// VerifyAttestation has the trust gateway check a valid content signature's PDF and records its answer, VERIFIED or INVALID;
// nothing is recorded when it cannot answer (legacy memo.signing.service.ts:382-423).
func (s *DocumentService) VerifyAttestation(ctx context.Context, id uuid.UUID) (Attestation, error) {
	signature, err := s.Signing.Attestation(ctx, id)
	if err == nil && (signature.Kind != "trust.content_signature" || signature.Status != "valid" || signature.Payload == nil) {
		err = domain.ErrNotFound
	}
	if err != nil {
		return Attestation{}, err
	}
	if readable, err := s.Guard.CheckPrivilege(ctx, VerdictActor(ctx), signature.Subject, credential.PrivilegeRead()); err != nil || !readable {
		return Attestation{}, cmp.Or(err, domain.ErrForbidden)
	}
	if s.Trust == nil {
		return Attestation{}, fmt.Errorf("verify attestation: no file container: %w", domain.ErrUnavailable)
	}
	integrity, reasons, err := s.Trust.Verify(ctx, signature.Payload.ID)
	if err != nil {
		return Attestation{}, err
	}
	RequestLogger(ctx).Info("attestation verified", zap.Stringer("attestation_id", id), zap.Bool("integrity", integrity),
		zap.Strings("reasons", reasons)) // the reasons are logged, never served
	signature.Verification = json.RawMessage(`{"status":"INVALID"}`)
	if integrity {
		signature.Verification = json.RawMessage(`{"status":"VERIFIED"}`)
	}
	verified, err := s.Signing.RecordVerification(ctx, id, signature.Verification)
	signature.VerifiedAt = &verified
	return signature, err
}
