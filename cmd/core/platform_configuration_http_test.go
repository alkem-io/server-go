package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestPlatformSettingsAndWellKnownContributorRefreshOtherCoreOverHTTP(t *testing.T) {
	// Serial: starts its own service containers.
	brokerURL := runtimeStartupNATS(t)
	var store *postgres.Store
	var writerSnapshot *app.PublicConfig
	f := newFileFixture(t, func(s *app.Services, db *postgres.Store) { store, writerSnapshot = db, s.Config.(*app.PublicConfig) })
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	doc, err := writerSnapshot.Config(ctx)
	require.NoError(t, err)
	other, err := app.NewPublicConfig(ctx, store, app.ConfigOptions{Authentication: doc.Authentication, AuthProviders: doc.AuthProviders, Links: doc.Links})
	require.NoError(t, err)
	require.NoError(t, followPlatformConfiguration(ctx, testBroker(t, brokerURL), other, zap.NewNop()))
	require.NoError(t, followPlatformConfiguration(ctx, testBroker(t, brokerURL), writerSnapshot, zap.NewNop()))

	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'settings-admin')`, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `
UPDATE entity_attribute a SET value=a.value || '{"security":{"second_factor_required_for_platform_roles":false},"notificationEmailBlacklist":["old invalid entry"]}'
FROM attribute_type t WHERE a.attribute_type_id=t.id AND t.namespace='core' AND t.name='platform_settings'`)
	require.NoError(t, err)
	const setting = `mutation($id:UUID!,$setting:JSON!){setAttribute(input:{entity:$id,namespace:"core",name:"platform_settings",value:$setting}){id entityType}}`
	save := func(actor uuid.UUID, value string) fileAnswer {
		return f.do(t, actor, setting, map[string]any{"id": entity.PlatformID, "setting": json.RawMessage(value)})
	}
	const blocked = "someone@example.test"
	require.Equal(t, []string{"FORBIDDEN"}, save(f.outsider, `{"iframe_allowlist":[]}`).codes())
	require.Equal(t, []string{"VALIDATION"}, save(f.admin, `{"notificationEmailBlacklist":["line\nbreak@example.test"]}`).codes())
	require.Equal(t, []string{"VALIDATION"}, save(f.admin, `{"security":{"second_factor_required_for_platform_roles":true}}`).codes())

	var agent uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_agent_graph(
  (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),NULL,'Designation target',
  'expert','{}','owned',p_created_by=>$1)->>'agent_id')::uuid`, f.admin).Scan(&agent))
	const marker = `mutation($type:VirtualContributorWellKnown!,$id:UUID!){
  setPlatformWellKnownVirtualContributor(mappingData:{wellKnown:$type,virtualContributorID:$id}){mappings{wellKnown virtualContributorID}}}`
	mark := func(caller, target uuid.UUID, name string) fileAnswer {
		return f.do(t, caller, marker, map[string]any{"id": target, "type": name})
	}
	require.Equal(t, []string{"FORBIDDEN"}, mark(f.outsider, agent, "CHAT_GUIDANCE").codes())
	require.Equal(t, []string{"NOT_FOUND"}, mark(f.admin, f.member, "CHAT_GUIDANCE").codes())

	coreID, err := coreServiceActor(ctx, store)
	require.NoError(t, err)
	core := app.WithActor(ctx, app.ActorContext{Requester: coreID, Effective: coreID})
	require.NoError(t, serveWithOutbox(core, store, coreOutbox{}, testBroker(t, brokerURL), zap.NewNop(), func(ctx context.Context) error {
		require.Empty(t, save(f.admin, `{"iframe_allowlist":["https://embed.example.test"]}`).Errors)
		require.Empty(t, save(f.admin, `{"notificationEmailBlacklist":["SOMEONE@example.test","old invalid entry"]}`).Errors)
		require.Empty(t, save(f.admin, `{"notificationEmailBlacklist":["SOMEONE@example.test"]}`).Errors)
		require.Empty(t, mark(f.admin, agent, "CHAT_GUIDANCE").Errors)
		second := mark(f.admin, agent, "STEWARD_OWNERSHIP_EXPERT")
		require.Empty(t, second.Errors)
		require.Contains(t, string(second.Data), "STEWARD_OWNERSHIP_EXPERT")
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			fresh, err := other.Config(ctx)
			if assert.NoError(c, err) {
				assert.Equal(c, []string{"https://embed.example.test"}, fresh.IframeAllowlist)
				assert.Equal(c, &agent, fresh.Pointers.GuidanceVirtualContributor)
			}
			denied, err := other.BlocksNotificationEmail(ctx, blocked)
			assert.NoError(c, err)
			assert.True(c, denied)
		}, 8*time.Second, 25*time.Millisecond)
		public := f.do(t, f.outsider, `{config{iframeAllowlist pointers{guidanceVirtualContributor}}}`, nil)
		require.Empty(t, public.Errors)
		require.NotContains(t, string(public.Data), blocked)
		require.NotContains(t, string(public.Data), "notificationEmailBlacklist")

		mailbox := notificationTransports{blocksEmail: other.BlocksNotificationEmail}
		require.ErrorIs(t, mailbox.sendTo(ctx, "smtp", "SOMEONE@example.test", "", nil, nil), app.ErrNotificationEmailBlocked)
		var auditCount, outboxCount int
		require.NoError(t, f.pool.QueryRow(ctx, `
SELECT (SELECT count(*) FROM audit_entry WHERE category='platform_configuration' AND initiator_id=$1),
       (SELECT count(*) FROM outbox WHERE kind=$2)`, f.admin, app.PlatformSettingsChanged).Scan(&auditCount, &outboxCount))
		require.Equal(t, 5, auditCount)
		require.Equal(t, 5, outboxCount)
		_, err := f.pool.Exec(ctx, `UPDATE outbox SET published_at=now()-interval '8 days' WHERE kind=$1`, app.PlatformSettingsChanged)
		require.NoError(t, err)
		require.NoError(t, store.SweepExpiredPublishedOutbox(ctx))
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE category='outbox' AND action='abandoned'`).Scan(&auditCount))
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind=$1`, app.PlatformSettingsChanged).Scan(&outboxCount))
		require.Zero(t, auditCount)
		require.Zero(t, outboxCount)
		return nil
	}))
}

func TestGenericSettingsCannotWritePlatformSettingsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFileFixture(t)
	ctx := t.Context()
	// Exercise the actor-target check after both privilege checks pass.
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
VALUES($1,platform_id(),'settings-admin'),($1,platform_id(),'content-full-access')`, f.admin)
	require.NoError(t, err)
	const stored = `SELECT a.value FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='platform_settings'`
	var before, after []byte
	require.NoError(t, f.pool.QueryRow(ctx, stored, entity.PlatformID).Scan(&before))

	const generic = `mutation($id:UUID!,$value:JSON!){setSettings(id:$id,namespace:"core",name:"platform_settings",value:$value){id}}`
	bypass := f.do(t, f.admin, generic, map[string]any{"id": entity.PlatformID,
		"value": json.RawMessage(`{"notificationEmailBlacklist":["Example@example.test","example@example.test"]}`)})
	require.Equal(t, []string{"VALIDATION"}, bypass.codes())
	require.NoError(t, f.pool.QueryRow(ctx, stored, entity.PlatformID).Scan(&after))
	require.JSONEq(t, string(before), string(after))
}

func TestPlatformLogoIsAPlatformSettingOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFileFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'settings-admin')`, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `
UPDATE entity_attribute a SET value=a.value || '{"iframe_allowlist":["https://seeded.example.test"],"notificationEmailBlacklist":["seeded@example.test"]}'
FROM attribute_type t WHERE a.attribute_type_id=t.id AND t.namespace='core' AND t.name='platform_settings'`)
	require.NoError(t, err)
	const setting = `mutation($id:UUID!,$setting:JSON!){setAttribute(input:{entity:$id,namespace:"core",name:"platform_settings",value:$setting}){id entityType}}`
	save := func(actor uuid.UUID, value string) fileAnswer {
		return f.do(t, actor, setting, map[string]any{"id": entity.PlatformID, "setting": json.RawMessage(value)})
	}
	stored := func() map[string]json.RawMessage {
		var value map[string]json.RawMessage
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.value FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='platform_settings'`, entity.PlatformID).Scan(&value))
		return value
	}
	before := stored()

	require.Equal(t, []string{"FORBIDDEN"}, save(f.outsider, `{"logo":"pride"}`).codes())
	require.NotContains(t, stored(), "logo")
	t.Run("a_logo_save_keeps_the_other_settings", func(t *testing.T) {
		require.Empty(t, save(f.admin, `{"logo":"halloween"}`).Errors)
		after := stored()
		require.JSONEq(t, `"halloween"`, string(after["logo"]))
		require.JSONEq(t, string(before["iframe_allowlist"]), string(after["iframe_allowlist"]))
		require.JSONEq(t, string(before["notificationEmailBlacklist"]), string(after["notificationEmailBlacklist"]))
	})
	t.Run("another_settings_save_keeps_the_logo", func(t *testing.T) {
		require.Empty(t, save(f.admin, `{"iframe_allowlist":["https://embed.example.test"]}`).Errors)
		require.JSONEq(t, `"halloween"`, string(stored()["logo"]))
	})
}
