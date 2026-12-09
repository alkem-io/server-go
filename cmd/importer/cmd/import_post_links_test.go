package main

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
)

func (f *importFixture) linkPayload(t *testing.T, uri string, withProfile bool) uuid.UUID {
	t.Helper()
	id, profile := uuid.New(), uuid.New()
	if withProfile {
		_, err := f.source.Exec(t.Context(), `INSERT INTO profile(id,version,type,"displayName",tagline,description,"updatedDate")
 VALUES($1,1,'contribution-link','Original Link Caption','Original link tagline','Complete link description','2013-04-05T06:07:08Z')`, profile)
		require.NoError(t, err)
	}
	var profileID *uuid.UUID
	if withProfile {
		profileID = &profile
	}
	_, err := f.source.Exec(t.Context(), `INSERT INTO link(id,version,uri,"profileId","createdDate") VALUES($1,1,$2,$3,'2010-01-02T03:04:05Z')`, id, uri, profileID)
	require.NoError(t, err)
	return id
}

func TestImporterLinksPreserveWrappersChildrenAndPresentation(t *testing.T) {
	f := newImportFixture(t, "Main author", "Response creator")
	body := "Full **CTA framing body**\n日本語"
	roots, wrappers, children := make([]uuid.UUID, 0, 3), make([]uuid.UUID, 0, 3), make([]uuid.UUID, 0, 6)
	stages := make([][]uuid.UUID, 0, 3)
	missing := uuid.New()
	uris := []string{"https://example.test/a?b=1#original", "", "mailto:source@example.test"}
	for i := range 3 {
		root, _, states := f.postFlow(t, i)
		stages = append(stages, states)
		child := f.linkPayload(t, uris[i], i != 2)
		_, err := f.source.Exec(t.Context(), `UPDATE callout_framing SET type='link',"linkId"=$1 WHERE id=(SELECT "framingId" FROM callout WHERE id=$2);
 UPDATE profile SET description=$3 WHERE id=(SELECT f."profileId" FROM callout c JOIN callout_framing f ON f.id=c."framingId" WHERE c.id=$2);
 UPDATE callout SET settings=jsonb_set(settings,'{contribution,allowedTypes}','["link"]') WHERE id=$2`, pgx.QueryExecModeSimpleProtocol, child, root, body)
		require.NoError(t, err)
		response, payload := uuid.New(), f.linkPayload(t, uris[i], true)
		creator := []*uuid.UUID{&f.users[1].ID, &missing, nil}[i]
		_, err = f.source.Exec(t.Context(), `INSERT INTO callout_contribution(id,version,type,"calloutId","linkId","createdBy","sortOrder","createdDate","updatedDate")
 VALUES($1,1,'link',$2,$3,$4,-17,'2011-02-03T04:05:06Z','2012-03-04T05:06:07Z')`, response, root, payload, creator)
		require.NoError(t, err)
		_, err = f.source.Exec(t.Context(), `INSERT INTO tagset(id,version,name,type,tags,"profileId") SELECT $1,1,'default','freeform','Source Link Tag',"profileId" FROM link WHERE id=$2`, uuid.New(), payload)
		require.NoError(t, err)
		roots = append(roots, root)
		wrappers = append(wrappers, response)
		children = append(children, child, payload)
	}
	carried, empty := f.sourceComments(t, roots[0]), f.sourceComments(t, roots[1])
	capture := f.synapseCapture(t, map[uuid.UUID]bool{carried: true, empty: false})
	f.bindDSNs(t)
	output, err := f.run(t, capture...)
	require.NoError(t, err, string(output))
	var marker uuid.UUID
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT entity_id FROM entity_marker WHERE name='legacy-unrecorded-creator'`).Scan(&marker))
	for i, root := range roots {
		var parent, creator, link, room uuid.UUID
		var kind, uri, role, handle string
		var linkTitle, linkDescription *string
		var created, updated, linkCreated time.Time
		var order int
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT e.parent_id,e.created_by,p.content_kind,l.id,l.uri,t.name,l.title,l.description,l.created_at,r.id
 FROM entity e JOIN post p ON p.id=e.id JOIN link l ON l.owner_entity_id=e.id
 JOIN attribute_type t ON t.id=l.role JOIN entity r ON r.parent_id=e.id AND r.entity_type='room' WHERE e.id=$1`, root).
			Scan(&parent, &creator, &kind, &link, &uri, &role, &linkTitle, &linkDescription, &linkCreated, &room))
		require.Equal(t, f.importedSpaceID(t, f.spaces[i]), parent)
		require.Equal(t, f.users[0].ID, creator)
		require.Equal(t, "cta", kind)
		require.Equal(t, children[i*2], link)
		require.Equal(t, uris[i], uri)
		require.Equal(t, "cta", role)
		require.Equal(t, time.Date(2010, 1, 2, 3, 4, 5, 0, time.UTC), linkCreated.UTC())
		if i == 2 {
			require.Nil(t, linkTitle)
			require.Nil(t, linkDescription)
		} else {
			require.NotNil(t, linkTitle)
			require.Equal(t, "Original Link Caption", *linkTitle)
		}
		if i == 0 {
			require.Equal(t, carried, room)
		} else {
			require.NotEqual(t, empty, room)
			require.Equal(t, uuid.Version(7), room.Version())
		}
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT e.parent_id,e.created_by,e.created_at,e.handle,p.content_kind,p.updated_at,p.sort_order,l.id,l.uri,t.name
 FROM entity e JOIN post p ON p.id=e.id JOIN link l ON l.owner_entity_id=e.id JOIN attribute_type t ON t.id=l.role WHERE e.id=$1`, wrappers[i]).
			Scan(&parent, &creator, &created, &handle, &kind, &updated, &order, &link, &uri, &role))
		require.Equal(t, root, parent)
		require.Equal(t, []uuid.UUID{f.users[1].ID, missing, marker}[i], creator)
		require.Equal(t, time.Date(2011, 2, 3, 4, 5, 6, 0, time.UTC), created.UTC())
		require.Equal(t, time.Date(2012, 3, 4, 5, 6, 7, 0, time.UTC), updated.UTC())
		require.Equal(t, "link", kind)
		require.Equal(t, -17, order)
		require.NotEmpty(t, handle)
		require.Equal(t, children[i*2+1], link)
		require.Equal(t, uris[i], uri)
		require.Equal(t, "item", role)
		var stage uuid.UUID
		var current *uuid.UUID
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT p.stage_id,s.current_stage_id FROM post p JOIN space s ON s.id=$2 WHERE p.id=$1`, root, f.importedSpaceID(t, f.spaces[i])).Scan(&stage, &current))
		require.Equal(t, stages[i][1], stage)
		require.Equal(t, []*uuid.UUID{&stages[0][2], &stages[1][2], nil}[i], current)
	}
	var rooms, posts, links, childEntities int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM room),(SELECT count(*) FROM post),(SELECT count(*) FROM link),(SELECT count(*) FROM entity WHERE id=ANY($1::uuid[]))`, children).Scan(&rooms, &posts, &links, &childEntities))
	require.Equal(t, 6, posts)
	require.Equal(t, 6, rooms)
	require.Equal(t, 6, links)
	require.Zero(t, childEntities, "link child keeps its value-object UUID, without an invented entity")
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &report))
	require.EqualValues(t, 6, report.Counts["PST07"].Written, "three cta callouts and three link responses")
	require.EqualValues(t, 6, report.Counts["PST07/links"].Written)
	for _, id := range wrappers {
		require.NotContains(t, report.Counts["PST01/served_url"].AlteredIDs, id, "new wrapper has no legacy served handle to rewrite")
	}
}

func TestImporterLinksRefuseMissingProfileAndSharedPayload(t *testing.T) {
	for _, defect := range []string{"missing response profile", "shared link"} {
		t.Run(defect, func(t *testing.T) {
			f := newImportFixture(t, "Link author")
			body := "Complete source body"
			root := f.textCallout(t, f.spaces[0], &f.users[0].ID, "published", &body)
			link := f.linkPayload(t, "", defect != "missing response profile")
			if defect == "shared link" {
				_, err := f.source.Exec(t.Context(), `UPDATE callout_framing SET type='link',"linkId"=$1 WHERE id=(SELECT "framingId" FROM callout WHERE id=$2)`, link, root)
				require.NoError(t, err)
			}
			response := uuid.New()
			_, err := f.source.Exec(t.Context(), `INSERT INTO callout_contribution(id,version,type,"calloutId","linkId","createdBy","sortOrder") VALUES($1,1,'link',$2,$3,$4,0)`, response, root, link, f.users[0].ID)
			require.NoError(t, err)
			f.bindDSNs(t)
			data, err := f.run(t)
			if defect == "shared link" {
				require.Error(t, err, string(data))
				require.Contains(t, string(data), "23505")
				var count int
				require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM post`).Scan(&count))
				require.Zero(t, count)
				return
			}
			require.NoError(t, err, string(data))
			raw, err := os.ReadFile(f.output)
			require.NoError(t, err)
			var report struct{ Counts actors.Report }
			require.NoError(t, json.Unmarshal(raw, &report))
			require.Equal(t, []uuid.UUID{response}, report.Counts["PST07"].Refusals["source_core_missing"].IDs, "a response with no source profile is a counted refusal")
			var imported bool
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM entity WHERE id=$1)`, response).Scan(&imported))
			require.False(t, imported)
		})
	}
}
