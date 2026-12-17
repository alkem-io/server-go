package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestNeverAttachedRemovalTakesOnlyOldNeverAttachedUploads is the witness for core's 24-hour removal.
// Old never-attached file rows go, while their blob and present replica rows stay.
func TestNeverAttachedRemovalTakesOnlyOldNeverAttachedUploads(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	owner := publicationUsers(t, pool, 1)[0]
	_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint) VALUES('only','fs','/only')`)
	require.NoError(t, err)
	ownerCtx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	publish := func(content string) app.FilePublication {
		t.Helper()
		publication := publicationOf(owner, owner, []byte(content), "upload.pdf")
		file, err := store.PublishFile(ownerCtx, publication, func(context.Context, string, string) error { return nil })
		require.NoError(t, err)
		publication.Upload.FileID = file.ID
		return publication
	}
	shared := "shared " + uuid.NewString()
	alone, sharedOld, sharedKept := publish("alone "+uuid.NewString()), publish(shared), publish(shared)
	attached, young := publish("attached "+uuid.NewString()), publish("young "+uuid.NewString())
	unsent, sent := publish("unsent "+uuid.NewString()), publish("sent "+uuid.NewString())
	id := func(p app.FilePublication) uuid.UUID { return p.Upload.FileID }
	_, err = pool.Exec(t.Context(), `UPDATE file SET created_at=now()-interval '25 hours' WHERE id=ANY($1)`,
		[]uuid.UUID{id(alone), id(sharedOld), id(sharedKept), id(attached), id(unsent), id(sent)})
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `UPDATE file SET attachment_state='attached' WHERE id IN ($1,$2)`,
		id(attached), id(sharedKept))
	require.NoError(t, err)
	// An unsent Matrix upload keeps its staged locator (link id = file id); a sent one's locator names its attached copy.
	_, err = pool.Exec(t.Context(), `INSERT INTO link(id,owner_entity_id,role,uri,file_id,created_by)
 SELECT v.id,$3,public.link_protocol_role('mxc'),'mxc://platform.test/'||v.id,v.file,$3 FROM (VALUES($1::uuid,$1::uuid),($2,$4)) v(id,file)`,
		id(unsent), id(sent), owner, id(attached))
	require.NoError(t, err)

	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	coreCtx := app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core})
	removal := &app.NeverAttachedFileService{Repository: store}
	removed, err := removal.Reconcile(coreCtx)
	require.NoError(t, err)
	require.Equal(t, 4, removed)
	var kept, locators []uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT array_agg(id ORDER BY id),ARRAY(SELECT id FROM link WHERE id IN ($2,$3))
 FROM file WHERE id=ANY($1)`, []uuid.UUID{id(alone), id(sharedOld), id(sharedKept), id(attached), id(young), id(unsent), id(sent)},
		id(unsent), id(sent)).Scan(&kept, &locators))
	require.ElementsMatch(t, []uuid.UUID{id(sharedKept), id(attached), id(young)}, kept)
	require.Equal(t, []uuid.UUID{id(sent)}, locators, "the unsent upload's staged locator goes with it; a sent one's stays")
	retained := func(p app.FilePublication) bool {
		t.Helper()
		var present bool
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM blob b JOIN blob_replica r USING(content_hash) WHERE b.content_hash=$1 AND b.committed AND r.state='present')`, p.Blob.Hash[:]).Scan(&present))
		return present
	}
	require.True(t, retained(alone), "an unreferenced blob keeps its ledger")
	require.True(t, retained(sharedOld), "a shared blob keeps its ledger")
	require.True(t, retained(young))
	require.True(t, retained(unsent), "an unsent upload keeps its bytes")
	removed, err = removal.Reconcile(coreCtx)
	require.NoError(t, err)
	require.Zero(t, removed)
}
