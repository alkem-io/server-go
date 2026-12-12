package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
	importreceipt "github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestImporterActivityPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Activity author", "Joined member")
	body := "Activity body"
	deep := f.spaces[2] // level 2 under spaces[1] under the top-level spaces[0]
	callout := f.textCallout(t, deep, &f.users[0].ID, "published", &body)
	link, linkResponse, absent := uuid.New(), uuid.New(), uuid.New()
	missingSubject := uuid.New()
	f.exec(t, `INSERT INTO link(id,version,uri) VALUES($1,1,'https://example.test/a');
 UPDATE callout SET settings=jsonb_set(settings,'{contribution,allowedTypes}','["link"]') WHERE id=$3;
 INSERT INTO profile(id,version,type,"displayName") VALUES($5,1,'contribution-link','Link title'); UPDATE link SET "profileId"=$5 WHERE id=$1;
 INSERT INTO callout_contribution(id,version,type,"calloutId","linkId","createdBy","sortOrder") VALUES($2,1,'link',$3,$1,$4,0)`,
		link, linkResponse, callout, f.users[0].ID, uuid.New())
	ids := make([]uuid.UUID, 7)
	for i := range ids {
		ids[i] = uuid.New()
	}
	f.exec(t, `INSERT INTO activity(id,version,"rowId","triggeredBy","resourceID","collaborationID",visibility,description,type,"messageID","createdDate")
 SELECT x.id,1,x.row_id,x.actor,x.resource,c."collaborationId",x.visible,'',x.type,x.message,('2021-06-0'||x.row_id||'T10:00:00Z')::timestamptz
 FROM (VALUES ($1::uuid,1,$7::uuid,$9::uuid,true,'callout-published',NULL::text),
 ($2,2,$7,$10,true,'callout-link-added',NULL),
 ($3,3,$11,$8,true,'member-joined',NULL),
 ($4,4,$7,$12,true,'subspace-created',NULL),
 ($5,5,$7,$9,true,'whiteboard-content-modified',NULL),
 ($6,6,$7,$9,true,'discussion-comment','$event-without-native-message'),
 ($14,7,$7,$9,false,'whiteboard-content-modified',NULL)) x(id,row_id,actor,resource,visible,type,message)
 CROSS JOIN (SELECT "collaborationId" FROM space WHERE id=$13) c`,
		ids[0], ids[1], ids[2], ids[3], ids[4], ids[5], f.users[0].ID, f.users[1].ID, callout, link, absent, missingSubject, deep, ids[6])
	f.bindDSNs(t)
	t.Setenv("PGOPTIONS", "-c synchronous_commit=off")
	output, err := f.run(t)
	require.NoError(t, err, string(output))

	type row struct {
		Type           string
		Actor, Subject uuid.UUID
		Scope, Root    uuid.UUID
		RowID          int64
		Visible        bool
		Refs           json.RawMessage
		CreatedAt      time.Time
	}
	read := func(id uuid.UUID) (r row) {
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT type,actor_id,subject_id,scope_id,root_id,row_id,visibility,payload->'refs',created_at
 FROM activity WHERE id=$1`, id).Scan(&r.Type, &r.Actor, &r.Subject, &r.Scope, &r.Root, &r.RowID, &r.Visible, &r.Refs, &r.CreatedAt))
		return r
	}
	published := read(ids[0])
	scope, root := f.importedSpaceID(t, deep), f.importedSpaceID(t, f.spaces[0])
	require.Equal(t, row{"callout-published", f.users[0].ID, callout, scope, root, 1, true,
		json.RawMessage(`{"actors": ["` + f.users[0].ID.String() + `"], "subjects": ["` + callout.String() + `"]}`),
		published.CreatedAt}, published)
	require.Equal(t, time.Date(2021, 6, 1, 10, 0, 0, 0, time.UTC), published.CreatedAt.UTC())
	require.Equal(t, linkResponse, read(ids[1]).Subject, "a link-added subject is the link response post")
	joined := read(ids[2])
	require.Equal(t, f.users[1].ID, joined.Subject)
	require.Equal(t, absent, joined.Actor)
	var parked bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM parked_actor WHERE id=$1)`, absent).Scan(&parked))
	require.True(t, parked, "an actor absent from the source is parked (RULE-NOTNULL)")
	require.True(t, read(ids[4]).Visible, "visible whiteboard activity retains its source visibility")
	require.False(t, read(ids[6]).Visible, "hidden whiteboard activity retains its source visibility")
	var next int64
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT nextval(pg_get_serial_sequence('activity','row_id'))`).Scan(&next))
	require.Equal(t, int64(8), next, "native rows continue after the imported row ids")

	var pages, allVisible int64
	require.NoError(t, f.target.QueryRow(t.Context(), `
 SELECT sum(pg_relation_size(p.relid) / current_setting('block_size')::integer)::bigint, sum(c.relallvisible)
 FROM pg_partition_tree('public.activity') p JOIN pg_class c ON c.oid=p.relid WHERE p.isleaf`).Scan(&pages, &allVisible))
	require.Positive(t, pages)
	require.Equal(t, pages, allVisible, "imported activity pages are all-visible when the command returns")

	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &report))
	require.Equal(t, []uuid.UUID{ids[3]}, report.Counts["ACTV01"].Refusals["subject/subspace-created"].IDs)
	require.Equal(t, []importreceipt.ReferenceFailure{{SourceID: ids[3], Family: "subject", ReferenceID: &missingSubject}}, report.Counts["ACTV01"].ReferenceFailures)
	require.Equal(t, []uuid.UUID{ids[5]}, report.Counts["ACTV01/message_ref_unmapped"].SkippedIDs)
	require.Equal(t, []importreceipt.ReferenceFailure{{SourceID: ids[5], Family: "message", EventKey: "$event-without-native-message"}},
		report.Counts["ACTV01/message_ref_unmapped"].ReferenceFailures)
	require.EqualValues(t, 1, report.Counts["ACTV01/callout-published"].Written)
	require.EqualValues(t, 2, report.Counts["ACTV01/whiteboard-content-modified"].Written)

	// The root walk terminates from the platform and from a deep space.
	walk, err := os.ReadFile(filepath.Join(f.root, "cmd/importer/activity/root.sql"))
	require.NoError(t, err)
	tx, err := f.target.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	_, err = tx.Exec(t.Context(), `CREATE TEMP TABLE import_activity ON COMMIT DROP AS SELECT unnest($1::uuid[]) scope`, []uuid.UUID{entity.PlatformID, scope})
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), string(walk))
	require.NoError(t, err)
	roots := map[uuid.UUID]uuid.UUID{}
	rows, err := tx.Query(t.Context(), `SELECT scope,root FROM import_activity_roots`)
	require.NoError(t, err)
	for rows.Next() {
		var scope, root uuid.UUID
		require.NoError(t, rows.Scan(&scope, &root))
		roots[scope] = root
	}
	require.NoError(t, rows.Err())
	require.Equal(t, map[uuid.UUID]uuid.UUID{entity.PlatformID: entity.PlatformID, scope: root}, roots)
}
