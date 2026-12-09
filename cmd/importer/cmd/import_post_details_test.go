package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
)

func (f *importFixture) postFlow(t *testing.T, owner int) (uuid.UUID, uuid.UUID, []uuid.UUID) {
	t.Helper()
	body := "Complete post body"
	post := f.textCallout(t, f.spaces[owner], &f.users[0].ID, "published", &body)
	flow, profile, classification := uuid.New(), uuid.New(), uuid.New()
	description, empty, last := "Flow description", "", "Last description"
	_, err := f.source.Exec(t.Context(), `INSERT INTO profile(id,version,type,"displayName",description)
 VALUES($1,1,'innovation-flow',$2,$3);
 INSERT INTO innovation_flow(id,version,settings,"profileId")
 VALUES($4,1,'{"minimumNumberOfStates":1,"maximumNumberOfStates":null}',$1);
 UPDATE collaboration SET "innovationFlowId"=$4 WHERE id=(SELECT "collaborationId" FROM space WHERE id=$5);
 INSERT INTO classification(id,version) VALUES($6,1);
 UPDATE callout SET "classificationId"=$6 WHERE id=$7;
 INSERT INTO tagset(id,version,name,type,tags,"classificationId") VALUES($8,1,'flow-state','select-one','Second',$6)`,
		pgx.QueryExecModeSimpleProtocol, profile, []string{"日本語 flow", "", "Third flow"}[owner], []*string{&description, &empty, nil}[owner], flow, f.spaces[owner], classification, post, uuid.New())
	require.NoError(t, err)
	states := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	for i, id := range states {
		_, err = f.source.Exec(t.Context(), `INSERT INTO innovation_flow_state(id,version,"displayName",description,settings,"sortOrder","innovationFlowId")
 VALUES($1,1,$2,$3,$4,$5,$6)`, id, []string{"First", "Second", "Third"}[i], []*string{nil, &empty, &last}[i],
			[]string{`{"visible":false,"showPublishDetails":false,"allowNewCallouts":false,"descriptionDisplayMode":"collapsed","sidebar":["about"]}`, `{"visible":true,"showPublishDetails":true,"allowNewCallouts":true,"descriptionDisplayMode":"expanded"}`, `{}`}[i], []int{-4, 10, 10}[i], flow)
		require.NoError(t, err)
	}
	if owner != 2 {
		_, err = f.source.Exec(t.Context(), `UPDATE innovation_flow SET "currentStateID"=$1 WHERE id=$2`, states[2], flow)
		require.NoError(t, err)
	}
	_, err = f.source.Exec(t.Context(), `INSERT INTO tagset(id,version,name,type,tags,"profileId")
 SELECT $1,1,'default','freeform',' Alpha ,alpha,Beta',f."profileId" FROM callout c JOIN callout_framing f ON f.id=c."framingId" WHERE c.id=$2`, uuid.New(), post)
	require.NoError(t, err)
	return post, flow, states
}

func TestImporterPostPhasesAndLabelsPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Post details author")
	posts, flows := make([]uuid.UUID, 3), make([]uuid.UUID, 3)
	states := make([][]uuid.UUID, 3)
	for i := range posts {
		posts[i], flows[i], states[i] = f.postFlow(t, i)
	}
	emptyBody := "Post with no tag values"
	emptyPost := f.textCallout(t, f.spaces[3], &f.users[0].ID, "published", &emptyBody)
	_, emptyErr := f.source.Exec(t.Context(), `INSERT INTO tagset(id,version,name,type,tags,"profileId")
 SELECT x.id,1,x.name,'freeform','',f."profileId" FROM callout c JOIN callout_framing f ON f.id=c."framingId"
 CROSS JOIN(VALUES($1::uuid,'default'),($2::uuid,'DEFAULT')) x(id,name) WHERE c.id=$3`, uuid.New(), uuid.New(), emptyPost)
	require.NoError(t, emptyErr)
	for i := range 2 {
		_, err := f.source.Exec(t.Context(), `INSERT INTO tagset(id,version,name,type,tags,"profileId")
 SELECT $1,1,'flow-state','select-one',$2,f."profileId" FROM callout c JOIN callout_framing f ON f.id=c."framingId" WHERE c.id=$3`, uuid.New(), []string{"Second", "Stale phase"}[i], posts[i])
		require.NoError(t, err)
	}
	board, response, profile, classification := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := f.source.Exec(t.Context(), `INSERT INTO tagset_template(id,version,name,type,"allowedValues") VALUES($1,1,'task','select-one','To Do,In Progress,Done');
 INSERT INTO tagset(id,version,name,type,tags,"classificationId","tagsetTemplateId")
 SELECT $2,1,'task','select-one','To Do',"classificationId",$1 FROM callout WHERE id=$3;
 INSERT INTO classification(id,version) VALUES($4,1);
 INSERT INTO tagset(id,version,name,type,tags,"classificationId","tagsetTemplateId") VALUES($5,1,'task','select-one','In Progress',$4,$1);
 INSERT INTO profile(id,version,type,"displayName",description) VALUES($6,1,'post','Board card','Card body');
 INSERT INTO post(id,version,"nameID","createdBy","profileId") VALUES($7,1,'board-card',$8,$6);
 INSERT INTO callout_contribution(id,version,"postId","calloutId","classificationId",type,"sortOrder") VALUES($9,1,$7,$3,$4,'post',0);
 INSERT INTO tagset(id,version,name,type,tags,"profileId") VALUES($10,1,'default','freeform','Reply',$6)`,
		pgx.QueryExecModeSimpleProtocol, board, uuid.New(), posts[0], classification, uuid.New(), profile, response, f.users[0].ID, uuid.New(), uuid.New())
	require.NoError(t, err)
	f.bindDSNs(t)
	out, err := f.run(t)
	require.NoError(t, err, string(out))
	for i, post := range posts {
		var stage, owner uuid.UUID
		var current *uuid.UUID
		var settings json.RawMessage
		var name string
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT p.stage_id,s.current_stage_id,c.owner_entity_id,c.name,c.settings
 FROM post p JOIN space s ON s.id=$2 JOIN choice_set c ON c.id=$3 WHERE p.id=$1`, post, f.importedSpaceID(t, f.spaces[i]), flows[i]).Scan(&stage, &current, &owner, &name, &settings))
		require.Equal(t, states[i][1], stage)
		require.Equal(t, f.importedSpaceID(t, f.spaces[i]), owner, "the flow is owned by the regenerated space")
		require.Equal(t, "default", name)
		if i == 2 {
			require.Nil(t, current)
		} else {
			require.Equal(t, &states[i][2], current)
		}
		var values map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(settings, &values))
		require.JSONEq(t, "null", string(values["max"]))
		require.JSONEq(t, "0", string(values["protected_first"]))
		require.JSONEq(t, []string{`"日本語 flow"`, `""`, `"Third flow"`}[i], string(values["display_name"]))
		if i == 2 {
			require.NotContains(t, values, "description")
		} else {
			require.JSONEq(t, []string{`"Flow description"`, `""`}[i], string(values["description"]))
		}
		var count int
		var stateSettings json.RawMessage
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM choice WHERE choice_set_id=$1),settings FROM choice WHERE id=$2`, flows[i], states[i][0]).Scan(&count, &stateSettings))
		require.Equal(t, 3, count, "unused phases must survive")
		require.NoError(t, json.Unmarshal(stateSettings, &values))
		require.JSONEq(t, "false", string(values["visible"]))
		require.JSONEq(t, "false", string(values["allow_new_posts"]))
		require.JSONEq(t, `"collapsed"`, string(values["description_display_mode"]))
		if i == 0 {
			require.JSONEq(t, `["about"]`, string(values["sidebar"]))
			require.JSONEq(t, "true", string(values["protected"]))
		} else {
			require.NotContains(t, values, "sidebar")
		}
	}
	var column, parent uuid.UUID
	var columnName, contentKind string
	var columnCount int
	var boardKind string
	var boardFacts int
	var boardSettings json.RawMessage
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT p.stage_id,c.value,s.owner_entity_id,p.content_kind,
 (SELECT count(*) FROM choice WHERE choice_set_id=$2),(SELECT content_kind::text FROM post WHERE id=s.owner_entity_id),
 (SELECT count(*) FROM entity_fact WHERE entity_id=s.owner_entity_id AND fact_id::text='task_board'),s.settings FROM post p
 JOIN choice c ON c.id=p.stage_id JOIN choice_set s ON s.id=c.choice_set_id WHERE p.id=$1`, response, board).
		Scan(&column, &columnName, &parent, &contentKind, &columnCount, &boardKind, &boardFacts, &boardSettings))
	require.Equal(t, uuid.Version(7), column.Version())
	require.Equal(t, "In Progress", columnName)
	require.Equal(t, posts[0], parent)
	require.Equal(t, "task_board", boardKind, "a legacy board is the post kind task_board")
	require.Zero(t, boardFacts, "a board carries no task_board fact")
	require.Equal(t, "text", contentKind, "the board's cards are unchanged")
	require.Equal(t, 3, columnCount, "the board's columns are unchanged")
	require.JSONEq(t, `{"max":20,"protected_first":1}`, string(boardSettings))
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &report))
	require.EqualValues(t, 3, report.Counts["PST04"].Written)
	require.EqualValues(t, 9, report.Counts["PST04/states"].Written)
	require.EqualValues(t, 4, report.Counts["PST04/post_stage"].Written)
	require.EqualValues(t, 1, report.Counts["PST04/stale_profile_annotation"].Skipped)
	require.Len(t, report.Counts["PST04/stale_profile_annotation"].SkippedIDs, 1)
	require.EqualValues(t, 1, report.Counts["PST04/duplicate_profile_annotation"].Skipped)
}

func TestImporterPostPhaseReferences(t *testing.T) {
	for _, defect := range []string{"current state", "profile"} {
		t.Run(defect, func(t *testing.T) {
			f := newImportFixture(t, "Phase author")
			_, flow, _ := f.postFlow(t, 0)
			_, _, other := f.postFlow(t, 1)
			var err error
			switch defect {
			case "current state":
				_, err = f.source.Exec(t.Context(), `UPDATE innovation_flow SET "currentStateID"=$1 WHERE id=$2`, other[0], flow)
			default:
				_, err = f.source.Exec(t.Context(), `DELETE FROM profile WHERE id=(SELECT "profileId" FROM innovation_flow WHERE id=$1)`, flow)
			}
			require.NoError(t, err)
			f.bindDSNs(t)
			out, err := f.run(t)
			if defect == "profile" {
				require.NoError(t, err, string(out))
				var settings map[string]json.RawMessage
				require.NoError(t, f.target.QueryRow(t.Context(), `SELECT settings FROM choice_set WHERE id=$1`, flow).Scan(&settings))
				require.NotContains(t, settings, "display_name")
				require.NotContains(t, settings, "description")
				return
			}
			require.Error(t, err, string(out))
			require.Contains(t, string(out), "23514")
			var exists bool
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM post)`).Scan(&exists))
			require.False(t, exists)
			_, err = os.Stat(f.output)
			require.True(t, os.IsNotExist(err))
		})
	}
}

func TestImporterPostCataloguedPhasePreparation(t *testing.T) {
	f := newImportFixture(t, "Phase curation author")
	original, flow, states := f.postFlow(t, 0)
	for i := range 12 {
		_, err := f.source.Exec(t.Context(), `INSERT INTO innovation_flow_state(id,version,"displayName",settings,"sortOrder","innovationFlowId") VALUES($1,1,'','{}',$2,$3)`, uuid.New(), 100+i, flow)
		require.NoError(t, err)
	}
	orphan := uuid.New()
	_, err := f.source.Exec(t.Context(), `INSERT INTO innovation_flow_state(id,version,"displayName",settings,"sortOrder","innovationFlowId")
 VALUES($1,1,'Unowned duplicate','{}',0,NULL),($2,1,'Unowned duplicate','{}',1,NULL)`, orphan, uuid.New())
	require.NoError(t, err)
	var renamedStage uuid.UUID
	for i := range 3 {
		for j := range 2 {
			name := fmt.Sprintf("Duplicate %d", i)
			if j == 1 {
				name = fmt.Sprintf("duplicate %d", i)
			}
			id := uuid.New()
			if i == 0 && j == 1 {
				renamedStage = id
			}
			_, err := f.source.Exec(t.Context(), `INSERT INTO innovation_flow_state(id,version,"displayName",settings,"sortOrder","innovationFlowId") VALUES($1,1,$2,'{}',$3,$4)`, id, name, 20+i*2+j, flow)
			require.NoError(t, err)
		}
	}
	_, err = f.source.Exec(t.Context(), `INSERT INTO innovation_flow_state(id,version,"displayName",settings,"sortOrder","innovationFlowId") VALUES($1,1,'Comma, Single','{}',50,$2)`, uuid.New(), flow)
	require.NoError(t, err)
	_, err = f.source.Exec(t.Context(), `UPDATE tagset SET tags='duplicate 0' WHERE "classificationId"=(SELECT "classificationId" FROM callout WHERE id=$1)`, original)
	require.NoError(t, err)
	body := "Curation body"
	posts := make([]uuid.UUID, 13)
	for i := range posts {
		posts[i] = f.textCallout(t, f.spaces[0], &f.users[0].ID, "published", &body)
		value := fmt.Sprintf("Unmatched %d", i)
		if i < 2 {
			value = "Comma, Single"
		}
		classification := uuid.New()
		_, err = f.source.Exec(t.Context(), `INSERT INTO classification(id,version) VALUES($1,1);
 UPDATE callout SET "classificationId"=$1 WHERE id=$2;
 INSERT INTO tagset(id,version,name,type,tags,"classificationId") VALUES($3,1,'flow-state','select-one',$4,$1)`, pgx.QueryExecModeSimpleProtocol, classification, posts[i], uuid.New(), value)
		require.NoError(t, err)
	}
	preparation, err := os.ReadFile(filepath.Join(f.root, "deploy/import/post-details-source-preparation.sql"))
	require.NoError(t, err)
	tx, err := f.source.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), string(preparation), pgx.QueryExecModeSimpleProtocol)
	require.ErrorContains(t, err, "catalogued phase curation classes differ")
	require.NoError(t, tx.Rollback(t.Context()))
	_, err = f.source.Exec(t.Context(), `DELETE FROM callout WHERE id=$1`, posts[12])
	require.NoError(t, err)
	tx, err = f.source.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), string(preparation), pgx.QueryExecModeSimpleProtocol)
	require.NoError(t, err)
	var renamed, repaired int
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM post_detail_phase_names WHERE old_name IS DISTINCT FROM new_name),
 (SELECT count(*) FROM post_detail_phase_bindings WHERE repaired)`).Scan(&renamed, &repaired))
	require.Equal(t, 15, renamed)
	require.Equal(t, 12, repaired)
	require.NoError(t, tx.Commit(t.Context()))
	var orphanName string
	require.NoError(t, f.source.QueryRow(t.Context(), `SELECT "displayName" FROM innovation_flow_state WHERE id=$1`, orphan).Scan(&orphanName))
	require.Equal(t, "Unowned duplicate", orphanName, "NULL-flow orphans are skipped, never curated")

	f.bindDSNs(t)
	out, err := f.run(t)
	require.NoError(t, err, string(out))
	var retainedStage uuid.UUID
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT stage_id FROM post WHERE id=$1`, original).Scan(&retainedStage))
	require.Equal(t, renamedStage, retainedStage, "a unique pre-rename match retains its phase identity")
	for _, id := range posts[:12] {
		var stage uuid.UUID
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT stage_id FROM post WHERE id=$1`, id).Scan(&stage))
		require.Equal(t, states[0], stage)
	}
}

// A post matching no phase of its own flow is placed in the first phase,
// (sort_order, id), and listed in the receipt.
func TestImporterPostMatchingNoPhaseGoesToFirstPhase(t *testing.T) {
	for _, defect := range []string{"unknown phase", "no phase tag"} {
		t.Run(defect, func(t *testing.T) {
			f := newImportFixture(t, "Phase author")
			post, flow, _ := f.postFlow(t, 0)
			query := `UPDATE tagset SET tags='No such phase' WHERE "classificationId"=(SELECT "classificationId" FROM callout WHERE id=$1)`
			if defect == "no phase tag" {
				query = `DELETE FROM tagset WHERE "classificationId"=(SELECT "classificationId" FROM callout WHERE id=$1) AND name='flow-state'`
			}
			_, err := f.source.Exec(t.Context(), query, post)
			require.NoError(t, err)
			f.bindDSNs(t)
			out, err := f.run(t)
			require.NoError(t, err, string(out))
			var stage, first uuid.UUID
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT p.stage_id,(SELECT id FROM choice WHERE choice_set_id=$2 ORDER BY sort_order,id LIMIT 1)
 FROM post p WHERE p.id=$1`, post, flow).Scan(&stage, &first))
			require.Equal(t, first, stage)
			raw, err := os.ReadFile(f.output)
			require.NoError(t, err)
			var report struct{ Counts actors.Report }
			require.NoError(t, json.Unmarshal(raw, &report))
			require.Equal(t, []uuid.UUID{post}, report.Counts["PST04/first_phase"].AlteredIDs)
		})
	}
}

// The naming rule: a blank phase becomes 'Phase <n>' (its (sort_order,id)
// position); a later duplicate gets ' (2)'; a post binds to the first exact-spelling match, otherwise it goes to the
// first phase. Every named/renamed phase and moved post is in the receipt.
func TestImporterPhaseNamesBlankAndDuplicate(t *testing.T) {
	type phase struct{ name, receipt string }
	for defect, want := range map[string]struct {
		tag   string
		third phase
		stage int
		moved bool
	}{
		"blank":                  {"Second", phase{"Phase 3", "PST04/named_phase"}, 1, false},
		"duplicate exact":        {" second ", phase{" second  (2)", "PST04/renamed_phase"}, 2, false},
		"duplicate casefold tag": {"SECOND", phase{" second  (2)", "PST04/renamed_phase"}, 0, true},
	} {
		t.Run(defect, func(t *testing.T) {
			f := newImportFixture(t, "Phase author")
			post, flow, states := f.postFlow(t, 0)
			third := map[bool]string{true: "  ", false: " second "}[defect == "blank"]
			_, err := f.source.Exec(t.Context(), `UPDATE innovation_flow_state SET "displayName"=$1,"sortOrder"=20 WHERE id=$2;
 UPDATE tagset SET tags=$3 WHERE "classificationId"=(SELECT "classificationId" FROM callout WHERE id=$4) AND name='flow-state'`,
				pgx.QueryExecModeSimpleProtocol, third, states[2], want.tag, post)
			require.NoError(t, err)
			f.bindDSNs(t)
			out, err := f.run(t)
			require.NoError(t, err, string(out))
			var name string
			var stage uuid.UUID
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (SELECT value FROM choice WHERE id=$1 AND choice_set_id=$3),
 (SELECT stage_id FROM post WHERE id=$2)`, states[2], post, flow).Scan(&name, &stage))
			require.Equal(t, want.third.name, name)
			require.Equal(t, states[want.stage], stage)
			raw, err := os.ReadFile(f.output)
			require.NoError(t, err)
			var report struct{ Counts actors.Report }
			require.NoError(t, json.Unmarshal(raw, &report))
			require.Equal(t, []uuid.UUID{states[2]}, report.Counts[want.third.receipt].AlteredIDs)
			require.Equal(t, want.moved, slices.Contains(report.Counts["PST04/first_phase"].AlteredIDs, post))
		})
	}
}
