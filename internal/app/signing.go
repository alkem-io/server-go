package app

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
)

// SigningGate is requestSignature's admission read.
type SigningGate struct {
	Signable, Contribute, TemplateBody, Entitled bool
	Bucket                                       uuid.UUID
	Identity                                     *uuid.UUID
}

// SigningStart is the one call that starts an admitted, recorded attempt.
type SigningStart struct {
	Attestation uuid.UUID `json:"attestation"`
	Bucket      uuid.UUID `json:"bucket"`
	Creator     uuid.UUID `json:"creator"`
	Signer      string    `json:"signer"` // the Cleverbase subject, not a UUID
	Page        string    `json:"page"`
}

// PDFSigningRefusal is the stored-PDF preflight refusal shared by File and Core.
type PDFSigningRefusal string

const (
	PDFCertifiedNoChanges    PDFSigningRefusal = "PDF_CERTIFIED_NO_CHANGES"
	PDFCosigningNotAvailable PDFSigningRefusal = "PDF_COSIGNING_NOT_AVAILABLE"
)

func (e PDFSigningRefusal) Error() string {
	if e == PDFCertifiedNoChanges {
		return "This PDF is certified to disallow changes and cannot be signed."
	}
	return "Co-signing an already signed document is not available yet."
}

func (PDFSigningRefusal) Unwrap() error { return ErrValidation }

// SigningJourney is its answer: the stored preview and the started journey's consent URL and deadline.
type SigningJourney struct {
	Preview     uuid.UUID `json:"preview"`
	Size        int64     `json:"size"`
	RedirectURL string    `json:"redirectUrl"`
	ExpiresAt   time.Time `json:"expiresAt"`
}

// SignatureSession is requestSignature's answer: the pending attestation, its preview and the consent URL.
type SignatureSession struct {
	Attestation Attestation
	Preview     DocumentFileFace
	RedirectURL string
	ExpiresAt   time.Time
}

// SignerIdentities reads the Cleverbase subject a journey must match, "" for none.
type SignerIdentities interface {
	CleverbaseSubject(ctx context.Context, identity uuid.UUID) (string, error)
}

// TrustCallTimeout bounds each call to the file container's signing routes; it is also a fresh attempt's deadline until
// its start lands.
const TrustCallTimeout = 30 * time.Second

// RequestSignature admits a signing attempt, records the pending attestation and has the file container store the document's PDF as its
// preview and start the gateway's journey on those bytes. Each refusal writes nothing; after a failed start
// the attempt has no journey and is over at its deadline.
func (s *DocumentService) RequestSignature(ctx context.Context, subject uuid.UUID) (SignatureSession, error) {
	gate, signer, err := s.admitSigning(ctx, subject)
	if err != nil {
		return SignatureSession{}, err
	}
	page, err := s.Page(ctx, subject)
	if err != nil {
		return SignatureSession{}, err
	}
	opened, _ := json.Marshal(struct { // a time always marshals
		Deadline time.Time `json:"deadline"`
	}{time.Now().Add(TrustCallTimeout)})
	id, issued, err := s.Signing.OpenSigningAttempt(ctx, subject, opened)
	if err != nil {
		return SignatureSession{}, err
	}
	actor := VerdictActor(ctx)
	journey, err := s.Trust.Start(ctx, subject, SigningStart{Attestation: id, Bucket: gate.Bucket, Creator: actor, Signer: signer, Page: page})
	if err != nil {
		RequestLogger(ctx).Warn("signing session could not be started", zap.Stringer("attestation_id", id), zap.Error(err))
		return SignatureSession{}, err
	}
	return SignatureSession{Attestation: Attestation{ID: id, Subject: subject, Kind: "trust.content_signature", Format: "pades",
		Status: "pending", Issuer: &actor, IssuedAt: issued}, Preview: DocumentFileFace{ID: journey.Preview, MIME: "application/pdf", Size: journey.Size},
		RedirectURL: journey.RedirectURL, ExpiresAt: journey.ExpiresAt}, nil
}

// admitSigning is the admission gate in its order, then the signer's Cleverbase subject; a refusal writes nothing.
func (s *DocumentService) admitSigning(ctx context.Context, subject uuid.UUID) (SigningGate, string, error) {
	gate, err := s.Signing.SigningGate(ctx, subject)
	switch {
	case err == nil && !gate.Signable:
		err = domain.ErrNotFound
	case err == nil && !gate.Contribute:
		err = domain.ErrForbidden
	case err == nil && gate.TemplateBody: // a template's document body is no signing subject
		err = &ValidationError{Message: "A template's document is not signed", Cause: ErrValidation}
	case err == nil && !gate.Entitled:
		err = domain.ErrEntitlement
	case err == nil && s.Trust == nil:
		err = fmt.Errorf("request signature: no file container: %w", domain.ErrUnavailable)
	}
	signer := ""
	if err == nil && gate.Identity != nil {
		signer, err = s.Identities.CleverbaseSubject(ctx, *gate.Identity)
	}
	if err == nil && signer == "" {
		err = &ValidationError{Message: "Link a Cleverbase identity before signing this memo", Cause: ErrValidation}
	}
	return gate, signer, err
}
