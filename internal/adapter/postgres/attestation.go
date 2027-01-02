package postgres

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// SigningSessionRow is a stored journey and the row it is stored in, whose id opens its sealed part.
type SigningSessionRow struct {
	ID      uuid.UUID
	Session []byte
}

// OpenSigningSession writes a new journey on its fresh pending attestation; false when the row is no such attempt.
func (s *Store) OpenSigningSession(ctx context.Context, attestation uuid.UUID, value []byte) (bool, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		n, err := bound.q.OpenSigningSession(ctx, sqlc.OpenSigningSessionParams{Session: value, ID: attestation})
		return n == 1, err
	})
}

// SigningSession reads a journey by its correlation id while it still holds the gateway's session.
func (s *Store) SigningSession(ctx context.Context, correlation string) (SigningSessionRow, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (SigningSessionRow, error) {
		row, err := bound.q.SigningSession(ctx, correlation)
		return SigningSessionRow(row), mapErr(err)
	})
}

// SigningSessionByState reads the live journey a provider callback's OAuth state names.
func (s *Store) SigningSessionByState(ctx context.Context, state string) (SigningSessionRow, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (SigningSessionRow, error) {
		row, err := bound.q.SigningSessionByState(ctx, state)
		return SigningSessionRow(row), mapErr(err)
	})
}

// ConsumeSigningState writes value, its OAuth state emptied, only while that state is still the journey's and the attempt is live.
func (s *Store) ConsumeSigningState(ctx context.Context, correlation, state string, value []byte) (bool, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		n, err := bound.q.ConsumeSigningState(ctx, sqlc.ConsumeSigningStateParams{Session: value, CorrelationID: correlation, OauthState: state})
		return n == 1, err
	})
}

// WriteSigningSession replaces the journey's value while its attempt is pending; false once the attempt has ended.
func (s *Store) WriteSigningSession(ctx context.Context, correlation string, value []byte) (bool, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		n, err := bound.q.WriteSigningSession(ctx, sqlc.WriteSigningSessionParams{Session: value, CorrelationID: correlation})
		return n == 1, err
	})
}

// PublishSigningResult stores the signed PDF and records it on the journey in one transaction: the blob is put first, then
// the value naming the file and the file row (the subject's bucket, the issuer as creator, no owner) commit together, or neither does
// when the attempt has already ended or its document is gone.
func (s *Store) PublishSigningResult(ctx context.Context, correlation string, stage app.TrustedFileStage, value func(file uuid.UUID) []byte) error {
	target, err := s.prepareAndPut(ctx, stage.Blob, stage.Put)
	if err != nil {
		return err
	}
	file, err := uuid.NewV7()
	if err != nil {
		return err
	}
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		owner, err := bound.q.PublishSigningSession(ctx, sqlc.PublishSigningSessionParams{Session: value(file), CorrelationID: correlation})
		if err == nil {
			_, err = bound.publishLegacyFile(ctx, LegacyCreateFile{ID: &file, Bucket: owner.BucketID, Creator: owner.IssuerActorID,
				Name: "signed.pdf", Temporary: true}, stage, target)
		}
		return mapErr(err)
	})
}

// Attestation reads one attestation as stored; none is ErrNotFound.
func (s *Store) Attestation(ctx context.Context, id uuid.UUID) (app.Attestation, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.Attestation, error) {
		row, err := bound.q.ReadAttestation(ctx, id)
		return attestation(sqlc.ReadDocumentAttestationsRow(row)), mapErr(err)
	})
}

// RecordVerification writes verifyAttestation's answer while the attestation is valid, else ErrNotFound.
func (s *Store) RecordVerification(ctx context.Context, id uuid.UUID, verification json.RawMessage) (time.Time, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (time.Time, error) {
		at, err := bound.q.RecordVerification(ctx, sqlc.RecordVerificationParams{Verification: verification, ID: id})
		return at, mapErr(err)
	})
}

func attestation(row sqlc.ReadDocumentAttestationsRow) app.Attestation {
	result := app.Attestation{ID: row.ID, Subject: row.SubjectEntityID, Kind: row.Namespace + "." + row.Name, Format: row.Format,
		Status: row.Status, SubjectHash: row.SubjectHash, Issuer: row.IssuerActorID, IssuerExternal: row.IssuerExternal,
		Verification: row.Verification, IssuedAt: row.IssuedAt, ExpiresAt: row.ExpiresAt, VerifiedAt: row.VerifiedAt,
		Past: row.Past, Journey: row.Journey, JourneyReason: row.Reason}
	if row.PayloadID != nil {
		result.Payload = &app.DocumentFileFace{ID: *row.PayloadID, MIME: faceValue(row.PayloadMime), Size: faceValue(row.PayloadSize)}
	}
	return result
}

// SigningGate reads requestSignature's admission for the bound actor; no document is ErrNotFound.
func (s *Store) SigningGate(ctx context.Context, subject uuid.UUID) (app.SigningGate, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.SigningGate, error) {
		row, err := bound.q.ReadSigningGate(ctx, subject)
		gate := app.SigningGate{Signable: row.Signable, Contribute: row.Contribute, TemplateBody: row.TemplateBody, Entitled: row.Entitled,
			Bucket: row.Bucket}
		if err == nil && row.Identity != nil {
			identity, parseErr := uuid.Parse(*row.Identity)
			gate.Identity, err = &identity, parseErr
		}
		return gate, mapErr(err)
	})
}

// OpenSigningAttempt records the bound actor's pending attempt with its deadline.
func (s *Store) OpenSigningAttempt(ctx context.Context, subject uuid.UUID, session []byte) (uuid.UUID, time.Time, error) {
	row, err := writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (sqlc.OpenSigningAttemptRow, error) {
		return bound.q.OpenSigningAttempt(ctx, sqlc.OpenSigningAttemptParams{Subject: subject, Session: session})
	})
	return row.ID, row.IssuedAt, mapErr(err)
}

// OverdueSigningAttempts is one page of the attestation family's candidates, after the given one in id order.
func (s *Store) OverdueSigningAttempts(ctx context.Context, after *app.OverdueAttempt) ([]app.OverdueAttempt, error) {
	var cursor *uuid.UUID
	if after != nil {
		cursor = &after.ID
	}
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.OverdueAttempt, error) {
		rows, err := bound.q.OverdueSigningAttempts(ctx, cursor)
		attempts := make([]app.OverdueAttempt, len(rows))
		for i, row := range rows {
			attempts[i] = app.OverdueAttempt{ID: row.ID, Journey: row.Journey}
		}
		return attempts, err
	})
}

// EndSigningAttempt is the final transaction: the pending attempt ends while the journey and its deadline are still
// as read, its session cleared; a valid end takes its result as payload and document's file, any other end releases it; the preview goes.
// The attestation row is written first, its files follow. Nothing ended answers false.
func (s *Store) EndSigningAttempt(ctx context.Context, attempt app.SigningEnd) (bool, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		journey, err := bound.q.ReadSigningJourney(ctx, attempt.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, mapErr(err)
		}
		params := sqlc.EndSigningAttemptParams{Status: attempt.End, ID: attempt.ID, Journey: attempt.Journey, Past: attempt.Past}
		drop := []uuid.UUID{journey.Preview}
		if attempt.End == "valid" {
			params.Payload, params.Claims = &journey.Result, app.SigningClaims(journey.Evidence)
			if params.SubjectHash, err = hex.DecodeString(journey.PreviewHash); err != nil {
				return false, err
			}
		} else {
			drop = append(drop, journey.Result)
		}
		ended, err := bound.q.EndSigningAttempt(ctx, params)
		if err != nil || ended == 0 {
			return false, mapErr(err)
		}
		if params.Payload != nil {
			if err := bound.q.AttachSigningResult(ctx, sqlc.AttachSigningResultParams{Owner: journey.SubjectEntityID, ID: journey.Result}); err != nil {
				return false, mapErr(err)
			}
		}
		drop = slices.DeleteFunc(drop, func(id uuid.UUID) bool { return id == uuid.Nil })
		if _, err := bound.q.DetachFileReferences(ctx, sqlc.DetachFileReferencesParams{Ids: drop}); err != nil {
			return false, mapErr(err)
		}
		_, err = bound.q.DeleteFileRows(ctx, drop)
		return err == nil, mapErr(err)
	})
}
