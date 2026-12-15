package main

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
)

func (f *importFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := f.source.Exec(t.Context(), sql, append([]any{pgx.QueryExecModeSimpleProtocol}, args...)...)
	require.NoError(t, err)
}

func (f *importFixture) framedCallout(t *testing.T, space uuid.UUID, framing string) uuid.UUID {
	t.Helper()
	body := "Kind body"
	id := f.textCallout(t, space, &f.users[0].ID, "published", &body)
	f.exec(t, `UPDATE callout_framing SET type=$2 WHERE id=(SELECT "framingId" FROM callout WHERE id=$1)`, id, framing)
	return id
}

func startingBoard(t *testing.T, snapshot []byte) string {
	t.Helper()
	var compressed bytes.Buffer
	w := zlib.NewWriter(&compressed)
	_, err := w.Write([]byte(base64.StdEncoding.EncodeToString(snapshot)))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return base64.StdEncoding.EncodeToString(compressed.Bytes())
}

func TestImporterPostKindsPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Kinds author", "Kinds voter")
	// Poll with two options and two votes (reactions are the rooms family's).
	poll, pollID, first, second := f.framedCallout(t, f.spaces[0], "poll"), uuid.New(), uuid.New(), uuid.New()
	f.exec(t, `INSERT INTO poll(id,version,title,status,settings,deadline) VALUES($1,1,'Which?','open',
 '{"minResponses":1,"maxResponses":0,"resultsVisibility":"total-only","resultsDetail":"count","allowContributorsAddOptions":true}','2030-01-02T03:04:05Z');
 UPDATE callout_framing SET "pollId"=$1 WHERE id=(SELECT "framingId" FROM callout WHERE id=$2);
 INSERT INTO poll_option(id,version,text,"sortOrder","pollId") VALUES($3,1,'One',0,$1),($4,1,'Two',1,$1);
 INSERT INTO poll_vote(id,version,"createdBy","selectedOptionIds","pollId","createdDate") VALUES($5,1,$6,jsonb_build_array($3::text),$1,'2021-01-01T00:00:00Z'),
 ($7,1,$8,jsonb_build_array($4::text,$3::text),$1,'2021-01-02T00:00:00Z')`,
		pollID, poll, first, second, uuid.New(), f.users[1].ID, uuid.New(), f.users[0].ID)
	// Form (members audience, single response) with one response snapshot.
	form, formID, response, question := f.framedCallout(t, f.spaces[1], "form"), uuid.New(), uuid.New(), uuid.New()
	answers := `[{"questionID":"` + question.String() + `","prompt":"Why?","type":"short_text","text":"Because"}]`
	f.exec(t, `INSERT INTO callout_form(id,version,questions,visibility,"responseMode",state,title,description,"defaultCollapsed","framingId")
 SELECT $1,1,jsonb_build_array(jsonb_build_object('id',$4::text,'prompt','Why?','type','short_text','required',true)),'members','single','open','Form title','Form text',true,"framingId" FROM callout WHERE id=$2;
 INSERT INTO callout_form_response(id,version,"rowId","formId","createdBy",answers,"createdDate","updatedDate") VALUES($3,1,1,$1,$5,$6::jsonb,'2020-05-05T00:00:00Z','2020-05-06T00:00:00Z')`,
		formID, form, response, question, f.users[1].ID, answers)
	// Events: one timed, one all-day across the 2024 DST change, under the space's collaboration timeline.
	f.framedCallout(t, f.spaces[2], "none")
	calendar, timed, allDay := uuid.New(), uuid.New(), uuid.New()
	f.exec(t, `INSERT INTO calendar(id,version) VALUES($1,1); INSERT INTO timeline(id,version,"calendarId") VALUES($2,1,$1);
 UPDATE collaboration SET "timelineId"=$2 WHERE id=(SELECT "collaborationId" FROM space WHERE id=$3);
 INSERT INTO calendar_event(id,version,"nameID",type,"createdBy","startDate","wholeDay","multipleDays","durationMinutes","visibleOnParentCalendar","calendarId")
 VALUES($4,1,'timed-event','meeting',$6,'2024-03-31 00:30:00',false,false,90,false,$1),($5,1,'all-day-event','deadline',$6,'2024-03-30 23:30:00',true,false,1440,true,$1)`,
		calendar, uuid.New(), f.spaces[2], timed, allDay, f.users[0].ID)
	// Documents: a whiteboard framing with a starting board, a memo response, an office response with no stored file and a
	// whiteboard response whose source has no profile (refused with its document).
	board, whiteboard, memo, office, memoResponse, officeResponse := f.framedCallout(t, f.spaces[3], "whiteboard"), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	bare, bareResponse := uuid.New(), uuid.New()
	memoCallout, officeCallout := f.framedCallout(t, f.spaces[3], "none"), f.framedCallout(t, f.spaces[3], "none")
	f.exec(t, `UPDATE callout SET settings=jsonb_set(settings,'{contribution,allowedTypes}',jsonb_build_array(CASE id WHEN $1 THEN 'whiteboard'
 WHEN $2 THEN 'memo' ELSE 'collabora_document' END)) WHERE id IN ($1,$2,$3)`, board, memoCallout, officeCallout)
	f.exec(t, `INSERT INTO whiteboard(id,version,"nameID","contentUpdatePolicy","previewSettings","createdBy") VALUES($1,1,'board','contributors','{"mode":"auto"}',$7),
 ($10,1,'bare','admins','{}',$8);
 INSERT INTO profile(id,version,type,"displayName") VALUES($12,1,'memo','Memo title'),($13,1,'collabora-document','Sheet title');
 INSERT INTO memo(id,version,"nameID","contentUpdatePolicy","createdBy","profileId") VALUES($2,1,'memo-response','owner',$8,$12);
 INSERT INTO collabora_document(id,version,"documentType","originalMimeType","profileId") VALUES($3,1,'spreadsheet','text/csv',$13);
 INSERT INTO callout_contribution(id,version,type,"calloutId","whiteboardId","createdBy","sortOrder") VALUES($11,1,'whiteboard',$4,$10,$8,3);
 UPDATE callout_framing SET "whiteboardId"=$1 WHERE id=(SELECT "framingId" FROM callout WHERE id=$4);
 INSERT INTO callout_contribution(id,version,type,"calloutId","memoId","createdBy","sortOrder") VALUES($5,1,'memo',$14,$2,$8,1);
 INSERT INTO callout_contribution(id,version,type,"calloutId","collaboraDocumentId","createdBy","sortOrder") VALUES($6,1,'collabora_document',$15,$3,$8,2);
 INSERT INTO callout_contribution_defaults(id,version,"whiteboardContent") VALUES($16,1,$9);
 UPDATE callout SET "contributionDefaultsId"=$16 WHERE id=$4`,
		whiteboard, memo, office, board, memoResponse, officeResponse, f.users[0].ID, f.users[1].ID, startingBoard(t, []byte{0x01, 0x02, 0xff}), bare, bareResponse, uuid.New(), uuid.New(), memoCallout, officeCallout, uuid.New())
	signed, expired, pdf := uuid.New(), uuid.New(), uuid.New()
	const pdfKey = "15e2b0d3c33891ebb0f1ef609ec419420c20e320ce94c65fbc8c3312448eb225"
	pdfBytes := []byte("%PDF-1.7\n%%EOF\n")
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "blobs", pdfKey), pdfBytes, 0o600))
	f.exec(t, `INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size)
 VALUES($1,1,$2,$3,'Signed memo.pdf','application/pdf',$4);
 INSERT INTO signing_attempt(id,"memoId","actorId","createdDate","updatedDate",status,"contentSha256","signedDocumentId")
 VALUES($5,$7,$8,'2020-05-05T00:00:00Z','2020-05-05T00:03:00Z','signed',$3,$1),
 ($6,$7,$8,'2020-05-05T01:00:00Z','2020-05-05T02:00:00Z','expired',NULL,NULL)`,
		pdf, f.fileBucket(t, f.users[0].ID), pdfKey, len(pdfBytes), signed, expired, memo, f.users[1].ID)
	preview := uuid.New()
	const previewKey = "3a60ac9b6627b67ee8b7b3d4ca78081d2802e9487c0e0096e0b511a906c85e06"
	pngBytes, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a0yQAAAAASUVORK5CYII=")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "blobs", previewKey), pngBytes, 0o600))
	f.exec(t, `INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size)
 SELECT $1,1,"storageBucketId",$2,'Memo preview.png','image/png',$3 FROM file WHERE id=$4`, preview, previewKey, len(pngBytes), pdf)
	f.fileVisual(t, memo, "bannerWide", "/api/files/"+preview.String(), nil)
	// Collection with a stored custom selection naming two actors and one unknown target.
	collection := f.framedCallout(t, f.spaces[4], "contributors")
	f.exec(t, `UPDATE callout SET settings=jsonb_set(settings,'{framing}',settings->'framing'||jsonb_build_object(
 'contributors',jsonb_build_object('contributorTypes',jsonb_build_array('user','virtual-contributor'),'defaultContributorType','user','defaultView','map',
 'mapView',jsonb_build_object('longitude',4.9,'latitude',52.4,'zoom',6)),
 'selection',jsonb_build_object('mode','custom','selectedIds',jsonb_build_array($2::text,$3::text,$4::text)))) WHERE id=$1`,
		collection, f.users[1].ID, f.users[0].ID, uuid.New())
	// A forum discussion under its seeded category.
	forum, discussion := uuid.New(), uuid.New()
	f.exec(t, `INSERT INTO forum(id,version,"discussionCategories","createdDate","updatedDate") VALUES($1,1,'releases,help','2019-01-01T00:00:00Z','2019-02-02T00:00:00Z');
 UPDATE platform SET "forumId"=$1;
 INSERT INTO profile(id,version,type,"displayName") VALUES($4,1,'discussion','Discussion title');
 INSERT INTO discussion(id,version,"nameID",category,"createdBy",privacy,"forumId","profileId") VALUES($2,1,'a-discussion','help',$3,'authenticated',$1,$4)`,
		forum, discussion, f.users[0].ID, uuid.New())
	configPath := filepath.Join(t.TempDir(), "alkemio.yml")
	require.NoError(t, os.WriteFile(configPath, []byte("shared: {platform_timezone: America/New_York}\n"), 0o600))
	t.Setenv("ALKEMIO_CONFIG_PATH", configPath)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))

	q := func(sql string, args []any, dest ...any) {
		t.Helper()
		require.NoError(t, f.target.QueryRow(t.Context(), sql, args...).Scan(dest...))
	}
	var settings, votes json.RawMessage
	var options int
	q(`SELECT s.settings,(SELECT count(*) FROM choice WHERE choice_set_id=s.id),
 (SELECT jsonb_agg(jsonb_build_array(l.value_id,l.actor_id) ORDER BY l.created_at,l.value_id) FROM label l WHERE l.entity_id=$2 AND l.value_id IN (SELECT id FROM choice WHERE choice_set_id=s.id))
 FROM choice_set s WHERE s.id=$1 AND s.owner_entity_id=$2`, []any{pollID, poll}, &settings, &options, &votes)
	require.JSONEq(t, `{"question":"Which?","status":"open","deadline":"2030-01-02T03:04:05+00:00","min":1,"max":0,"results_visibility":"total-only","results_detail":"count","allow_add":true}`, string(settings))
	require.Equal(t, 2, options)
	expected := [][2]uuid.UUID{{first, f.users[1].ID}, {first, f.users[0].ID}, {second, f.users[0].ID}}
	if first.String() > second.String() {
		expected[1], expected[2] = expected[2], expected[1]
	}
	var actual [][2]uuid.UUID
	require.NoError(t, json.Unmarshal(votes, &actual))
	require.Equal(t, expected, actual, "one per-actor label per selected option, with the vote time")

	var policy, defaults, stored json.RawMessage
	var readers, kind string
	q(`SELECT p.response_policy,p.response_defaults,(SELECT (value).string_value FROM entity_fact WHERE entity_id=p.id AND fact_id='response_readers'),
 (SELECT r.content_kind::text FROM post r JOIN entity e ON e.id=r.id WHERE e.parent_id=p.id),
 (SELECT a.value FROM entity_attribute a WHERE a.entity_id=$2) FROM post p WHERE p.id=$1`, []any{form, response}, &policy, &defaults, &readers, &kind, &stored)
	require.JSONEq(t, `{"accept_new":true,"max_per_contributor":1}`, string(policy))
	require.JSONEq(t, `{"title":"Form title","description":"Form text","default_collapsed":true,"questions":[{"id":"`+question.String()+`","prompt":"Why?","type":"short_text","required":true}]}`, string(defaults))
	require.Equal(t, "member", readers)
	require.Equal(t, "form_response", kind)
	require.JSONEq(t, answers, string(stored))

	var startsAt, endsAt *time.Time
	var startsOn, endsOn *time.Time
	var zone *string
	var rollUp bool
	var eventType string
	event := func(id uuid.UUID) {
		q(`SELECT p.starts_at,p.ends_at,p.starts_on,p.ends_on,p.timezone,p.roll_up,c.value FROM post p JOIN label l ON l.entity_id=p.id
 JOIN choice c ON c.id=l.value_id WHERE p.id=$1 AND p.content_kind='event'`, []any{id}, &startsAt, &endsAt, &startsOn, &endsOn, &zone, &rollUp, &eventType)
	}
	event(timed)
	require.Equal(t, time.Date(2024, 3, 31, 0, 30, 0, 0, time.UTC), startsAt.UTC())
	require.Equal(t, time.Date(2024, 3, 31, 2, 0, 0, 0, time.UTC), endsAt.UTC())
	require.Nil(t, startsOn)
	require.Equal(t, "UTC", *zone)
	require.Equal(t, "meeting", eventType)
	event(allDay)
	require.Nil(t, startsAt)
	require.Equal(t, "2024-03-30", startsOn.Format(time.DateOnly), "the all-day date is the start's date in the platform timezone")
	require.Equal(t, "2024-04-01", endsOn.Format(time.DateOnly), "exclusive end: the end's platform date plus one day")
	require.Nil(t, zone)
	require.True(t, rollUp)
	require.Equal(t, "deadline", eventType)

	type doc struct {
		Parent           uuid.UUID
		Type, Role, Rule string
		Settings         json.RawMessage
	}
	readDoc := func(id uuid.UUID) doc {
		var d doc
		q(`SELECT e.parent_id,d.doc_type::text,d.role,d.settings,(SELECT (value).string_value FROM entity_fact WHERE entity_id=d.id AND fact_id='content_update')
 FROM document d JOIN entity e ON e.id=d.id WHERE d.id=$1 AND (e.handle IS NULL)=(d.doc_type::text LIKE 'office%')
 AND d.content_file_id IS NULL AND d.content_version=0`, []any{id}, &d.Parent, &d.Type, &d.Role, &d.Settings, &d.Rule)
		return d
	}
	require.Equal(t, doc{board, "excalidraw", "content", "contributors", json.RawMessage(`{}`)}, readDoc(whiteboard))
	require.Equal(t, doc{memoResponse, "richtext", "content", "owner", json.RawMessage(`{}`)}, readDoc(memo))
	var issuedAt time.Time
	q(`SELECT issued_at FROM attestation WHERE id=$1 AND subject_entity_id=$2 AND issuer_actor_id=$3 AND payload_file_id=$4`,
		[]any{signed, memo, f.users[1].ID, pdf}, &issuedAt)
	require.Equal(t, time.Date(2020, 5, 5, 0, 3, 0, 0, time.UTC), issuedAt.UTC())
	var previewFile uuid.UUID
	q(`SELECT preview_file_id FROM document WHERE id=$1`, []any{memo}, &previewFile)
	require.Equal(t, preview, previewFile)
	require.Equal(t, doc{officeResponse, "office_sheet", "content", "contributors", json.RawMessage(`{"original_mime": "text/csv"}`)}, readDoc(office),
		"an office document has no legacy policy and takes the type default, contributors, as legacy let contributors edit it")
	var startingCreator uuid.UUID
	q(`SELECT e.created_by FROM document d JOIN entity e ON e.id=d.id WHERE e.parent_id=$1 AND d.role='response_default' AND d.doc_type='excalidraw'`,
		[]any{board}, &startingCreator)
	require.Equal(t, f.users[0].ID, startingCreator, "a starting board keeps the callout's creator")
	var wrapperTitle, boardTitle string
	q(`SELECT (SELECT display_name FROM profile WHERE entity_id=$1),(SELECT p.display_name FROM profile p JOIN document d ON d.id=p.entity_id
 JOIN entity e ON e.id=d.id WHERE e.parent_id=$2 AND d.role='response_default')`, []any{memoResponse, board}, &wrapperTitle, &boardTitle)
	require.Equal(t, "Memo title", wrapperTitle, "a document response's wrapper copies its document's scalars")
	require.Equal(t, "Original title", boardTitle, "a starting board copies its callout's scalars")

	var collectionSettings json.RawMessage
	var refs []uuid.UUID
	q(`SELECT p.settings,(SELECT array_agg(target_entity_id ORDER BY sort_order) FROM entity_reference WHERE owner_entity_id=p.id AND role='item')
 FROM post p WHERE p.id=$1`, []any{collection}, &collectionSettings, &refs)
	require.JSONEq(t, `{"types":["user","virtual_contributor"],"default_type":"user","view":"map","map":{"longitude":4.9,"latitude":52.4,"zoom":6},"selection":{"mode":"custom"}}`, string(collectionSettings))
	require.Equal(t, []uuid.UUID{f.users[1].ID, f.users[0].ID}, refs)

	var category, privacy string
	var forumCreated time.Time
	q(`SELECT c.handle,(SELECT (value).string_value FROM entity_fact WHERE entity_id=e.id AND fact_id='discussion_privacy'),
 (SELECT created_at FROM entity WHERE entity_type='forum') FROM entity e JOIN entity c ON c.id=e.parent_id
 WHERE e.id=$1 AND c.entity_type='forum_category'`, []any{discussion}, &category, &privacy, &forumCreated)
	require.Equal(t, "help", category)
	require.Equal(t, "authenticated", privacy)
	require.Equal(t, time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC), forumCreated.UTC())

	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &report))
	require.Equal(t, []uuid.UUID{bareResponse}, report.Counts["PST08"].Refusals["source_core_missing"].IDs, "a response with no source core is counted")
	require.Equal(t, []uuid.UUID{bare}, report.Counts["PST08"].Refusals["parent_not_imported"].IDs, "so is everything under it")
	require.EqualValues(t, 1, report.Counts["PST13/selections"].Skipped)
	require.EqualValues(t, 1, report.Counts["FOR01"].Written)
	require.EqualValues(t, 2, report.Counts["PST12"].Written)
	require.EqualValues(t, 2, report.Counts["PST11"].Written, "the form post and its response")
	// PST11: a form response, with no legacy profile, is named 'Response'.
	var responseTitle string
	q(`SELECT display_name FROM profile WHERE entity_id=$1`, []any{response}, &responseTitle)
	require.Equal(t, "Response", responseTitle)
	require.Equal(t, []uuid.UUID{response}, report.Counts["PST11/profile_generated"].AlteredIDs)
	var responseHandle string
	q(`SELECT coalesce(handle,'') FROM entity WHERE id=$1`, []any{response}, &responseHandle)
	require.Equal(t, "response", responseHandle, "a form response is minted a handle from its generated name (alkem-io/alkemio#2265)")
	require.NotContains(t, report.Counts["PST01/served_url"].AlteredIDs, response, "a form response had no served legacy URL")
	require.EqualValues(t, 3, report.Counts["PST10/votes"].Written, "one label per selected option")
	require.Equal(t, []uuid.UUID{expired}, report.Counts["FIL03"].Refusals["not_signed/expired"].IDs)
}

// Poll twins: the first option by (sort_order, id) keeps its text, later exact
// twins get ' (2)', ' (3)'; options and votes keep their ids, so a vote on both twins stays two labels.
func TestImporterPollTwinOptions(t *testing.T) {
	f := newImportFixture(t, "Poll author", "Poll voter")
	poll, pollID := f.framedCallout(t, f.spaces[0], "poll"), uuid.New()
	options := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	f.exec(t, `INSERT INTO poll(id,version,title,status,settings) VALUES($1,1,'Twins?','open','{"minResponses":1,"maxResponses":0}');
 UPDATE callout_framing SET "pollId"=$1 WHERE id=(SELECT "framingId" FROM callout WHERE id=$2);
 INSERT INTO poll_option(id,version,text,"sortOrder","pollId") VALUES($3,1,'Yes',0,$1),($4,1,'Yes',1,$1),($5,1,'No',2,$1),($6,1,'Yes',3,$1);
 INSERT INTO poll_vote(id,version,"createdBy","selectedOptionIds","pollId") VALUES($7,1,$8,jsonb_build_array($3::text,$4::text),$1)`,
		pollID, poll, options[0], options[1], options[2], options[3], uuid.New(), f.users[1].ID)
	f.bindDSNs(t)
	out, err := f.run(t)
	require.NoError(t, err, string(out))
	var values []string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT array_agg(value ORDER BY sort_order) FROM choice WHERE choice_set_id=$1`, pollID).Scan(&values))
	require.Equal(t, []string{"Yes", "Yes (2)", "No", "Yes (3)"}, values)
	var voted []uuid.UUID
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT array_agg(value_id ORDER BY value_id) FROM label WHERE entity_id=$1 AND actor_id=$2`,
		poll, f.users[1].ID).Scan(&voted))
	require.ElementsMatch(t, options[:2], voted, "the vote keeps both twin option ids")
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &report))
	require.ElementsMatch(t, []uuid.UUID{options[1], options[3]}, report.Counts["PST10/renamed_option"].AlteredIDs)
}
