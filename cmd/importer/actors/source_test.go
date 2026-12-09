package actors_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
	"github.com/alkem-io/server-go/internal/testkit"
)

const actorSourceDDL = `CREATE SCHEMA admitted;
CREATE TABLE actor(id uuid PRIMARY KEY,"createdDate" timestamptz,"profileId" uuid,"nameID" text NOT NULL DEFAULT 'fixture',
 "updatedDate" timestamptz NOT NULL DEFAULT now());
CREATE TABLE profile(id uuid PRIMARY KEY,"displayName" text,tagline text,description text,"updatedDate" timestamptz,"locationId" uuid);
CREATE TABLE location(id uuid PRIMARY KEY,city text,country text,"geoLocation" jsonb);
CREATE TABLE "user"(id uuid PRIMARY KEY,"accountID" uuid,"firstName" text,"lastName" text,
 email text,phone text,"authenticationID" uuid,"settingsId" uuid,"serviceProfile" boolean DEFAULT false,admitted boolean DEFAULT true);
CREATE TABLE user_settings(id uuid PRIMARY KEY,"homeSpace" jsonb,dashboard jsonb,notification jsonb,"languageOfferAnswered" boolean,communication jsonb,
 privacy jsonb,language text,assistant jsonb,"designVersion" integer);
CREATE TABLE organization(id uuid PRIMARY KEY,"accountID" uuid,"legalEntityName" text,
 domain text,website text,"contactEmail" text,settings jsonb,"verificationId" uuid);
CREATE TABLE organization_verification(id uuid PRIMARY KEY,"lifecycleId" uuid);
CREATE TABLE lifecycle(id uuid PRIMARY KEY,"machineState" text);
CREATE TABLE credential(id uuid PRIMARY KEY,"actorId" uuid,"resourceID" text,type text,admitted boolean DEFAULT true);
CREATE TABLE mcp_api_key(id uuid PRIMARY KEY,"userId" uuid,name text,"keyHash" text,scopes jsonb,
 "createdDate" timestamp,"expiresAt" timestamp,"lastUsedAt" timestamp,"lastUsedFromIp" text,
 "isActive" boolean,"updatedDate" timestamp,description text,admitted boolean DEFAULT true);
CREATE TABLE account(id uuid PRIMARY KEY);
CREATE TABLE knowledge_base(id uuid PRIMARY KEY);
CREATE TABLE ai_persona(id uuid PRIMARY KEY,engine text,prompt text,"externalConfig" text,
 "bodyOfKnowledgeLastUpdated" timestamp,"promptGraph" jsonb,admitted boolean DEFAULT true);
CREATE TABLE virtual_contributor(id uuid PRIMARY KEY,"accountId" uuid,"knowledgeBaseId" uuid,
 "aiPersonaID" uuid,"bodyOfKnowledgeType" text,"bodyOfKnowledgeID" text,"bodyOfKnowledgeDescription" text,
 "listedInStore" boolean,"searchVisibility" text,"dataAccessMode" text,settings jsonb,
 "interactionModes" text,"platformSettings" jsonb);
CREATE VIEW admitted.actor AS SELECT * FROM actor;
CREATE VIEW admitted.profile AS SELECT * FROM profile;
CREATE VIEW admitted.location AS SELECT * FROM location;
CREATE VIEW admitted."user" AS SELECT * FROM "user" WHERE admitted;
CREATE VIEW admitted.user_settings AS SELECT * FROM user_settings;
CREATE VIEW admitted.organization AS SELECT * FROM organization;
CREATE VIEW admitted.organization_verification AS SELECT * FROM organization_verification;
CREATE VIEW admitted.lifecycle AS SELECT * FROM lifecycle;
CREATE VIEW admitted.credential AS SELECT * FROM credential WHERE admitted;
CREATE VIEW admitted.mcp_api_key AS SELECT * FROM mcp_api_key WHERE admitted;
CREATE VIEW admitted.account AS SELECT * FROM account;
CREATE VIEW admitted.knowledge_base AS SELECT * FROM knowledge_base;
CREATE VIEW admitted.ai_persona AS SELECT * FROM ai_persona WHERE admitted;
CREATE VIEW admitted.virtual_contributor AS SELECT * FROM virtual_contributor;`

func sourceFixture(t *testing.T) pgx.Tx {
	t.Helper()
	pool := testkit.EmptyDatabase(t)
	_, err := pool.Exec(t.Context(), actorSourceDDL)
	require.NoError(t, err)
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })
	return tx
}

func TestUserPreparationPreservesBindingAndFalsePreferences(t *testing.T) {
	tx := sourceFixture(t)
	ctx := t.Context()
	id, account, profile, settings, auth := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	stamp := time.Date(2021, 5, 4, 3, 2, 1, 0, time.UTC)
	updated := time.Date(2022, 6, 5, 4, 3, 2, 0, time.UTC)
	_, err := tx.Exec(ctx, `INSERT INTO actor(id,"createdDate","profileId","updatedDate") VALUES($1,$2,$3,$4)`, id, stamp, profile, updated)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO profile VALUES($1,'Display',NULL,NULL,$2,NULL)`, profile, stamp)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO user_settings VALUES($1,NULL,
 '{"activityView":false}','{"sound":{"chatMessage":false,"inAppNotification":false}}',false,'{"allowOtherUsersToSendMessages":false}')`, settings)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO "user" VALUES($1,$2,'First','Last','fixture@example.test',NULL,$3,$4,true,true)`, id, account, auth, settings)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO actor(id,"createdDate","updatedDate") VALUES($1,'2010-01-01','2011-01-01Z');`, account)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO account VALUES($1)`, account)
	require.NoError(t, err)
	users, err := actors.ReadUsers(ctx, tx)
	require.NoError(t, err)
	require.Len(t, users, 1)
	u := users[0]
	require.Equal(t, id, u.ID)
	require.Equal(t, account, u.AccountID)
	require.Equal(t, auth, *u.AuthenticationID)
	require.True(t, stamp.Equal(u.CreatedAt))
	require.True(t, updated.Equal(u.UpdatedAt))
	require.True(t, time.Date(2011, 1, 1, 0, 0, 0, 0, time.UTC).Equal(u.AccountUpdatedAt))
	require.JSONEq(t, `{"dashboard":{"activity_view":false},"notification_sounds":{"chat_message":false,"in_app":false}}`, string(u.Settings))
	require.Empty(t, u.Capabilities)
	require.False(t, u.DesignVersion)
	require.True(t, u.ServiceProfile)
	_, err = tx.Exec(ctx, `UPDATE user_settings SET language='nl',"designVersion"=2,
 "homeSpace"='{"spaceID":"00000000-0000-0000-0000-0000000000aa","autoRedirect":true}',
 privacy='{"contributionRolesPubliclyVisible":false}',communication='{"allowOtherUsersToContactViaEmail":true}',
 assistant='{"enabledCapabilities":[{"capability":"search_content","enabled":true},{"capability":"create_whiteboard","enabled":false},{"capability":"analyze_whiteboard","enabled":true}]}'`)
	require.NoError(t, err)
	users, err = actors.ReadUsers(ctx, tx)
	require.NoError(t, err)
	u = users[0]
	require.True(t, u.DesignVersion)
	require.JSONEq(t, `{"dashboard":{"activity_view":false},"notification_sounds":{"chat_message":false,"in_app":false},
 "language":"nl","home_space":{"id":"00000000-0000-0000-0000-0000000000aa","auto_redirect":true},
 "contribution_roles_publicly_visible":false}`, string(u.Settings))
	require.True(t, *u.EmailContact)
	require.Nil(t, u.Contact)
	require.Equal(t, []string{"analyze_whiteboard", "search_content"}, u.Capabilities)
	_, err = tx.Exec(ctx, `UPDATE "user" SET "authenticationID"=NULL,"settingsId"=NULL`)
	require.NoError(t, err)
	users, err = actors.ReadUsers(ctx, tx)
	require.NoError(t, err)
	require.Nil(t, users[0].AuthenticationID)
	require.JSONEq(t, `{"dashboard":{},"notification_sounds":{}}`, string(users[0].Settings))
}
