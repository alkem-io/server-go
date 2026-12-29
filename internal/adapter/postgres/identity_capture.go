package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/kind"
)

type identityCaptureTx struct {
	store      *BoundStore
	binding    app.IdentityCaptureBinding
	projection app.IdentityProjection
	live       bool
	read       sqlc.IdentityCaptureReadRow // the binding as stored when the transaction began
}

func (s *Store) IdentityCaptureBindings(ctx context.Context) ([]app.IdentityCaptureBinding, error) {
	ctx, cancel := s.identityReadContext(ctx)
	defer cancel()
	rows, err := s.source.Unbound().IdentityCaptureBindings(ctx)
	if err != nil {
		return nil, mapErr(err)
	}
	bindings := make([]app.IdentityCaptureBinding, 0, len(rows))
	for _, row := range rows {
		bindings = append(bindings, app.IdentityCaptureBinding{ActorID: row.ActorID, IdentityID: row.ExternalID, State: row.BindingState,
			EntityType: app.AuthorizationEntityType(row.EntityType), ParkedMode: row.ParkedMode})
	}
	return bindings, nil
}

func (s *Store) IdentityCaptureBinding(ctx context.Context, external uuid.UUID) (app.IdentityCaptureBinding, error) {
	ctx, cancel := s.identityReadContext(ctx)
	defer cancel()
	row, err := s.source.Unbound().IdentityCaptureBinding(ctx, external)
	if err != nil {
		return app.IdentityCaptureBinding{}, mapErr(err)
	}
	return app.IdentityCaptureBinding{ActorID: row.ActorID, IdentityID: row.ExternalID, State: row.BindingState,
		EntityType: app.AuthorizationEntityType(row.EntityType), ParkedMode: row.ParkedMode}, nil
}

func (s *Store) WithIdentityCaptureWrite(ctx context.Context, external uuid.UUID, fn func(context.Context, app.IdentityCaptureTx) error) error {
	return mapErr(s.source.PlatformWrite(ctx, s.transactionBound, func(ctx context.Context, view *pgscope.View) error {
		return s.BindView(view).writeAccessChanges(ctx, func(ctx context.Context, bound *BoundStore) error {
			row, err := bound.q.IdentityCaptureRead(ctx, external)
			if err != nil {
				return err
			}
			binding := app.IdentityCaptureBinding{ActorID: row.ActorID, IdentityID: row.ExternalID, State: row.BindingState,
				EntityType: app.AuthorizationEntityType(row.EntityType), ParkedMode: row.ParkedMode}
			projection := app.IdentityProjection{ActorID: row.ActorID, IdentityID: row.ExternalID, Email: row.Email,
				EmailVerified: row.EmailVerified, Terms: row.Terms}
			if row.PasswordCursor.Valid {
				projection.PasswordCredentialUpdatedAt = &row.PasswordCursor.Time
			}
			return fn(ctx, &identityCaptureTx{store: bound, binding: binding, projection: projection, live: row.EntityType == sqlc.AuthzEntityTypeUser,
				read: row})
		})
	}))
}

func (t *identityCaptureTx) CaptureBinding(context.Context) (app.IdentityCaptureBinding, error) {
	return t.binding, nil
}

func (t *identityCaptureTx) ReconcileIdentityBinding(ctx context.Context, present bool, contributor uuid.UUID) error {
	next := "unconfirmed"
	if present {
		next = "bound"
	}
	readAuditPolicy := !present && t.binding.State != next
	result, err := t.store.q.IdentityCaptureReconcile(ctx, sqlc.IdentityCaptureReconcileParams{
		ExternalID: t.binding.IdentityID, ActorID: t.binding.ActorID, ExpectedState: t.binding.State, NextState: next, ReadAuditPolicy: readAuditPolicy,
	})
	if err != nil {
		return mapErr(err)
	}
	if !result.Matched {
		return fmt.Errorf("identity observation binding changed: %w", domain.ErrInvalid)
	}
	if readAuditPolicy {
		payload, err := json.Marshal(struct {
			ActorID    uuid.UUID `json:"actor_id"`
			IdentityID uuid.UUID `json:"kratos_identity_id"`
		}{t.binding.ActorID, t.binding.IdentityID})
		if err != nil {
			return err
		}
		entry := &audit.Write{Category: "identity_reconcile", Action: "identity_unconfirmed", SubjectID: &t.binding.ActorID,
			InitiatorRole: audit.InitiatorService, Outcome: audit.OutcomeCommitted, Payload: payload}
		payload, err = admitAuditPolicy(result.AuditPolicy, entry, entry.Outcome)
		if err != nil {
			return err
		}
		if err := insertAudit(ctx, t.store.q, entry, app.ActingIdentity{Requester: contributor, Effective: contributor}, payload, nil); err != nil {
			return err
		}
	}
	t.binding.State = next
	return nil
}

func (t *identityCaptureTx) RetireIdentityBinding(ctx context.Context) error {
	updated, err := t.store.q.RetireIdentityCaptureBinding(ctx, sqlc.RetireIdentityCaptureBindingParams{
		ExternalID: t.binding.IdentityID, ActorID: t.binding.ActorID, ExpectedState: t.binding.State,
	})
	if err != nil {
		return mapErr(err)
	}
	if updated != 1 {
		return domain.ErrConflict
	}
	t.binding.State = "deleted"
	return nil
}

func (t *identityCaptureTx) ApplyCapturedLifecycle(ctx context.Context, hint app.IdentityCaptureHint, observed string, contributor uuid.UUID) error {
	if hint.ID <= 0 || hint.IdentityID != t.binding.IdentityID {
		return domain.ErrInvalid
	}
	id := t.binding.ActorID
	proof, err := t.store.q.ReadCaptureLifecycleProof(ctx, sqlc.ReadCaptureLifecycleProofParams{
		Actor: id, External: hint.IdentityID, BindingState: t.binding.State,
		EntityType: sqlc.AuthzEntityType(t.binding.EntityType), Mode: t.binding.ParkedMode,
	})
	if err != nil {
		return fmt.Errorf("captured lifecycle binding changed: %w", err)
	}
	operation, transition, action, opposite := "STATE_INACTIVE", "kept", "actor_parked", "actor_restored"
	if observed == "active" {
		operation, transition, action, opposite = "STATE_ACTIVE", "restore", "actor_restored", "actor_parked"
	}
	type proofKey struct {
		Source, Executor, Operation, Reference, Transition string
	}
	type lifecycleProof struct {
		proofKey
		Reason string
	}
	var pairs []lifecycleProof
	if err := json.Unmarshal(proof.Pairs, &pairs); err != nil {
		return err
	}
	expected := proofKey{Source: hint.Source, Executor: "service", Operation: operation, Reference: "capture", Transition: transition}
	match := slices.IndexFunc(pairs, func(pair lifecycleProof) bool { return pair.proofKey == expected })
	if match < 0 {
		return fmt.Errorf("undeclared captured lifecycle proof: %w", domain.ErrInvalid)
	}
	if proof.Pending == opposite {
		return nil
	}
	writer := &transaction{BoundStore: t.store}
	state, err := writer.LifecycleState(ctx, id, app.ParkKept)
	if err != nil {
		return err
	}
	outcome := audit.OutcomeCompleted
	entryAction := action
	if observed == "active" {
		_, err = writer.RestoreActor(ctx, id, state)
	} else {
		var blocked bool
		blocked, err = writer.parkFromProvider(ctx, id, state, contributor, pairs[match].Reason)
		if blocked {
			outcome, entryAction = audit.OutcomeRefused, "parking_blocked"
		}
	}
	if err != nil {
		return err
	}
	type captureProof struct {
		Source     string    `json:"source"`
		Operation  string    `json:"operation"`
		CaptureID  int64     `json:"capture_id"`
		Provider   string    `json:"provider"`
		ExternalID uuid.UUID `json:"external_id"`
	}
	payload, _ := json.Marshal(struct {
		Mode       app.ParkMode                `json:"mode"`
		ParkedFrom app.AuthorizationEntityType `json:"parked_from"`
		Proof      captureProof                `json:"proof"`
	}{app.ParkKept, state.From, captureProof{hint.Source, operation, hint.ID, "kratos", hint.IdentityID}})
	return appendAudit(ctx, t.store.q, &audit.Write{Category: audit.Category(action), Action: entryAction,
		SubjectID: &id, InitiatorRole: audit.InitiatorSystem, Outcome: outcome, Payload: payload},
		app.ActingIdentity{Requester: contributor, Effective: contributor})
}

// A provider observation cannot take a hosted resource or the last required holder offline.
func (t *transaction) parkFromProvider(ctx context.Context, id uuid.UUID, state app.ActorLifecycleState, contributor uuid.UUID, reason string) (bool, error) {
	blockers, err := t.readDeleteBlockers(ctx, sqlc.DeletePreflightRowsParams{Node: id, SystemPark: true})
	if err != nil || len(blockers.Groups) > 0 {
		return len(blockers.Groups) > 0, err
	}
	if err := pgscope.SetActorContext(ctx, t.db, app.ActingIdentity{Requester: contributor, Effective: contributor}); err != nil {
		return false, err
	}
	_, err = t.parkActor(ctx, id, state, app.ParkKept, contributor, &reason, false)
	return false, err
}

func (t *identityCaptureTx) ProjectIdentity(ctx context.Context, read func(context.Context) (*identity.Identity, error), hint *app.IdentityCaptureHint) error {
	if !t.live || t.binding.State == "deleted" {
		return domain.ErrInvalid
	}
	// Only a binding's first projection is initial: a later walk, such as migration 0055's, records the facts of any
	// change still pending, where an initial projection would take it as the baseline and drop its fact.
	initial := hint == nil && !t.read.Projected
	var methods, providers, factors []string
	err := (app.IdentityProjector{}).ProjectLocked(ctx, t, func(ctx context.Context) (*identity.Identity, error) {
		observed, err := read(ctx)
		if err != nil || observed == nil {
			return observed, err
		}
		factors = append([]string{}, observed.SecondFactors...)
		slices.Sort(factors)
		methods, err = normalizedIdentityMethods(observed.CredentialTypes, "password", "oidc", "passkey",
			string(identity.SecondFactorTOTP), string(identity.SecondFactorWebAuthn), string(identity.SecondFactorRecovery))
		if err != nil {
			return nil, err
		}
		providers, err = normalizedIdentityMethods(observed.OIDCProviders, t.store.deployment.Identity.OIDCProviders...)
		if err == nil && len(providers) > 0 && !slices.Contains(methods, "oidc") {
			err = fmt.Errorf("identity provider requires an OIDC credential: %w", domain.ErrInvalid)
		}
		return observed, err
	}, initial)
	if err != nil {
		return err
	}
	cursor, entries, events, err := t.secondFactorNotices(hint)
	if err != nil {
		return err
	}
	applied, err := t.store.q.IdentityCaptureApplyMethods(ctx, sqlc.IdentityCaptureApplyMethodsParams{
		ExternalID: t.binding.IdentityID, ActorID: t.binding.ActorID, ExpectedState: t.binding.State,
		CredentialTypes: methods, OidcProviders: providers, SecondFactors: factors, CaptureCursor: cursor,
		ReadCredentialTypes: t.read.CredentialTypes, ReadOidcProviders: t.read.OidcProviders, ReadSecondFactors: t.read.SecondFactors,
		ReadCaptureCursor: t.read.CaptureCursor,
	})
	if err != nil {
		return mapErr(err)
	}
	if applied == 0 {
		return domain.ErrConflict
	}
	return t.recordObservation(ctx, entries, events)
}

// secondFactorNotices is what the person is told of the batch's second-factor changes, each from the capture notices of
// the Kratos transaction that made it, whatever path that was, and the capture cursor after them. Each notice is told
// once: the cursor is the last one told, and Kratos writes an identity's credentials after locking its row, so their
// notices are numbered in the order they commit. The walk starts the cursor again, as notice ids are ordered only within
// one capture installation.
func (t *identityCaptureTx) secondFactorNotices(hint *app.IdentityCaptureHint) (*int64, []*audit.Write, []kind.OutboxEvent, error) {
	if hint == nil {
		return nil, nil, nil, nil
	}
	cursor := t.read.CaptureCursor
	var entries []*audit.Write
	var events []kind.OutboxEvent
	for _, change := range hint.SecondFactors {
		if cursor != nil && change.Last <= *cursor {
			continue
		}
		told, facts, err := app.SecondFactorChange(t.binding.ActorID, change.Before, change.After, change.At)
		if err != nil {
			return nil, nil, nil, err
		}
		entries, events, cursor = append(entries, told...), append(events, facts...), &change.Last
	}
	return cursor, entries, events, nil
}

// recordObservation writes what the platform observed at the provider, as the core service actor, with its facts.
func (t *identityCaptureTx) recordObservation(ctx context.Context, entries []*audit.Write, events []kind.OutboxEvent) error {
	if len(entries) > 0 {
		core, err := t.store.ServiceActor(ctx, "core")
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := appendAudit(ctx, t.store.q, entry, app.ActingIdentity{Requester: core, Effective: core}); err != nil {
				return err
			}
		}
	}
	return t.Enqueue(ctx, events)
}

func normalizedIdentityMethods(values []string, allowed ...string) ([]string, error) {
	result := append([]string{}, values...)
	for _, value := range result {
		if !slices.Contains(allowed, value) {
			return nil, fmt.Errorf("undeclared identity credential method: %w", domain.ErrInvalid)
		}
	}
	slices.Sort(result)
	return slices.Compact(result), nil
}
func (t *identityCaptureTx) IdentityProjection(context.Context) (app.IdentityProjection, error) {
	return t.projection, nil
}
func (t *identityCaptureTx) UpdateIdentityProjection(ctx context.Context, value app.IdentityProjection) error {
	if value.Email == "" {
		return fmt.Errorf("identity projection email is required: %w", domain.ErrInvalid)
	}
	var cursor pgtype.Timestamp
	if value.PasswordCredentialUpdatedAt != nil {
		cursor = pgtype.Timestamp{Time: *value.PasswordCredentialUpdatedAt, Valid: true}
	}
	updated, err := t.store.q.IdentityCaptureApply(ctx, sqlc.IdentityCaptureApplyParams{ExternalID: t.binding.IdentityID, ActorID: t.binding.ActorID, ExpectedState: t.binding.State, Email: value.Email, EmailVerified: value.EmailVerified, Terms: value.Terms, PasswordCursor: cursor})
	if err != nil {
		return mapErr(err)
	}
	if updated != 1 {
		return fmt.Errorf("identity projection binding or cursor changed: %w", domain.ErrInvalid)
	}
	t.projection = value
	return nil
}
func (t *identityCaptureTx) Enqueue(ctx context.Context, events []kind.OutboxEvent) error {
	if len(events) == 0 {
		return nil
	}
	stamp := sqlc.StampOutboxAuthoringParams{Subjects: make([]uuid.UUID, len(events)), Kinds: make([]string, len(events)),
		Payloads: make([][]byte, len(events))}
	for i, event := range events {
		if _, declared := t.store.producerKinds[event.Kind]; !declared {
			return fmt.Errorf("enqueue %s: %w", event.Kind, domain.ErrKindUnbound)
		}
		if err := validateCaptureFact(event, t.binding.ActorID); err != nil {
			return err
		}
		stamp.Subjects[i], stamp.Kinds[i], stamp.Payloads[i] = event.AggregateID, event.Kind, event.Payload
	}
	payloads, err := t.store.q.StampOutboxAuthoring(ctx, stamp)
	if err != nil {
		return mapErr(err)
	}
	for i, event := range events {
		payload := payloads[i]
		namespace, name, _ := strings.Cut(event.Kind, ".")
		if err := t.store.schemas.Validate(namespace, name, payload); err != nil {
			return fmt.Errorf("enqueue %s: %w: %w", event.Kind, domain.ErrInvalid, err)
		}
		inserted, err := t.store.q.IdentityCaptureFact(ctx, sqlc.IdentityCaptureFactParams{ExternalID: t.binding.IdentityID,
			ActorID: t.binding.ActorID, ExpectedState: t.binding.State, Kind: event.Kind, Payload: payload})
		if err != nil {
			return mapErr(err)
		}
		if inserted != 1 {
			return fmt.Errorf("identity fact binding or stamp changed: %w", domain.ErrInvalid)
		}
	}
	return nil
}

func validateCaptureFact(event kind.OutboxEvent, actor uuid.UUID) error {
	var payload struct {
		Refs            map[string][]uuid.UUID     `json:"refs"`
		ActorFacts      map[string]json.RawMessage `json:"actor_facts"`
		CapturePosition *string                    `json:"capture_position"`
	}
	subject := []uuid.UUID{actor}
	if event.AggregateID != actor || (event.Kind != "identity.email_verified.v1" && event.Kind != "identity.password_changed.v1" && event.Kind != "identity.second_factor_changed.v1") ||
		json.Unmarshal(event.Payload, &payload) != nil || len(payload.Refs) != 2 || !slices.Equal(subject, payload.Refs["actors"]) ||
		!slices.Equal(subject, payload.Refs["subjects"]) || payload.ActorFacts == nil || len(payload.ActorFacts) != 0 || payload.CapturePosition == nil {
		return fmt.Errorf("identity fact is outside the declared projection: %w", domain.ErrInvalid)
	}
	return nil
}

func (s *Store) IdentityCaptureBootstrap(ctx context.Context) (*time.Time, error) {
	ctx, cancel := s.identityReadContext(ctx)
	defer cancel()
	marker, err := s.source.Unbound().IdentityCaptureBootstrap(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, mapErr(err)
	}
	marker = strings.Replace(marker, " ", "T", 1)
	for _, format := range []string{time.RFC3339Nano, "2006-01-02T15:04:05Z07"} {
		if installedAt, err := time.Parse(format, marker); err == nil {
			return &installedAt, nil
		}
	}
	return nil, fmt.Errorf("identity bootstrap marker is malformed: %w", domain.ErrInvalid)
}
func (s *Store) CompleteIdentityCaptureBootstrap(ctx context.Context, walked, observed time.Time, contributor uuid.UUID) error {
	if walked.IsZero() || observed.IsZero() || !walked.Equal(observed) {
		return domain.ErrInvalid
	}
	ctx, cancel := s.identityReadContext(ctx)
	defer cancel()
	marker, err := json.Marshal(walked.UTC())
	if err != nil {
		return err
	}
	declared, err := s.source.Unbound().CompleteIdentityCaptureBootstrap(ctx, sqlc.IdentityCaptureCompleteBootstrapParams{
		Walked: walked, Marker: marker, Contributor: contributor,
	})
	if err != nil {
		return mapErr(err)
	}
	if !declared {
		return fmt.Errorf("identity bootstrap declaration is missing: %w", domain.ErrInvalid)
	}
	return nil
}
