package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/adapter/kratoscapture"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestIdentityCaptureRegistrationAcknowledgesOnlyObservedHints(t *testing.T) {
	// Serial: it starts a Kratos container.
	fixture := testkit.KratosCapture(t)
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	registry, err := LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store := captureRuntimeStore(t, ctx, pool, registry)
	source, err := kratoscapture.Open(ctx, fixture.CaptureDSN)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, source.Close(context.WithoutCancel(ctx))) })
	provider := kratos.NewClient(fixture.AdminURL, fixture.PublicURL)
	service := app.IdentityCaptureService{Source: source, Repository: store, Identities: provider, Logger: zap.NewNop(),
		Registration: app.IdentityProvisioner{Repository: store, Provider: provider, Timeout: 5 * time.Second, CoreServiceActor: captureCore}}
	require.NoError(t, service.Bootstrap(ctx))

	const before, after = "capture-before-change@example.test", "capture-after-change@example.test"
	subject := createCaptureProviderSubject(t, fixture.AdminURL, before, "active")
	read := &captureProviderAfterRead{Provider: provider, afterRead: func() {
		patchCaptureProviderSubject(t, fixture.AdminURL, subject, "/traits/email", after)
	}}
	service.Registration.Provider = read
	runOne := func() {
		t.Helper()
		one, stop := context.WithCancel(ctx)
		defer stop()
		service.Source = captureAckThenStop{IdentityCaptureSource: source, stop: stop}
		require.ErrorIs(t, service.Run(one, time.Second), context.Canceled)
	}
	runOne()
	binding, err := store.IdentityCaptureBinding(ctx, subject)
	require.NoError(t, err)
	var email string
	require.NoError(t, pool.QueryRow(ctx, `SELECT email FROM "user" WHERE id=$1`, binding.ActorID).Scan(&email))
	require.Equal(t, before, email)
	hint, err := source.Next(ctx)
	require.NoError(t, err)
	require.NotNil(t, hint)
	require.Equal(t, subject, hint.IdentityID)

	runOne()
	require.NoError(t, pool.QueryRow(ctx, `SELECT email FROM "user" WHERE id=$1`, binding.ActorID).Scan(&email))
	require.Equal(t, after, email)
	var methods []string
	require.NoError(t, pool.QueryRow(ctx, `SELECT credential_types FROM identity_binding WHERE provider='kratos' AND external_id=($1::uuid)::text`,
		subject).Scan(&methods))
	require.NotContains(t, methods, "webauthn", "the e-mail identifier's key-less WebAuthn entry is no second factor (#395)")
	hint, err = source.Next(ctx)
	require.NoError(t, err)
	require.Nil(t, hint)
}

type captureProviderAfterRead struct {
	identity.Provider
	afterRead func()
}

func (p *captureProviderAfterRead) Identity(ctx context.Context, id uuid.UUID) (*identity.Identity, error) {
	observed, err := p.Provider.Identity(ctx, id)
	if err == nil && p.afterRead != nil {
		p.afterRead()
		p.afterRead = nil
	}
	return observed, err
}

type captureAckThenStop struct {
	app.IdentityCaptureSource
	stop context.CancelFunc
}

func (s captureAckThenStop) Ack(ctx context.Context, id uuid.UUID, hints []int64) (int64, error) {
	count, err := s.IdentityCaptureSource.Ack(ctx, id, hints)
	s.stop()
	return count, err
}

func TestIdentityCaptureWorkerAcknowledgesProviderDeletionAndRetainsTheActor(t *testing.T) {
	// Serial: it starts a Kratos container.
	providerFixture := testkit.KratosCapture(t)
	pool := testkit.RegistryDatabase(t)
	ctx := app.WithServiceCaller(app.WithActor(t.Context(), app.ActorContext{Requester: captureCore, Effective: captureCore}))
	registry, err := LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store := captureRuntimeStore(t, ctx, pool, registry)
	const email = "capture-worker@example.test"
	provider := kratos.NewClient(providerFixture.AdminURL, providerFixture.PublicURL)
	providerSubject := createCaptureProviderSubject(t, providerFixture.AdminURL, email, "active")
	const deletedEmail = "capture-removed-before-poll@example.test"
	deletedBeforePoll := createCaptureProviderSubject(t, providerFixture.AdminURL, deletedEmail, "active")
	require.NoError(t, provider.DeleteIdentity(ctx, deletedBeforePoll))
	actor, err := testkit.SeedUserGraph(ctx, pool, &user.User{
		Email: email, FirstName: "Capture", LastName: "Worker", KratosIdentityID: &providerSubject,
	}, "Capture Worker")
	require.NoError(t, err)
	var queued int
	require.NoError(t, providerFixture.Owner.QueryRow(ctx, `SELECT count(*) FROM kratos_outbox WHERE identity_id=$1`, providerSubject).Scan(&queued))
	require.Positive(t, queued)

	source, err := kratoscapture.Open(ctx, providerFixture.CaptureDSN)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, source.Close(context.WithoutCancel(ctx))) })
	logCore, capturedLogs := observer.New(zap.ErrorLevel)
	service := app.IdentityCaptureService{Source: source, Repository: store, Identities: provider, Logger: zap.New(logCore),
		Registration: app.IdentityProvisioner{Repository: store, Provider: provider, Timeout: 5 * time.Second, CoreServiceActor: captureCore}}
	const invalidEmail = "capture-invalid-name@example.test"
	invalid := createCaptureProviderSubject(t, providerFixture.AdminURL, invalidEmail, "active")
	// A direct database edit deliberately bypasses Kratos's live schema.
	_, err = providerFixture.Owner.Exec(ctx, `UPDATE identities SET traits=jsonb_set(traits::jsonb,'{name,first}',to_jsonb($1::text))
WHERE id=$2`, strings.Repeat("界", 130), invalid)
	require.NoError(t, err)
	valid := createCaptureProviderSubject(t, providerFixture.AdminURL, "capture-valid-name@example.test", "active")
	require.NoError(t, service.Bootstrap(ctx))
	completed, err := store.IdentityCaptureBootstrap(ctx)
	require.NoError(t, err)
	require.NotNil(t, completed)
	_, err = store.IdentityCaptureBinding(ctx, invalid)
	require.ErrorIs(t, err, domain.ErrNotFound)
	validBinding, err := store.IdentityCaptureBinding(ctx, valid)
	require.NoError(t, err)
	require.Equal(t, "bound", validBinding.State)
	entries := capturedLogs.FilterMessage("identity capture cannot provision unbound identity").All()
	require.Len(t, entries, 1)
	entry := entries[0]
	require.Equal(t, invalid.String(), entry.ContextMap()["identityID"])
	require.Equal(t, "invalid_registration_traits", entry.ContextMap()["reason"])
	require.Equal(t, uint64(1), entry.ContextMap()["identity_capture_provision_refusals_total"])

	worker, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { result <- service.Run(worker, 100*time.Millisecond) }()
	waitForStop := func() error {
		t.Helper()
		select {
		case failure := <-result:
			return failure
		case <-time.After(5 * time.Second):
			t.Fatal("capture worker did not stop")
			return nil
		}
	}
	stopped := false
	t.Cleanup(func() {
		cancel()
		if !stopped {
			require.ErrorIs(t, waitForStop(), context.Canceled)
		}
	})
	pending := func(subject uuid.UUID) (int, error) {
		var count int
		err := providerFixture.Owner.QueryRow(ctx, `SELECT count(*) FROM kratos_outbox WHERE identity_id=$1`, subject).Scan(&count)
		return count, err
	}
	require.Eventually(t, func() bool {
		count, err := pending(providerSubject)
		return err == nil && count == 0
	}, 15*time.Second, 30*time.Millisecond, "the real provider insert hint was acknowledged")

	_, err = pool.Exec(ctx, `UPDATE identity_binding SET state='unconfirmed' WHERE actor_id=$1`, actor)
	require.NoError(t, err)
	patchCaptureProviderSubject(t, providerFixture.AdminURL, providerSubject, "/traits/name/first", "Observed")
	require.Eventually(t, func() bool {
		binding, err := store.IdentityCaptureBinding(ctx, providerSubject)
		count, pendingErr := pending(providerSubject)
		return err == nil && pendingErr == nil && binding.State == "bound" && count == 0
	}, 15*time.Second, 30*time.Millisecond, "a confirmed observation rebinds the unconfirmed identity")

	require.NoError(t, provider.DeleteIdentity(ctx, providerSubject))
	require.Eventually(t, func() bool {
		binding, err := store.IdentityCaptureBinding(ctx, providerSubject)
		if err != nil || binding.State != "deleted" {
			return false
		}
		count, err := pending(providerSubject)
		return err == nil && count == 0
	}, 15*time.Second, 30*time.Millisecond, "the worker committed the deletion before acknowledging the provider hint")
	require.Eventually(t, func() bool {
		count, err := pending(deletedBeforePoll)
		return err == nil && count == 0
	}, 5*time.Second, 30*time.Millisecond, "provider-confirmed absence drains the earlier unbound registration hint and its deletion")
	var provisioned bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM "user" WHERE email=$1)`, deletedEmail).Scan(&provisioned))
	require.False(t, provisioned)
	var retained bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM "user" WHERE id=$1)`, actor).Scan(&retained))
	require.True(t, retained)

	const inactiveEmail = "capture-inactive@example.test"
	inactive := createCaptureProviderSubject(t, providerFixture.AdminURL, inactiveEmail, "inactive")
	waitUntilDrained := func(subject uuid.UUID) {
		t.Helper()
		require.Eventually(t, func() bool {
			count, err := pending(subject)
			return err == nil && count == 0
		}, 5*time.Second, 30*time.Millisecond)
	}
	waitUntilDrained(invalid)
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM "user" WHERE email=$1)`, invalidEmail).Scan(&provisioned))
	require.False(t, provisioned)
	patchCaptureProviderSubject(t, providerFixture.AdminURL, invalid, "/traits/name/first", "Valid")
	waitUntilDrained(invalid)
	_, err = store.IdentityCaptureBinding(ctx, invalid)
	require.NoError(t, err, "a corrected provider trait is eligible on its next hint")

	waitUntilDrained(inactive)
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM "user" WHERE email=$1)`, inactiveEmail).Scan(&provisioned))
	require.False(t, provisioned)
	patchCaptureProviderSubject(t, providerFixture.AdminURL, inactive, "/state", "active")
	waitUntilDrained(inactive)
	binding, err := store.IdentityCaptureBinding(ctx, inactive)
	require.NoError(t, err, "later activation provisions an unbound active identity")
	require.Equal(t, "bound", binding.State)

	const conflictEmail = "capture-conflict@example.test"
	oldProvider := uuid.New()
	conflictedActor, err := testkit.SeedUserGraph(ctx, pool, &user.User{
		Email: conflictEmail, FirstName: "Existing", LastName: "Subject", KratosIdentityID: &oldProvider,
	}, "Existing Subject")
	require.NoError(t, err)
	priorRefusals := capturedLogs.FilterMessage("identity capture cannot provision unbound identity").Len()
	conflict := createCaptureProviderSubject(t, providerFixture.AdminURL, conflictEmail, "active")
	waitUntilDrained(conflict)
	_, err = store.IdentityCaptureBinding(ctx, conflict)
	require.ErrorIs(t, err, domain.ErrNotFound)
	entries = capturedLogs.FilterMessage("identity capture cannot provision unbound identity").
		FilterField(zap.String("identityID", conflict.String())).All()
	require.NotEmpty(t, entries)
	for index, entry := range entries {
		require.Equal(t, conflict.String(), entry.ContextMap()["identityID"])
		require.Equal(t, "permanent_provisioning_conflict", entry.ContextMap()["reason"])
		require.EqualValues(t, priorRefusals+index+1, entry.ContextMap()["identity_capture_provision_refusals_total"])
	}
	patchCaptureProviderSubject(t, providerFixture.AdminURL, conflict, "/traits/email", "capture-conflict-resolved@example.test")
	waitUntilDrained(conflict)
	separate, err := store.IdentityCaptureBinding(ctx, conflict)
	require.NoError(t, err, "later hint can resolve a previously conflicting identity")
	require.NotEqual(t, conflictedActor, separate.ActorID)

	older := inactive
	olderActor := binding.ActorID
	pendingCommit, err := providerFixture.Owner.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = pendingCommit.Rollback(ctx) }()
	written, err := pendingCommit.Exec(ctx, `UPDATE identities SET traits=jsonb_set(traits::jsonb,'{accepted_terms}','true'),
updated_at=now() WHERE id=$1`, older)
	require.NoError(t, err)
	require.EqualValues(t, 1, written.RowsAffected())
	newer := createCaptureProviderSubject(t, providerFixture.AdminURL, "capture-higher@example.test", "active")
	waitUntilDrained(newer)
	_, err = store.IdentityCaptureBinding(ctx, newer)
	require.NoError(t, err)
	require.NoError(t, pendingCommit.Commit(ctx))
	waitUntilDrained(older)
	var terms bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT terms FROM "user" WHERE id=$1`, olderActor).Scan(&terms))
	require.True(t, terms, "a higher committed hint does not skip a lower id committed later")

	_, err = providerFixture.Owner.Exec(ctx, `ALTER TABLE identities DISABLE TRIGGER kratos_capture_identities`)
	require.NoError(t, err)
	failure := waitForStop()
	stopped = true
	require.ErrorContains(t, failure, "identity capture poll readiness")
	_, err = kratoscapture.Open(ctx, providerFixture.CaptureDSN)
	require.Error(t, err, "a stopped worker cannot start while the provider capture trigger is disabled")
	missed := createCaptureProviderSubject(t, providerFixture.AdminURL, "capture-repaired@example.test", "active")
	_, err = providerFixture.Owner.Exec(ctx, `DELETE FROM kratos_outbox WHERE identity_id=$1`, missed)
	require.NoError(t, err)
	before, err := store.IdentityCaptureBootstrap(ctx)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NoError(t, providerFixture.Install(ctx))
	require.NoError(t, service.Bootstrap(ctx))
	repaired, err := store.IdentityCaptureBootstrap(ctx)
	require.NoError(t, err)
	require.NotNil(t, repaired)
	require.True(t, repaired.After(*before))
	binding, err = store.IdentityCaptureBinding(ctx, missed)
	require.NoError(t, err, "the repaired provider directory recovers an identity whose hint was lost")
	require.Equal(t, "bound", binding.State)
}

func createCaptureProviderSubject(t *testing.T, adminURL, email, state string) uuid.UUID {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, adminURL+"/admin/identities", strings.NewReader(
		fmt.Sprintf(`{"schema_id":"default","state":%q,"traits":{"email":%q,"accepted_terms":true,"name":{"first":"Capture","last":"Subject"}},
 "verifiable_addresses":[{"value":%[2]q,"via":"email","verified":true,"status":"completed"}]}`, state, email)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	require.Equal(t, http.StatusCreated, response.StatusCode)
	var created struct {
		ID uuid.UUID `json:"id"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&created))
	return created.ID
}

// patchCaptureProviderSubject changes one provider field; a changed address arrives verified, as a provisioned subject's does.
func patchCaptureProviderSubject(t *testing.T, adminURL string, subject uuid.UUID, path, value string) {
	t.Helper()
	ops := fmt.Sprintf(`{"op":"replace","path":%q,"value":%q}`, path, value)
	if path == "/traits/email" {
		ops += fmt.Sprintf(`,{"op":"replace","path":"/verifiable_addresses","value":[{"value":%q,"via":"email","verified":true,"status":"completed"}]}`, value)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, adminURL+"/admin/identities/"+subject.String(),
		strings.NewReader("["+ops+"]"))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json-patch+json")
	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	require.Equal(t, http.StatusOK, response.StatusCode)
}
