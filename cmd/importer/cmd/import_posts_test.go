package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
)

func (f *importFixture) textCallout(t *testing.T, space uuid.UUID, creator *uuid.UUID, status string, body *string) uuid.UUID {
	t.Helper()
	set, collaboration, profile, framing, id := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	err := f.source.QueryRow(t.Context(), `SELECT c.id,c."calloutsSetId" FROM space s JOIN collaboration c ON c.id=s."collaborationId" WHERE s.id=$1`, space).Scan(&collaboration, &set)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = f.source.Exec(t.Context(), `INSERT INTO callouts_set(id,version,type) VALUES($1,1,'collaboration');
 INSERT INTO collaboration(id,version,"calloutsSetId") VALUES($2,1,$1);
 UPDATE space SET "collaborationId"=$2 WHERE id=$3`, pgx.QueryExecModeSimpleProtocol, set, collaboration, space)
	}
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `INSERT INTO profile(id,version,"displayName",tagline,description,type,"updatedDate")
 VALUES($1,1,'Original title','Original tagline',$2,'callout-framing','2019-04-05T06:07:08Z');
 INSERT INTO callout_framing(id,version,type,"profileId") VALUES($3,1,'none',$1)`, pgx.QueryExecModeSimpleProtocol, profile, body, framing)
	require.NoError(t, err)
	settings := fmt.Sprintf(`{"visibility":%q,"framing":{"commentsEnabled":false},"contribution":{"allowedTypes":["post"],"enabled":true,"canAddContributions":"members","commentsEnabled":true}}`, status)
	_, err = f.source.Exec(t.Context(), `INSERT INTO callout(id,version,"createdDate","updatedDate","nameID","createdBy",settings,"sortOrder","framingId","calloutsSetId","publishedDate","publishedBy")
 VALUES($1,1,'2015-02-03T04:05:06Z','2018-03-04T05:06:07Z',$2,$3,$4,-8,$5,$6,'2016-02-03T04:05:06',$3)`,
		id, "post-"+id.String()[:8], creator, settings, framing, set)
	require.NoError(t, err)
	return id
}

func TestImporterPlainPostsPreserveTreeBodiesAndAttribution(t *testing.T) {
	f := newImportFixture(t, "Original main author", "Original response author")
	missing := uuid.New()
	body := "Original **body**\n日本語\n" + strings.Repeat("complete text ", 200)
	empty := ""
	roots, responses := make([]uuid.UUID, 0, 3), make([]uuid.UUID, 0, 3)
	for i, creator := range []*uuid.UUID{&f.users[0].ID, &missing, nil} {
		status := "published"
		if i == 1 {
			status = "draft"
		}
		id := f.textCallout(t, f.spaces[i], creator, status, &body)
		roots = append(roots, id)
		profile, response, contribution := uuid.New(), uuid.New(), uuid.New()
		responseBody := []*string{&body, &empty, nil}[i]
		_, err := f.source.Exec(t.Context(), `INSERT INTO profile(id,version,"displayName",description,type,"updatedDate")
 VALUES($1,1,'Original response title',$2,'post','2019-04-05T06:07:08Z');
 INSERT INTO post(id,version,"createdDate","updatedDate","nameID","createdBy","profileId")
 VALUES($3,1,'2014-01-02T03:04:05Z','2017-02-03T04:05:06Z',$4,$5,$1);
 INSERT INTO callout_contribution(id,version,"postId","calloutId","createdBy",type,"sortOrder")
 VALUES($6,1,$3,$7,$8,'post',-12)`, pgx.QueryExecModeSimpleProtocol, profile, responseBody, response, "reply-"+response.String()[:8], f.users[1].ID, contribution, id, f.users[0].ID)
		require.NoError(t, err)
		responses = append(responses, response)
	}
	_, err := f.source.Exec(t.Context(), `UPDATE callout SET "publishedBy"=$2 WHERE id=$1`, roots[0], f.users[1].ID)
	require.NoError(t, err)
	collection := f.textCallout(t, f.spaces[4], &f.users[0].ID, "published", &body)
	_, err = f.source.Exec(t.Context(), `UPDATE callout_framing SET type='contributors' WHERE id=(SELECT "framingId" FROM callout WHERE id=$1)`, collection)
	require.NoError(t, err)
	orphaned := f.textCallout(t, f.spaces[5], &f.users[0].ID, "published", &body)
	orphanedContribution, orphanedPost, orphanedSet, orphanedProfile := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO callouts_set(id,version,type) VALUES($2,1,'collaboration');
 UPDATE callout SET "calloutsSetId"=$2 WHERE id=$1;
 INSERT INTO profile(id,version,"displayName",type) VALUES($5,1,'Unowned response','post');
 INSERT INTO post(id,version,"nameID","createdBy","profileId") VALUES($4,1,'unowned-response',$6,$5);
 INSERT INTO callout_contribution(id,version,"postId","calloutId",type,"sortOrder") VALUES($3,1,$4,$1,'post',0)`,
		pgx.QueryExecModeSimpleProtocol, orphaned, orphanedSet, orphanedContribution, orphanedPost, orphanedProfile, f.users[1].ID)
	require.NoError(t, err)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	for i, id := range roots {
		var parent, creator, publisher uuid.UUID
		var published, updated time.Time
		var facts map[string]any
		var policy json.RawMessage
		const postFacts = `(SELECT jsonb_object_agg(fact_id,COALESCE(to_jsonb((value).boolean_value),to_jsonb((value).string_value)))
 FROM entity_fact WHERE entity_id=e.id AND entity_type='post')`
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT e.parent_id,e.created_by,e.updated_at,
 `+postFacts+`,n.published_at,n.published_by,n.response_policy FROM entity e JOIN post n ON n.id=e.id WHERE e.id=$1`, id).
			Scan(&parent, &creator, &updated, &facts, &published, &publisher, &policy))
		require.Equal(t, f.importedSpaceID(t, f.spaces[i]), parent, "space ids are regenerated")
		// Status and comments are entity_fact values beside the post facts' defaults.
		status := map[bool]string{false: "published", true: "draft"}[i == 1]
		require.Equal(t, map[string]any{"draft_filter": status, "comments_enabled": false, "discussion_privacy": "authenticated"}, facts)
		require.Equal(t, time.Date(2018, 3, 4, 5, 6, 7, 0, time.UTC), updated.UTC())
		require.JSONEq(t, `{"who":"members","accept_new":true,"comments_on_responses":true}`, string(policy))
		require.Equal(t, time.Date(2016, 2, 3, 4, 5, 6, 0, time.UTC), published.UTC())
		switch i {
		case 0:
			require.Equal(t, f.users[0].ID, creator)
			require.Equal(t, f.users[1].ID, publisher)
		case 1:
			require.Equal(t, missing, creator)
			require.Equal(t, missing, publisher)
		default:
			var marker uuid.UUID
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT entity_id FROM entity_marker WHERE name='legacy-unrecorded-creator'`).Scan(&marker))
			require.Equal(t, marker, creator)
			require.Equal(t, marker, publisher)
		}
		var sort int
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT e.parent_id,e.created_by,e.updated_at,n.sort_order,`+postFacts+` FROM entity e
 JOIN post n ON n.id=e.id WHERE e.id=$1`, responses[i]).Scan(&parent, &creator, &updated, &sort, &facts))
		require.Equal(t, id, parent)
		require.Equal(t, time.Date(2017, 2, 3, 4, 5, 6, 0, time.UTC), updated.UTC())
		require.Equal(t, map[string]any{"draft_filter": "published", "comments_enabled": true, "discussion_privacy": "authenticated"}, facts)
		require.Equal(t, f.users[1].ID, creator, "the source contribution creator is not the response author")
		require.Equal(t, -12, sort)
	}
	var written, collections, disabled int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM post),(SELECT count(*) FROM post WHERE id=$1 AND content_kind='contributors'),
 (SELECT count(*) FROM pg_trigger WHERE tgrelid IN ('post'::regclass,'entity'::regclass,'profile'::regclass) AND tgenabled='D')`, collection).Scan(&written, &collections, &disabled))
	require.Equal(t, 7, written)
	require.Equal(t, 1, collections, "every framing kind is imported")
	require.Zero(t, disabled)
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &report))
	require.EqualValues(t, 3, report.Counts["PST01"].Written)
	require.EqualValues(t, 1, report.Counts["PST13"].Written)
	require.EqualValues(t, 3, report.Counts["PST02"].Written)
	require.Equal(t, []uuid.UUID{missing}, report.Counts["PST03/source_absent"].AlteredIDs)
	require.Equal(t, []uuid.UUID{roots[2]}, report.Counts["PST03/unrecorded_creator"].AlteredIDs)
	require.Equal(t, actors.Count{Read: 1, Written: 1, AlteredIDs: []uuid.UUID{roots[2]}}, report.Counts["PST03/unrecorded_publisher"])
	require.Equal(t, []uuid.UUID{orphaned}, report.Counts["PST01"].Refusals["orphaned_callout"].IDs)
	require.Equal(t, []uuid.UUID{orphanedContribution}, report.Counts["PST02"].Refusals["orphaned_contribution"].IDs)
	require.Equal(t, []uuid.UUID{orphanedPost}, report.Counts["PST02"].Refusals["orphaned_post"].IDs)
}

func TestImporterPostRefusesUnloadedOriginalCreator(t *testing.T) {
	f := newImportFixture(t, "Loaded creator")
	creator, profile := uuid.New(), uuid.New()
	_, err := f.source.Exec(t.Context(), `INSERT INTO profile(id,version,type,"displayName") VALUES($1,1,'user','Unloaded actor');
 INSERT INTO actor(id,version,type,"profileId","nameID") VALUES($2,1,'user',$1,'unloaded-actor')`, pgx.QueryExecModeSimpleProtocol, profile, creator)
	require.NoError(t, err)
	body := "Original complete text"
	id := f.textCallout(t, f.spaces[0], &creator, "published", &body)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.Error(t, err, string(output))
	require.Contains(t, string(output), "23503")
	var exists bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM entity WHERE id=$1 OR id=$2)`, id, creator).Scan(&exists))
	require.False(t, exists, "source-present but unloaded actors must not be parked or partially imported")
	_, err = os.Stat(f.output)
	require.True(t, os.IsNotExist(err))
}

func TestImporterPostRefusesIncompleteSelectedSource(t *testing.T) {
	for _, defect := range []string{"unknown response kind"} {
		t.Run(defect, func(t *testing.T) {
			f := newImportFixture(t, "Loaded creator")
			body := "Complete selected body"
			id := f.textCallout(t, f.spaces[0], &f.users[0].ID, "published", &body)
			var err error
			_, err = f.source.Exec(t.Context(), `UPDATE callout SET settings=jsonb_set(settings,'{contribution,allowedTypes}','["unknown"]') WHERE id=$1`, id)
			require.NoError(t, err)
			f.bindDSNs(t)
			output, err := f.run(t)
			require.Error(t, err, string(output))
			require.Contains(t, string(output), "post source: unsupported response kind")
			var imported bool
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM entity WHERE id=$1)`, id).Scan(&imported))
			require.False(t, imported)
		})
	}
}
