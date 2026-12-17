package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/kind"
)

type resetFixture struct {
	IdentityProjectionTx
	audit.Repository
	t                 *testing.T
	operator, subject uuid.UUID
	authID, intentID  uuid.UUID
	allow             bool
	role              audit.InitiatorRole
	order             []string
	audits            []audit.Write
	facts             []kind.OutboxEvent
	now               time.Time
	providerFailure   string
	bindingGone       bool
}

type resetPrivileges struct {
	credential.Repository
	fixture *resetFixture
}

func (r resetPrivileges) HasPrivilege(_ context.Context, actor, target uuid.UUID, privilege string) (bool, error) {
	require.Equal(r.fixture.t, r.fixture.operator, actor)
	require.Equal(r.fixture.t, entity.PlatformID, target)
	require.Equal(r.fixture.t, "PLATFORM_SECOND_FACTOR_RESET", privilege)
	return r.fixture.allow, nil
}

func (f *resetFixture) Credentials() credential.Repository { return resetPrivileges{fixture: f} }
func (f *resetFixture) Audit() audit.Repository            { return f }
func (f *resetFixture) IdentityProjection(context.Context) (IdentityProjection, error) {
	return IdentityProjection{ActorID: f.subject, IdentityID: f.authID}, nil
}
func (f *resetFixture) WithIdentityWrite(ctx context.Context, _ uuid.UUID, fn func(context.Context, IdentityProjectionTx) error) error {
	require.Equal(f.t, f.operator, ActorFrom(ctx).Requester)
	return fn(ctx, f)
}
func (f *resetFixture) WithIdentityRead(ctx context.Context, subject uuid.UUID, fn func(context.Context, IdentityProjectionTx) error) error {
	return f.WithIdentityWrite(ctx, subject, fn)
}
func (f *resetFixture) BeginIntent(_ context.Context, entry *audit.Write) error {
	f.order = append(f.order, "requested")
	entry.ID, entry.CorrelationID, entry.Outcome = f.intentID, &f.intentID, audit.OutcomeRequested
	f.audits = append(f.audits, *entry)
	return nil
}
func (f *resetFixture) AuthorisingRole(_ context.Context, subject *uuid.UUID, owners ...string) (audit.InitiatorRole, error) {
	require.Equal(f.t, &f.subject, subject)
	require.Equal(f.t, []string{"support", "users-admin"}, owners)
	return f.role, nil
}
func (f *resetFixture) Append(_ context.Context, entry *audit.Write) error {
	f.order = append(f.order, string(entry.Outcome))
	f.audits = append(f.audits, *entry)
	return nil
}
func (f *resetFixture) HasOutcome(_ context.Context, category audit.Category, action string, correlation uuid.UUID, outcome audit.Outcome) (bool, error) {
	return slices.ContainsFunc(f.audits, func(entry audit.Write) bool {
		return entry.Category == category && entry.Action == action && entry.CorrelationID != nil &&
			*entry.CorrelationID == correlation && entry.Outcome == outcome
	}), nil
}
func (f *resetFixture) CutoffPlatformSessions(_ context.Context, id uuid.UUID) (time.Time, error) {
	require.Equal(f.t, f.authID, id)
	f.order = append(f.order, "cutoff")
	if f.bindingGone {
		return time.Time{}, domain.ErrNotFound
	}
	return f.now, nil
}
func (f *resetFixture) Enqueue(_ context.Context, events []kind.OutboxEvent) error {
	f.order = append(f.order, "notice")
	f.facts = append(f.facts, events...)
	return nil
}

func (f *resetFixture) DeleteSecondFactor(_ context.Context, id uuid.UUID, factor identity.SecondFactorCredential) (bool, error) {
	require.Equal(f.t, f.authID, id)
	f.order = append(f.order, string(factor))
	if f.providerFailure == string(factor) {
		return false, context.DeadlineExceeded
	}
	return factor == identity.SecondFactorTOTP, nil
}
func (f *resetFixture) ReplaceResetPassword(_ context.Context, id uuid.UUID) (bool, *time.Time, error) {
	require.Equal(f.t, f.authID, id)
	f.order = append(f.order, "password")
	if f.providerFailure == "password" {
		return true, nil, errors.New("confirmation unavailable")
	}
	return true, &f.now, nil
}
func (f *resetFixture) RevokeResetSessions(ctx context.Context, id uuid.UUID) (int, error) {
	require.Equal(f.t, f.authID, id)
	deadline, ok := ctx.Deadline()
	require.True(f.t, ok)
	require.LessOrEqual(f.t, time.Until(deadline), 5*time.Second)
	f.order = append(f.order, "Kratos sessions")
	if f.providerFailure == "sessions" {
		return 0, resetStatusError{}
	}
	return 2, nil
}

func (f *resetFixture) ConsentSessions(_ context.Context, subject uuid.UUID) ([]uuid.UUID, error) {
	require.Equal(f.t, f.authID, subject)
	return []uuid.UUID{f.intentID}, nil
}

func (f *resetFixture) DeleteConsentSession(_ context.Context, grant uuid.UUID) error {
	require.Equal(f.t, f.intentID, grant)
	f.order = append(f.order, "Hydra consent")
	if f.providerFailure == "consent" {
		return resetStatusError{}
	}
	return nil
}

func (f *resetFixture) DeleteLoginSessions(_ context.Context, subject uuid.UUID) error {
	require.Equal(f.t, f.authID, subject)
	f.order = append(f.order, "Hydra login")
	if f.providerFailure == "login" {
		return resetStatusError{}
	}
	return nil
}

type resetStatusError struct{}

func (resetStatusError) Error() string   { return "fixture provider unavailable" }
func (resetStatusError) HTTPStatus() int { return 503 }

func TestSupportFactorResetRecordsTheProviderSequenceAndOneCompletion(t *testing.T) {
	create := func(t *testing.T) (*SecondFactorResetService, *resetFixture, context.Context) {
		t.Helper()
		f := &resetFixture{t: t, operator: uuid.New(), subject: uuid.New(), authID: uuid.New(), intentID: uuid.New(), allow: true, role: "platform_users_admin", now: time.Now().UTC()}
		lifecycle := &ActorLifecycleConsumer{Hydra: f}
		return &SecondFactorResetService{Repository: f, Provider: f, RevokeProviderSessions: lifecycle.RevokeProviderSessions}, f,
			WithActor(t.Context(), ActorContext{Requester: f.operator, Effective: f.operator})
	}
	t.Run("success and repeated completion", func(t *testing.T) {
		s, f, ctx := create(t)
		result, err := s.Reset(ctx, f.subject, true)
		require.NoError(t, err)
		require.True(t, result.PasswordInvalidated)
		require.Equal(t, new(2), result.SessionsRevoked)
		require.Equal(t, []identity.SecondFactorCredential{identity.SecondFactorTOTP}, result.RemovedCredentialTypes)
		require.Equal(t, []string{"requested", "password", "totp", "webauthn", "lookup_secret", "Kratos sessions",
			"totp", "webauthn", "lookup_secret", "password", "Hydra consent", "Hydra login", "cutoff", "completed", "notice"}, f.order)
		require.Len(t, f.audits, 2)
		require.Equal(t, f.audits[0].CorrelationID, f.audits[1].CorrelationID)
		for _, entry := range f.audits {
			require.Equal(t, f.role, entry.InitiatorRole)
		}
		var completed secondFactorReset
		require.NoError(t, json.Unmarshal(f.audits[1].Payload, &completed))
		require.Equal(t, new(2), completed.SessionsRevoked)
		require.Len(t, f.facts, 1)
		require.Equal(t, "identity.second_factor_changed.v1", f.facts[0].Kind)
		require.Equal(t, f.subject, f.facts[0].AggregateID)
		var payload struct {
			Refs            struct{ Actors, Subjects []uuid.UUID }
			ActorFacts      map[string]any `json:"actor_facts"`
			CapturePosition time.Time      `json:"capture_position"`
		}
		require.NoError(t, json.Unmarshal(f.facts[0].Payload, &payload))
		require.Equal(t, []uuid.UUID{f.subject}, payload.Refs.Actors)
		require.Equal(t, []uuid.UUID{f.subject}, payload.Refs.Subjects)
		require.Empty(t, payload.ActorFacts)
		require.Equal(t, f.now, payload.CapturePosition)
		require.NoError(t, s.completeReset(ctx, &f.audits[1], secondFactorReset{IdentityID: f.authID, SecondFactorResetResult: result}))
		require.Len(t, f.audits, 2)
		require.Len(t, f.facts, 1)
	})
	t.Run("binding gone before a Hydra failure", func(t *testing.T) {
		s, f, ctx := create(t)
		f.providerFailure, f.bindingGone = "consent", true // the account was parked while Hydra was in flight
		_, err := s.Reset(ctx, f.subject, false)
		require.Error(t, err)
		require.Equal(t, audit.OutcomeFailed, f.audits[len(f.audits)-1].Outcome)
	})
	t.Run("refused and self targets", func(t *testing.T) {
		s, f, ctx := create(t)
		_, err := s.Reset(ctx, f.operator, false)
		require.ErrorIs(t, err, domain.ErrForbidden)
		f.allow = false
		_, err = s.Reset(ctx, f.subject, false)
		require.ErrorIs(t, err, domain.ErrForbidden)
		require.Empty(t, f.order)
	})
	for method, failedStep := range map[string]string{
		"password": "kratos_password", "webauthn": "kratos_credentials", "sessions": "kratos_sessions",
		"consent": "hydra_sessions", "login": "hydra_sessions",
	} {
		t.Run(method, func(t *testing.T) {
			s, f, ctx := create(t)
			f.providerFailure = method
			_, err := s.Reset(ctx, f.subject, method == "password")
			require.Error(t, err)
			// after a Hydra failure the Kratos reset stands: earlier platform sign-ins end in the failure audit's transaction
			if failedStep == "hydra_sessions" {
				require.Equal(t, []string{"cutoff", "notice", string(audit.OutcomeFailed)}, f.order[len(f.order)-3:])
				require.Len(t, f.facts, 1)
				require.Equal(t, "identity.second_factor_changed.v1", f.facts[0].Kind)
				require.Equal(t, f.subject, f.facts[0].AggregateID)
			} else {
				require.NotContains(t, f.order, "cutoff")
				require.Empty(t, f.facts)
			}
			require.Len(t, f.audits, 2)
			failure := f.audits[1]
			require.Equal(t, f.role, failure.InitiatorRole)
			require.Equal(t, audit.OutcomeFailed, failure.Outcome)
			require.Equal(t, f.audits[0].CorrelationID, failure.CorrelationID)
			var body secondFactorReset
			require.NoError(t, json.Unmarshal(failure.Payload, &body))
			require.Equal(t, failedStep, body.FailedStep)
			if failedStep == "hydra_sessions" {
				require.Equal(t, new(2), body.SessionsRevoked)
				require.Equal(t, "http_503", body.FailureReason)
			} else {
				require.Nil(t, body.SessionsRevoked)
			}
			require.Equal(t, method == "password", body.PasswordInvalidated)
			if method == "sessions" {
				require.Equal(t, "http_503", body.FailureReason)
			}
			if method == "webauthn" {
				require.Equal(t, "timeout", body.FailureReason)
				require.Equal(t, []identity.SecondFactorCredential{identity.SecondFactorTOTP}, body.RemovedCredentialTypes)
			}
		})
	}
}
