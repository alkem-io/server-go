package main

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

// A park captured from a Kratos deactivation parks KEPT, leaves the identity inactive with its binding, appends no identity
// command and revokes the sessions and grants in its own transaction; a later reactivation in Kratos restores nothing.
func TestActorLifecycleKeepsTheIdentityOfAProviderDeactivation(t *testing.T) {
	// Serial: sets the environment for the test.
	f := newParkingDocumentFixture(t)
	capture := testkit.KratosCaptureWithMail(t)
	ctx := t.Context()
	require.NoError(t, capture.Install(ctx))
	const email = "lifecycle-deactivated@example.test"
	id := runtimeProviderIdentity(t, capture.AdminURL, email)
	_, err := f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2,'bound',now())`, f.outsider, id.String())
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE "user" SET email=$2 WHERE id=$1`, f.outsider, email)
	require.NoError(t, err)
	grant := uuid.New()
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
 SELECT $1,$1,id,'test-device',jsonb_build_object('requester',$1::uuid,'provider_subject',$2::uuid,
 'consent_request_id',$3::uuid,'client_id','element','state','live','bound_at',now())
 FROM attribute_type WHERE namespace='core' AND name='matrix_device'`, f.outsider, id, grant)
	require.NoError(t, err)
	cfg, err := documentTestConfig(t)
	require.NoError(t, err)
	cfg.Identity.KratosAdminURL, cfg.Identity.KratosPublicURL = capture.AdminURL, capture.PublicURL
	svc, err := buildSpacesServices(ctx, f.pool, f.store, cfg, zap.NewNop())
	require.NoError(t, err)
	provider := kratos.NewClient(capture.AdminURL, capture.PublicURL)
	runtime, err := openIdentityCapture(ctx, config.IdentityCapture{DatabaseURL: capture.CaptureDSN, PollInterval: 25 * time.Millisecond}, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { runtime.close(ctx, 5*time.Second, zap.NewNop()) })
	require.NoError(t, runtime.initialize(ctx, f.store, provider, svc.CoreServiceActor, 5*time.Second, zaptest.NewLogger(t, zaptest.Level(zap.WarnLevel))))
	workerContext, stopWorker := context.WithCancel(ctx)
	defer stopWorker()
	worker := make(chan error, 1)
	go func() { worker <- runtime.service.Run(workerContext, runtime.config.PollInterval) }()
	drained := func() bool {
		var pending int
		err := capture.Owner.QueryRow(ctx, `SELECT count(*) FROM kratos_outbox WHERE identity_id=$1`, id).Scan(&pending)
		return err == nil && pending == 0
	}

	require.NoError(t, provider.SetIdentityActive(ctx, id, false))
	require.Eventually(t, func() bool {
		var kept bool
		err := f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM parked_actor WHERE id=$1 AND mode='kept')`, f.outsider).Scan(&kept)
		return err == nil && kept && drained()
	}, 15*time.Second, 50*time.Millisecond, "the captured deactivation parks the user KEPT")
	var binding string
	var cutoff *time.Time
	var commands int
	var live bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT state,sessions_not_before FROM identity_binding WHERE actor_id=$1`, f.outsider).Scan(&binding, &cutoff))
	require.Equal(t, "bound", binding)
	require.NotNil(t, cutoff, "the park ends the Core sessions")
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind LIKE 'identity.%'
 AND kind IN ('identity.deactivate.v1','identity.delete.v1','identity.reactivate.v1')`, f.outsider).Scan(&commands))
	require.Zero(t, commands, "a park captured from Kratos appends no identity command")
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.entity_id=$1 AND t.name='matrix_device' AND a.value->>'state'='live')`, f.outsider).Scan(&live))
	require.False(t, live, "the park retires the Matrix/OIDC device grants")
	observed, err := provider.Identity(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "inactive", observed.State)

	stopWorker()
	require.ErrorIs(t, <-worker, context.Canceled)
	require.NoError(t, provider.SetIdentityActive(ctx, id, true))
	require.Eventually(t, func() bool { return !drained() }, 15*time.Second, 25*time.Millisecond, "the provider update emitted a reactivation hint")
	resumeContext, stopResumed := context.WithCancel(ctx)
	defer stopResumed()
	go func() { worker <- runtime.service.Run(resumeContext, runtime.config.PollInterval) }()
	require.Eventually(t, drained, 15*time.Second, 50*time.Millisecond, "the reactivation hint is acknowledged without a restore")
	var kind string
	var restored int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT entity_type::text FROM entity WHERE id=$1`, f.outsider).Scan(&kind))
	require.Equal(t, "parked_actor", kind, "a later reactivation in Kratos writes nothing")
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE subject_id=$1 AND category='actor_restored'`, f.outsider).Scan(&restored))
	require.Zero(t, restored)
	stopResumed()
	require.ErrorIs(t, <-worker, context.Canceled)

	// the provider's own commands: the reactivation reads back, and a deletion is final and repeatable
	observed, err = provider.Identity(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "active", observed.State)
	require.NoError(t, provider.DeleteIdentity(ctx, id))
	_, err = provider.Identity(ctx, id)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.NoError(t, provider.DeleteIdentity(ctx, id))
}
