package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
	importreceipt "github.com/alkem-io/server-go/cmd/importer/receipt"
	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestImporterOtherHistoricalAuditCategories(t *testing.T) {
	f := newImportFixture(t, "Audit contributor")
	ctx := t.Context()
	operation, deletion, unknown, outcomeOnly, rejected, resource := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	subject := f.users[0].ID
	_, err := f.source.Exec(ctx, `ALTER TYPE platform_audit_category ADD VALUE 'authentication'`)
	require.NoError(t, err)
	_, err = f.source.Exec(ctx, `INSERT INTO platform_audit_entry
 (id,"rowId",category,"subjectUserId","initiatorUserId","initiatorRole",outcome,details)
 VALUES($1,1,'platform_operations',$2,$2,'self','operation_succeeded','{"action":"fixture-operation","result":42}'),
 ($3,2,'account_deletion',$2,$2,'self','account_deleted','{"source":"fixture"}'),
 ($4,3,'authentication',$2,$2,'self','observed','{"action":"fixture-auth"}'),
 ($5,4,'authentication',$2,$2,'self','configuration_changed','{}'),
 ($6,5,'platform_role_assignment',$2,$2,'self','role_grant_rejected','{}'),($7,6,'platform_resource',$2,$2,'self','configuration_changed','{}')`,
		operation, subject, deletion, unknown, outcomeOnly, rejected, resource)
	require.NoError(t, err)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	var category, action, outcome string
	var actor uuid.UUID
	var payload []byte
	const row = `SELECT category,action,outcome,subject_id,payload FROM audit_entry WHERE id=$1`
	require.NoError(t, f.target.QueryRow(ctx, row, operation).Scan(&category, &action, &outcome, &actor, &payload))
	require.Equal(t, "platform_operations", category)
	require.Equal(t, "fixture-operation", action)
	require.Equal(t, "operation_succeeded", outcome)
	require.Equal(t, subject, actor)
	require.JSONEq(t, `{"action":"fixture-operation","result":42}`, string(payload))
	require.NoError(t, f.target.QueryRow(ctx, row, deletion).Scan(&category, &action, &outcome, &actor, &payload))
	require.Equal(t, "actor_parked", category)
	require.Equal(t, "account_deleted", action)
	require.Equal(t, "account_deleted", outcome)
	require.JSONEq(t, `{"source":"fixture"}`, string(payload))
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var receipt struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &receipt))
	require.EqualValues(t, 6, receipt.Counts["audit_entry"].Read)
	require.EqualValues(t, 6, receipt.Counts["audit_entry"].Written) // authentication is declared
	require.Equal(t, actors.Count{Read: 2, Written: 2, SkippedIDs: []uuid.UUID{}}, receipt.Counts["audit/category/authentication"])
	require.NoError(t, f.target.QueryRow(ctx, row, unknown).Scan(&category, &action, &outcome, &actor, &payload))
	require.Equal(t, "authentication", category)
	require.Equal(t, "fixture-auth", action)
	require.Equal(t, "observed", outcome)
	require.JSONEq(t, `{"action":"fixture-auth"}`, string(payload))
	// The second-factor writer records no details.action: the action is its recorded outcome.
	require.NoError(t, f.target.QueryRow(ctx, row, outcomeOnly).Scan(&category, &action, &outcome, &actor, &payload))
	require.Equal(t, "authentication", category)
	require.Equal(t, "configuration_changed", action)
	require.Equal(t, "configuration_changed", outcome)
	// So do the role and resource writers for every outcome, including a rejected grant (S19: every legacy row imports).
	for id, want := range map[uuid.UUID][2]string{rejected: {"platform_role_assignment", "role_grant_rejected"}, resource: {"platform_resource", "configuration_changed"}} {
		require.NoError(t, f.target.QueryRow(ctx, row, id).Scan(&category, &action, &outcome, &actor, &payload))
		require.Equal(t, [3]string{want[0], want[1], want[1]}, [3]string{category, action, outcome})
	}
}

func TestImporterInboxHistoryAndRefusals(t *testing.T) {
	f := newImportFixture(t, "Inbox actor", "Inbox recipient")
	ctx := t.Context()
	recipient, actor := f.users[1].ID, f.users[0].ID
	recent, pruned, unmapped, leads := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	missingReference, missingRoom := uuid.New(), uuid.New()
	_, err := f.source.Exec(ctx, `INSERT INTO in_app_notification
 (id,version,"rowId",type,state,category,"triggeredAt","receiverID","triggeredByID",payload)
 VALUES($1,1,1,'USER_MESSAGE','read','messages',now() AT TIME ZONE 'UTC',$4,$5,'{"discard":"old frozen display"}'),
 ($2,1,2,'USER_MESSAGE','unread','messages',(now()-interval '3 days') AT TIME ZONE 'UTC',$4,$5,'{}'),
 ($3,1,3,'UNKNOWN_EVENT','unread','messages',now() AT TIME ZONE 'UTC',$4,$5,'{}'),
 ($6,1,4,'SPACE_LEAD_COMMUNICATION_MESSAGE','unread','space',now() AT TIME ZONE 'UTC',$4,$5,'{}')`,
		recent, pruned, unmapped, recipient, actor, leads)
	require.NoError(t, err)
	body := "Callout comments"
	callout := f.textCallout(t, f.spaces[0], &actor, "published", &body)
	f.exec(t, `INSERT INTO room(id,version,"messagesCount",type,"displayName") VALUES($1,1,0,'callout','Empty comments room');
 UPDATE callout SET "commentsId"=$1 WHERE id=$2;
 INSERT INTO in_app_notification
 (id,version,"rowId",type,state,category,"triggeredAt","receiverID","triggeredByID","roomID",payload)
 VALUES($3,1,5,'USER_MESSAGE','unread','messages',now() AT TIME ZONE 'UTC',$4,$5,$1,'{}')`,
		missingRoom, callout, missingReference, recipient, actor)
	configPath := filepath.Join(t.TempDir(), "alkemio.yml")
	require.NoError(t, os.WriteFile(configPath, []byte("core: {notifications: {inbox: {days: 2, cap: 1}}}\n"), 0o600))
	t.Setenv("ALKEMIO_CONFIG_PATH", configPath)
	f.bindDSNs(t)
	output, err := f.run(t, f.synapseCapture(t, map[uuid.UUID]bool{missingRoom: false})...)
	require.NoError(t, err, string(output))

	var id uuid.UUID
	var sequence int64
	var state, purpose string
	var payload []byte
	require.NoError(t, f.target.QueryRow(ctx, `SELECT n.id,n.outbox_id,n.state,t.name,n.payload FROM notification n JOIN attribute_type t ON t.id=n.type_id WHERE n.recipient_id=$1`,
		recipient).Scan(&id, &sequence, &state, &purpose, &payload))
	require.Equal(t, "read", state)
	require.Equal(t, "message_received", purpose)
	require.Equal(t, uuid.NewSHA1(recipient, []byte(fmt.Sprintf("%d:%s", sequence, purpose))), id)
	require.JSONEq(t, fmt.Sprintf(`{"refs":{"actors":["%s"]}}`, actor), string(payload))
	var noDelivery bool
	require.NoError(t, f.target.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM outbox) AND NOT EXISTS(SELECT FROM notification_delivery)`).Scan(&noDelivery))
	require.True(t, noDelivery)
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var receipt struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &receipt))
	require.EqualValues(t, 5, receipt.Counts["NOT04"].Read)
	require.EqualValues(t, 2, receipt.Counts["NOT04"].Written)
	require.Equal(t, []uuid.UUID{unmapped}, receipt.Counts["NOT04"].Refusals["unmapped_purpose"].IDs)
	require.Equal(t, []uuid.UUID{leads}, receipt.Counts["NOT04"].Refusals["space_lead_message_dropped"].IDs)
	require.Equal(t, []uuid.UUID{pruned}, receipt.Counts["notification/pruned"].AlteredIDs)
	require.Equal(t, []importreceipt.ReferenceFailure{{SourceID: missingReference, Family: "room", ReferenceID: &missingRoom}},
		receipt.Counts["NOT04"].ReferenceFailures)
}

func TestImporterWebPushRefusesUndeclaredStatus(t *testing.T) {
	f := newImportFixture(t, "Push owner")
	ctx := t.Context()
	id, invalid := uuid.New(), uuid.New()
	_, err := f.source.Exec(ctx, `INSERT INTO push_subscription
 (id,version,endpoint,p256dh,auth,status,"userId") VALUES
 ($1,1,'https://push.fixture/active','fixture-p256dh','fixture-auth','active',$3),
 ($2,1,'https://push.fixture/unknown','fixture-p256dh','fixture-auth','unknown',$3)`, id, invalid, f.users[0].ID)
	require.NoError(t, err)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	var active uuid.UUID
	require.NoError(t, f.target.QueryRow(ctx, `SELECT id FROM push_subscription WHERE status='active'`).Scan(&active))
	require.Equal(t, id, active)
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "fixture-p256dh")
	require.NotContains(t, string(output), "fixture-auth")
	var receipt struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &receipt))
	require.EqualValues(t, 2, receipt.Counts["NOT02"].Read)
	require.EqualValues(t, 1, receipt.Counts["NOT02"].Written)
	require.Equal(t, []uuid.UUID{invalid}, receipt.Counts["NOT02"].Refusals["unknown_status"].IDs)
}

func TestImporterSpaceUpdateInboxText(t *testing.T) {
	f := newImportFixture(t, "Update author", "Inbox recipient")
	ctx := t.Context()
	author, recipient := f.users[0].ID, f.users[1].ID
	room, communication, refused := uuid.New(), uuid.New(), uuid.New()
	f.exec(t, `INSERT INTO room(id,version,"messagesCount",type,"displayName") VALUES($1,1,1,'updates','Fixture updates');
 INSERT INTO communication(id,version,"spaceID","displayName","updatesId") VALUES($2,1,$3,'Fixture updates',$1);
 UPDATE community SET "communicationId"=$2 WHERE id=(SELECT "communityId" FROM space WHERE id=$3::uuid);
 INSERT INTO in_app_notification(id,version,"rowId",type,state,category,"triggeredAt","receiverID","triggeredByID",payload,"spaceID","messageID")
 VALUES($4,1,1,'SPACE_COMMUNICATION_UPDATE','read','space',now() AT TIME ZONE 'UTC',$5,$6,'{}',$3::uuid,'$update'),
 ($7,1,2,'SPACE_COMMUNICATION_UPDATE','read','space',now() AT TIME ZONE 'UTC',$5,$6,'{}',$8,'$update')`,
		room, communication, f.spaces[0], uuid.New(), recipient, author, refused, f.spaces[1])
	snapshot := testkit.EmptyDatabase(t)
	_, err := snapshot.Exec(ctx, chatImportSnapshotSchema+`
 INSERT INTO rooms VALUES('!updates:fixture.internal');
 INSERT INTO room_aliases VALUES('#'||$1::uuid::text||':fixture.internal','!updates:fixture.internal');
 INSERT INTO events VALUES('$update','!updates:fixture.internal','m.room.message',1712345678000,1,'@'||$2::uuid::text||':fixture.internal',NULL,NULL,true,false);
 INSERT INTO event_json VALUES('$update','!updates:fixture.internal','{"type":"m.room.message","content":{"msgtype":"m.text","body":"Fixture update text"}}','{}');`,
		pgx.QueryExecModeSimpleProtocol, room, author)
	require.NoError(t, err)
	f.bindDSNs(t)
	synapseDSN := filepath.Join(f.dir, "synapse.dsn")
	writeFixtureDSN(t, synapseDSN, snapshot)
	output, err := f.run(t, "--synapse-dsn-file", synapseDSN)
	require.NoError(t, err, string(output))

	space := f.importedSpaceID(t, f.spaces[0])
	_, err = f.target.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,issued_by)
 VALUES($1,$2,'member',$1) ON CONFLICT DO NOTHING`, recipient, space)
	require.NoError(t, err)
	store := postgres.NewStore(pgscope.New(f.target), config.DefaultCorePolicy())
	api := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers:  &resolver.Resolver{Svc: &app.Services{Notifications: &app.NotificationService{Repo: store.Notifications()}}},
		Directives: resolver.Directives(),
	}), false, false)
	request := httptest.NewRequestWithContext(app.WithActor(ctx, app.ActorContext{Requester: recipient, Effective: recipient}),
		http.MethodPost, "/graphql", bytes.NewBufferString(`{"query":"{notifications{edges{node{payload messageText}}}}"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	api.ServeHTTP(response, request)
	var message uuid.UUID
	require.NoError(t, f.target.QueryRow(ctx, `SELECT id FROM message WHERE scope_id=$1`, room).Scan(&message))
	var result struct {
		Data   map[string]json.RawMessage
		Errors []json.RawMessage
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	require.Empty(t, result.Errors)
	require.JSONEq(t, fmt.Sprintf(`{"edges":[{"node":{"messageText":"Fixture update text",
 "payload":{"refs":{"actors":[%q],"spaces":[%q],"rooms":[%q],"messages":[%q]}}}}]}`, author, space, room, message), string(result.Data["notifications"]))
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &report))
	require.Equal(t, []uuid.UUID{refused}, report.Counts["NOT04"].Refusals["missing_updates_room"].IDs)
}

func TestImporterInboxOutcomesAndActorOrder(t *testing.T) {
	f := newImportFixture(t, "Performer", "Subject")
	performer, subject := f.users[0].ID, f.users[1].ID
	if performer.String() < subject.String() {
		performer, subject = subject, performer
	}
	f.exec(t, `INSERT INTO in_app_notification
 (id,version,"rowId",type,state,category,"triggeredAt","receiverID","triggeredByID",payload,"userID","contributorActorId")
 SELECT uuid_generate_v4(),1,position,event,'read','space',
 (now()+position*interval '1 second') AT TIME ZONE 'UTC',$1,$2,'{}',$1,$2
 FROM unnest(ARRAY['ORGANIZATION_ADMIN_ASSOCIATE_INVITATION_ACCEPTED','ORGANIZATION_ADMIN_ASSOCIATE_INVITATION_DECLINED',
 'SPACE_ADMIN_USER_COMMUNITY_INVITATION_ACCEPTED','SPACE_ADMIN_USER_COMMUNITY_INVITATION_DECLINED',
 'SPACE_ADMIN_VIRTUAL_COMMUNITY_INVITATION_DECLINED','USER_SPACE_COMMUNITY_APPLICATION_DECLINED',
 'USER_SPACE_COMMUNITY_JOINED','USER_ORGANIZATION_ASSOCIATE_APPLICATION_APPROVED',
 'USER_ORGANIZATION_ASSOCIATE_APPLICATION_DECLINED']) WITH ORDINALITY AS event(event,position)`, subject, performer)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))

	rows, err := f.target.Query(t.Context(), `SELECT t.name,n.payload FROM notification n
 JOIN attribute_type t ON t.id=n.type_id WHERE n.recipient_id=$1 ORDER BY n.created_at`, subject)
	require.NoError(t, err)
	defer rows.Close()
	for _, expected := range []struct{ purpose, outcome string }{
		{"organization_admin_associate_invitation_response", "accepted"},
		{"organization_admin_associate_invitation_response", "declined"},
		{"space_admin_community_invitation_response", "accepted"},
		{"space_admin_community_invitation_response", "declined"},
		{"space_admin_community_invitation_response", "declined"},
		{"user_membership_space_community_joined", "declined"},
		{"user_membership_space_community_joined", ""},
		{"user_membership_organization_associate_application_decided", "accepted"},
		{"user_membership_organization_associate_application_decided", "declined"},
	} {
		require.True(t, rows.Next(), expected.purpose)
		var purpose string
		var payload []byte
		require.NoError(t, rows.Scan(&purpose, &payload))
		require.Equal(t, expected.purpose, purpose)
		want := map[string]any{"refs": map[string]any{"actors": []uuid.UUID{performer, subject}}}
		if expected.outcome != "" {
			want["outcome"] = expected.outcome
		}
		wire, err := json.Marshal(want)
		require.NoError(t, err)
		assert.JSONEq(t, string(wire), string(payload), "%s with outcome %q", expected.purpose, expected.outcome)
	}
	require.False(t, rows.Next())
	require.NoError(t, rows.Err())
}
