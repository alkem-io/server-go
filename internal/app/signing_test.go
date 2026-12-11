package app_test

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

// signingFakes stand in for the store, cmd/file and Kratos where the signing paths need no database.
type signingFakes struct {
	pageErr, openErr, startErr, endErr error
	opens, starts                      int
	attestation                        app.Attestation
	after                              *app.Attestation // the row once an end was written
	ends                               []app.SigningEnd
	overdue                            []app.OverdueAttempt
}

func (f *signingFakes) SigningGate(context.Context, uuid.UUID) (app.SigningGate, error) {
	identity := uuid.New()
	return app.SigningGate{Signable: true, Contribute: true, Entitled: true, Identity: &identity}, nil
}
func (f *signingFakes) OpenSigningAttempt(context.Context, uuid.UUID, []byte) (uuid.UUID, time.Time, error) {
	f.opens++
	return uuid.Nil, time.Time{}, f.openErr
}
func (f *signingFakes) Attestation(context.Context, uuid.UUID) (app.Attestation, error) {
	if f.after != nil && len(f.ends) > 0 {
		return *f.after, nil
	}
	return f.attestation, nil
}
func (f *signingFakes) RecordVerification(context.Context, uuid.UUID, json.RawMessage) (time.Time, error) {
	return time.Time{}, nil
}
func (f *signingFakes) EndSigningAttempt(_ context.Context, end app.SigningEnd) (bool, error) {
	f.ends = append(f.ends, end)
	return f.endErr == nil, f.endErr
}
func (f *signingFakes) OverdueSigningAttempts(_ context.Context, after *app.OverdueAttempt) ([]app.OverdueAttempt, error) {
	if after != nil {
		return nil, nil
	}
	return f.overdue, nil
}
func (f *signingFakes) page(context.Context, uuid.UUID) (string, error) {
	return "/space/memo", f.pageErr
}
func (f *signingFakes) CleverbaseSubject(context.Context, uuid.UUID) (string, error) {
	return "signer", nil
}
func (f *signingFakes) Start(context.Context, uuid.UUID, app.SigningStart) (app.SigningJourney, error) {
	f.starts++
	return app.SigningJourney{}, f.startErr
}
func (f *signingFakes) Verify(context.Context, uuid.UUID) (bool, []string, error) {
	return false, nil, nil
}

// TestRequestSignatureFailuresWriteNothingMore: no file container is UNAVAILABLE and, as a failed page read, records nothing; a failed
// pending insert starts nothing; a failed start returns its own error.
func TestRequestSignatureFailuresWriteNothingMore(t *testing.T) {
	fakes := &signingFakes{}
	documents := &app.DocumentService{Signing: fakes, Identities: fakes, Page: fakes.page}
	_, err := documents.RequestSignature(t.Context(), uuid.New())
	require.ErrorIs(t, err, domain.ErrUnavailable, "no file container")
	documents.Trust = fakes
	broken := errors.New("broken")
	for step, reached := range map[*error][]int{&fakes.pageErr: {0, 0}, &fakes.openErr: {1, 0}, &fakes.startErr: {1, 1}} {
		fakes.opens, fakes.starts = 0, 0
		*step = broken
		_, err := documents.RequestSignature(t.Context(), uuid.New())
		require.ErrorIs(t, err, broken)
		require.Equal(t, reached, []int{fakes.opens, fakes.starts})
		*step = nil
	}
}

// TestSigningClaimsAreTheEvidenceRecord: evidence that is no JSON record is no claims.
func TestSigningClaimsAreTheEvidenceRecord(t *testing.T) {
	encode := base64.StdEncoding.EncodeToString
	require.JSONEq(t, `{"signer":"name"}`, string(app.SigningClaims(encode([]byte(`{"signer":"name"}`)))))
	for _, none := range []string{"", encode([]byte("null")), encode([]byte("{")), "%"} {
		require.Nil(t, app.SigningClaims(none), none)
	}
}

// TestExpiredAttemptsEndEachOnItsOwn: the attestation family ends each overdue attempt expired on the journey it was read in, one failure
// not holding the others back.
func TestExpiredAttemptsEndEachOnItsOwn(t *testing.T) {
	fakes := &signingFakes{overdue: []app.OverdueAttempt{{ID: uuid.New()}, {ID: uuid.New(), Journey: "completed"}}, endErr: errors.New("busy")}
	require.ErrorContains(t, app.ExpireSigningAttempts(fakes)(t.Context()), "busy")
	require.Equal(t, []app.SigningEnd{{ID: fakes.overdue[0].ID, End: "expired", Past: true},
		{ID: fakes.overdue[1].ID, Journey: "completed", End: "expired", Past: true}}, fakes.ends)
}

// TestRetentionRunsTheDeclaredFamiliesAndNamesTheInactiveOnce: each tick runs every declared family with a handler, a failed one named and
// not holding the others back; a declared family without a handler is inactive and named once.
func TestRetentionRunsTheDeclaredFamiliesAndNamesTheInactiveOnce(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	var ran atomic.Int64
	families := map[string]func(context.Context) error{
		"offer":       func(context.Context) error { return errors.New("offer failed") },
		"attestation": func(context.Context) error { ran.Add(1); return nil },
	}
	declared := func(context.Context) ([]string, error) { return []string{"attestation", "credential", "offer"}, nil }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&app.RetentionService{Families: declared, Handlers: families, Interval: time.Millisecond,
			Logger: zap.New(core)}).Run(ctx)
	}()
	require.Eventually(t, func() bool { return ran.Load() >= 3 && logs.FilterMessage("retention sweep failed").Len() >= 3 }, 5*time.Second, time.Millisecond)
	cancel()
	<-done
	inactive := logs.FilterMessage("declared retention family has no handler yet")
	require.Equal(t, 1, inactive.Len())
	require.Equal(t, "credential", inactive.All()[0].ContextMap()["family"])
	require.Contains(t, logs.FilterMessage("retention sweep failed").All()[0].ContextMap()["cause"], "retention family offer: offer failed")
}

// TestOneReadingOfAPendingAttempt is the one reading of a pending attempt row by row, as completeSignature ends it: past its deadline it is expired whatever its
// journey reached; a running journey ends nothing. What a read shows of the same rows is TestTheSignersOwnAttemptsReadAsTheyWouldEnd
// (cmd/core).
func TestOneReadingOfAPendingAttempt(t *testing.T) {
	actor := uuid.New()
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	for _, c := range []struct {
		name, journey, reason string
		past                  bool
		end                   string
	}{
		{"a start in flight", "", "", false, ""},
		{"no journey, past", "", "", true, "expired"},
		{"unfinished", "authorizing", "", false, ""},
		{"unfinished, past", "authorizing", "", true, "expired"},
		{"declined", "declined", "", false, "cancelled"},
		{"declined, past", "declined", "", true, "expired"},
		{"failed", "failed", "provider_error", false, "failed"},
		{"failed, no reason", "failed", "", false, "failed"},
		{"failed, authorization expired", "failed", "authorization_expired", false, "expired"},
		{"failed, session expired", "failed", "session_expired", false, "expired"},
		{"completed", "completed", "", false, "valid"},
		{"completed, past", "completed", "", true, "expired"},
	} {
		t.Run(c.name, func(t *testing.T) {
			pending := app.Attestation{ID: uuid.New(), Subject: uuid.New(), Kind: "trust.content_signature", Issuer: &actor, Status: "pending",
				Past: c.past, Journey: c.journey, JourneyReason: c.reason}
			fakes := &signingFakes{attestation: pending}
			documents := &app.DocumentService{Signing: fakes, Guard: &app.AuthzGuard{Access: allowAll{}, Logger: zap.NewNop()}}
			ended := pending
			ended.Status, ended.Past, ended.Journey, ended.JourneyReason = cmp.Or(c.end, "pending"), false, "", ""
			fakes.after = &ended
			completed, err := documents.CompleteSignature(ctx, pending.ID)
			require.NoError(t, err)
			if c.end == "" {
				require.Empty(t, fakes.ends, "nothing is written")
				require.Equal(t, "pending", completed.Status)
				return
			}
			require.Equal(t, []app.SigningEnd{{ID: pending.ID, Journey: c.journey, End: c.end, Past: c.past}}, fakes.ends)
			require.Equal(t, c.end, completed.Status)
		})
	}
}

type allowAll struct{}

func (allowAll) Decide(_ context.Context, _ uuid.UUID, targets []uuid.UUID, privileges []credential.Privilege) ([]bool, error) {
	return slices.Repeat([]bool{true}, len(targets)*len(privileges)), nil
}
func (allowAll) HasPrivilege(context.Context, uuid.UUID, uuid.UUID, credential.Privilege) (bool, error) {
	return true, nil
}
