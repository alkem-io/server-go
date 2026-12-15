package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/internal/bootstrap"
)

func TestImporterAttachesParentlessL1ToRecordedRoot(t *testing.T) {
	f := newImportFixture(t, "Hierarchy fixture host")
	root, child, holder := f.spaces[0], f.spaces[8], f.users[0].ID
	grant, file := uuid.New(), uuid.New()
	bucket := f.fileBucket(t, child)
	const body = "Original file bytes"
	key := f.legacyObject(t, []byte(body))
	_, err := f.source.Exec(t.Context(), `
UPDATE space SET "parentSpaceId"=NULL WHERE id=$1;
INSERT INTO credential(id,version,type,"resourceID","actorId") VALUES($2,1,'space-member',$1::uuid::text,$3);
INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"createdBy")
 VALUES($4,1,$5,$6,'Fixture file','image/png',$7,$3)`, pgx.QueryExecModeSimpleProtocol, child, grant, holder, file, bucket, key, len(body))
	require.NoError(t, err)
	f.fileVisual(t, child, "avatar", "/api/private/rest/storage/document/"+file.String(), nil)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, "%s", output)

	childID := f.importedSpaceID(t, child)
	require.Equal(t, uuid.Version(7), childID.Version())
	var parent uuid.UUID
	var description string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT e.parent_id,p.description FROM entity e
 JOIN space s ON s.id=e.id JOIN profile p ON p.entity_id=e.id WHERE e.id=$1 AND s.account_id IS NULL`, childID).Scan(&parent, &description))
	require.Equal(t, f.importedSpaceID(t, root), parent)
	require.Equal(t, "Exact root description", description)
	var member uuid.UUID
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT actor_id FROM credential
 WHERE id=$1 AND resource_id=$2 AND role::text='member'`, grant, childID).Scan(&member))
	require.Equal(t, holder, member)
	var name string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT b.name FROM file f
 JOIN profile p ON p.avatar_file_id=f.id AND f.owner_entity_id=p.entity_id
 JOIN blob b ON b.content_hash=f.content_hash JOIN blob_replica r ON r.content_hash=f.content_hash
 WHERE f.id=$1 AND f.bucket_id=$2 AND p.entity_id=$2 AND r.target='fixture' AND r.state='present'`, file, childID).Scan(&name))
	require.Equal(t, name, f.migratedBlob(t, key, []byte(body)))
	data, err := os.ReadFile(f.output) // #nosec G304 -- private synthetic fixture receipt.
	require.NoError(t, err)
	var report struct{ Counts receipt.Report }
	require.NoError(t, json.Unmarshal(data, &report))
	require.EqualValues(t, 6, report.Counts["space"].Read)
	require.ElementsMatch(t, f.spaces[3:9], report.Counts["space"].AlteredIDs)
	require.Empty(t, report.Counts["source_census/space"].Refusals)
}

func TestImporterBSpacesGraph(t *testing.T) {
	f := newImportFixture(t, "Catalogue host")
	account := f.users[0].AccountID
	_, err := f.source.Exec(t.Context(), `UPDATE account SET "baselineLicensePlan"=
 '{"spaceFree":1,"spacePlus":0,"spacePremium":0,"virtualContributor":0,"innovationPacks":0,"startingPages":0}' WHERE id=$1`, account)
	require.NoError(t, err)
	pack, hub, set, tpl, body := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	packProfile, hubProfile, templateProfile, bodyProfile, bodyAbout := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	guide, guideProfile, guideLink := uuid.New(), uuid.New(), uuid.New()

	_, err = f.source.Exec(t.Context(), `
INSERT INTO profile(id,version,"displayName",type) VALUES
 ($1,1,'Fixture pack','innovation-pack'),($2,1,'Fixture hub','innovation-pack'),
 ($3,1,'Fixture template','template'),($4,1,'Fixture authoring space','space'),
 ($5,1,'Fixture guidelines','community-guidelines');
UPDATE profile SET description='Synthetic guideline text' WHERE id=$5;
INSERT INTO community_guidelines(id,version,"profileId") VALUES($6,1,$5);
INSERT INTO reference(id,version,"profileId",name,uri) VALUES($7,1,$5,'Fixture rule','https://example.test/rule');
INSERT INTO space_about(id,version,"profileId","guidelinesId") VALUES($8,1,$4,$6);
INSERT INTO templates_set(id,version) VALUES($9,1);
INSERT INTO innovation_pack(id,version,"nameID","listedInStore","profileId","accountId","templatesSetId","rowId")
 VALUES($10,1,'fixture-pack',true,$1,$11,$9,600);
INSERT INTO innovation_hub(id,version,"nameID",subdomain,type,"listedInStore","profileId","accountId","spaceListFilter","innovationPackListFilter")
 VALUES($12,1,'fixture-hub','fixture-hub','list',true,$2,$11,$13::uuid::text||','||$16::uuid::text,$10::uuid::text);
INSERT INTO template_content_space(id,version,"rowId",settings,level,"aboutId","createdDate")
 SELECT $14,1,601,settings,1,$8,'2012-03-04T05:06:07Z' FROM space WHERE id=$13;
INSERT INTO template(id,version,"nameID",type,"profileId","templatesSetId","contentSpaceId","rowId")
 VALUES($15,1,'fixture-template','space',$3,$9,$14,602)`,
		pgx.QueryExecModeSimpleProtocol, packProfile, hubProfile, templateProfile, bodyProfile, guideProfile,
		guide, guideLink, bodyAbout, set, pack, account, hub, f.spaces[0], body, tpl, uuid.New())
	require.NoError(t, err)

	classTemplate, classProfile, manager, managerSet := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err = f.source.Exec(t.Context(), `
INSERT INTO profile(id,version,"displayName",type) VALUES ($1,1,'Fixture choice template','template');
INSERT INTO templates_set(id,version) VALUES($2,1);
INSERT INTO templates_manager(id,version,"templatesSetId") VALUES($3,1,$2);
UPDATE platform SET "templatesManagerId"=$3;
INSERT INTO template_default(id,version,type,"allowedTemplateType","templatesManagerId","templateId")
 VALUES (uuid_generate_v4(),1,'platform-subspace','space',$3,$4),
        (uuid_generate_v4(),1,'platform-space','space',$3,NULL);
INSERT INTO template(id,version,"nameID",type,"profileId","templatesSetId","rowId","classificationCardinality","classificationValueSet")
 VALUES($5,1,'fixture-choice-template','classification',$1,$2,603,'single-select',
 '[{"id":"first","label":"Option one"},{"id":"second","label":"Option two"}]')`, pgx.QueryExecModeSimpleProtocol,
		classProfile, managerSet, manager, tpl, classTemplate)
	require.NoError(t, err)

	vc, vcProfile, kb, kbProfile, persona, server := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err = f.source.Exec(t.Context(), `
INSERT INTO profile(id,version,"displayName",type) VALUES
 ($1,1,'Fixture VC','virtual-contributor'),($2,1,'Fixture knowledge','space');
INSERT INTO actor(id,version,type,"nameID","profileId") VALUES($3,1,'virtual-contributor','fixture-vc',$1);
INSERT INTO knowledge_base(id,version,"profileId") VALUES($4,1,$2);
INSERT INTO ai_server(id,version) VALUES($5,1);
INSERT INTO ai_persona(id,version,engine,prompt,"aiServerId","bodyOfKnowledgeLastUpdated")
 VALUES($6,1,'generic-openai','["Synthetic prompt"]',$5,'2019-02-03T04:05:06');
INSERT INTO virtual_contributor(id,"rowId",settings,"platformSettings","aiPersonaID","listedInStore","searchVisibility",
 "dataAccessMode","interactionModes","bodyOfKnowledgeType","accountId","knowledgeBaseId")
 VALUES($3,600,'{"privacy":{"knowledgeBaseContentVisible":true}}','{}',$6,true,'hidden','none','discussion-tagging',
 'alkemio-knowledge-base',$7,$4)`, pgx.QueryExecModeSimpleProtocol, vcProfile, kbProfile, vc, kb, server, persona, account)
	require.NoError(t, err)

	standalone := uuid.New()
	_, err = f.source.Exec(t.Context(), `INSERT INTO ai_persona(id,version,engine,prompt,"aiServerId")
 VALUES($1,1,'guidance','[]',$2)`, standalone, server)
	require.NoError(t, err)

	f.bindDSNs(t)
	cmd := exec.CommandContext(t.Context(), f.binary, "import", "--source-dsn-file", filepath.Join(f.dir, "source.dsn"),
		"--target-dsn-file", filepath.Join(f.dir, "target.dsn"), "--out", f.output,
		"--file-storage-config", filepath.Join(f.dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.dir, "legacy-storage.json")) // #nosec G204 -- locally built binary and private synthetic fixture paths.
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	var canonicalSpace, bodySpace, bodyScope uuid.UUID
	var created time.Time
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT id,created_at FROM entity WHERE entity_type='space' AND handle='source-space-00'`).Scan(&canonicalSpace, &created))
	require.Equal(t, uuid.Version(7), canonicalSpace.Version())
	seconds, nanos := canonicalSpace.Time().UnixTime()
	require.Equal(t, created.UnixMilli(), time.Unix(seconds, nanos).UnixMilli())
	require.NotEqual(t, f.spaces[0], canonicalSpace)
	require.Equal(t, canonicalSpace, f.importedSpaceID(t, f.spaces[0]))
	var childOrdered bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT id>$1 FROM entity
 WHERE entity_type='space' AND handle='source-space-01' AND parent_id=$1`, canonicalSpace).Scan(&childOrdered))
	require.True(t, childOrdered)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT id,authoring_scope_id FROM entity WHERE entity_type='space' AND parent_id=$1`, tpl).Scan(&bodySpace, &bodyScope))
	require.Equal(t, uuid.Version(7), bodySpace.Version())
	require.Equal(t, tpl, bodyScope)
	require.NotEqual(t, body, bodySpace)

	var count int
	var options []string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT array_agg(c.value ORDER BY c.sort_order)
 FROM choice_set s JOIN choice c ON c.choice_set_id=s.id WHERE s.owner_entity_id=$1 AND s.settings->>'selection'='one'`,
		classTemplate).Scan(&options))
	require.Equal(t, []string{"Option one", "Option two"}, options)
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM template_default
 WHERE owner_entity_id=platform_id() AND slot='subspace' AND template_id=$1`, tpl).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, f.target.QueryRow(t.Context(), `
SELECT count(*) FROM entity_reference
WHERE (owner_entity_id=$1 AND target_entity_id=$2 AND role='host')
   OR (owner_entity_id=$3 AND target_entity_id=ANY(ARRAY[$1,$4]) AND role='item')`,
		canonicalSpace, account, hub, pack).Scan(&count))
	require.Equal(t, 3, count)
	data, err := os.ReadFile(f.output) // #nosec G304 -- private synthetic fixture receipt.
	require.NoError(t, err)
	var summary struct{ Counts receipt.Report }
	require.NoError(t, json.Unmarshal(data, &summary))
	require.EqualValues(t, 1, summary.Counts["HUB01/items"].Refusals["missing_hub_item"].Count)
	require.NoError(t, f.target.QueryRow(t.Context(), `
SELECT count(*) FROM entity e JOIN template t ON t.id=e.id JOIN profile p ON p.entity_id=e.id
 JOIN entity_attribute g ON g.entity_id=$3 JOIN attribute_type ty ON ty.id=g.attribute_type_id
 JOIN link l ON l.owner_entity_id=$3
 WHERE e.id=$1 AND e.parent_id=$2 AND t.settings->>'level'='1' AND p.display_name='Fixture template'
 AND ty.name='guidelines' AND g.value='"Synthetic guideline text"' AND l.id=$4`, tpl, pack, bodySpace, guideLink).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, f.target.QueryRow(t.Context(), `
SELECT count(*) FROM entity e JOIN agent a ON a.id=e.id JOIN ai_persona p ON p.id=a.ai_persona_id
 JOIN entity k ON k.id=a.knowledge_entity_id JOIN entity_fact f ON f.entity_id=k.id
 WHERE e.id=$1 AND e.parent_id=$2 AND k.id=$3 AND k.parent_id=e.id AND p.id=$4 AND p.engine='generic'
 AND p.config->'prompts'='["Synthetic prompt"]' AND a.status='ready'
 AND f.fact_id='contents_visible' AND (f.value).boolean_value`, vc, account, kb, persona).Scan(&count))
	require.Equal(t, 1, count)

	// Imported recipients carry the same explicit contact default as newly created VCs.
	var contact string
	var allowed bool
	require.NoError(t, pgx.BeginFunc(t.Context(), f.target, func(tx pgx.Tx) error {
		ctx := t.Context()
		if _, err := tx.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true)`, f.users[0].ID.String()); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT (f.value).string_value,v.allowed FROM entity_fact f
 JOIN authz_evaluate(ARRAY[ROW($1,'CREATE_MESSAGE')]::authz_demand[]) v ON v.target=f.entity_id
 WHERE f.entity_id=$1 AND f.fact_id='contact'`, vc).Scan(&contact, &allowed)
	}))
	require.Equal(t, "any_registered", contact)
	require.True(t, allowed)
	require.NoError(t, f.target.QueryRow(t.Context(), `
SELECT count(*) FROM ai_persona p JOIN entity child ON child.id=p.id
 JOIN entity parent ON parent.id=child.parent_id
 WHERE p.id=$1 AND p.engine='guidance' AND parent.entity_type='ai_server'`, standalone).Scan(&count))
	require.Equal(t, 1, count)
}

func TestImporterDuplicatePlatformHandles(t *testing.T) {
	f := newImportFixture(t, "First catalogue host", "Second catalogue host")
	firstPack := uuid.MustParse("00000000-0000-0000-0000-000000000333")
	laterPack := uuid.MustParse("00000000-0000-0000-0000-000000000222")
	sameHostPack := uuid.MustParse("00000000-0000-0000-0000-000000000111")
	reservedPack := uuid.New()
	shortBase := strings.Repeat("a", 61)
	base := shortBase + "-bc"
	firstHub, laterHub, laterSet, laterTemplate := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	firstProfile, laterProfile, firstHubProfile, laterHubProfile, templateProfile := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	// Widen the synthetic pack column to exercise the target's 64-character limit.
	_, err := f.source.Exec(t.Context(), `
ALTER TABLE innovation_pack ALTER COLUMN "nameID" TYPE text;
UPDATE account SET "baselineLicensePlan"='{"spaceFree":1,"spacePlus":0,"spacePremium":0,
 "virtualContributor":0,"innovationPacks":0,"startingPages":0}';
INSERT INTO profile(id,version,"displayName",type) VALUES
 ($1,1,'First pack','innovation-pack'),($2,1,'Later pack','innovation-pack'),
 ($3,1,'First hub','innovation-pack'),($4,1,'Later hub','innovation-pack'),($5,1,'Later template','template'),
 ($14,1,'Later pack on first host','innovation-pack'),($16,1,'Existing suffix holder','innovation-pack');
INSERT INTO templates_set(id,version) VALUES($6,1);
INSERT INTO innovation_pack(id,version,"nameID","listedInStore","profileId","accountId","templatesSetId","rowId","createdDate")
 VALUES($7,1,$18,true,$1,$8,NULL,600,'2020-01-01Z'),
       ($9,1,$18,true,$2,$10,$6,601,'2021-01-01Z'),
       ($15,1,$18,true,$14,$8,NULL,602,'2022-01-01Z'),
       ($17,1,$19,true,$16,$10,NULL,603,'2023-01-01Z');
INSERT INTO innovation_hub(id,version,"nameID",subdomain,type,"listedInStore","profileId","accountId","innovationPackListFilter","createdDate")
 VALUES($11,1,'fixture-platform-hub','fixture-first-hub','list',true,$3,$8,concat_ws(',',$7::uuid,$9::uuid),'2020-01-01Z'),
       ($12,1,'fixture-platform-hub','fixture-later-hub','list',true,$4,$10,$7::uuid::text,'2021-01-01Z');
INSERT INTO template(id,version,"nameID",type,"profileId","templatesSetId","rowId","postDefaultDescription")
 VALUES($13,1,'fixture-later-template','post',$5,$6,602,'Synthetic response body')`,
		pgx.QueryExecModeSimpleProtocol, firstProfile, laterProfile, firstHubProfile, laterHubProfile, templateProfile,
		laterSet, firstPack, f.users[0].AccountID, laterPack, f.users[1].AccountID, firstHub, laterHub, laterTemplate,
		uuid.New(), sameHostPack, uuid.New(), reservedPack, base, shortBase+"-1")
	require.NoError(t, err)

	firstVC, laterVC, firstKB, laterKB, firstPersona, laterPersona := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err = f.source.Exec(t.Context(), `
DROP INDEX "UQ_actor_nameID_virtual_contributor";
INSERT INTO profile(id,version,"displayName",type) VALUES
 ($1,1,'First VC','virtual-contributor'),($2,1,'Later VC','virtual-contributor'),
 ($3,1,'First knowledge base','space'),($4,1,'Later knowledge base','space');
INSERT INTO actor(id,version,type,"nameID","profileId","createdDate") VALUES
 ($5,1,'virtual-contributor','fixture-platform-vc',$1,'2020-01-01Z'),
 ($6,1,'virtual-contributor','fixture-platform-vc',$2,'2021-01-01Z');
INSERT INTO knowledge_base(id,version,"profileId") VALUES($7,1,$3),($8,1,$4);
INSERT INTO ai_persona(id,version,engine,prompt) VALUES($9,1,'guidance','[]'),($10,1,'guidance','[]');
INSERT INTO virtual_contributor(id,"rowId",settings,"platformSettings","aiPersonaID","listedInStore","searchVisibility",
 "dataAccessMode","interactionModes","bodyOfKnowledgeType","accountId","knowledgeBaseId")
 VALUES($5,600,'{}','{}',$9,true,'hidden','none','discussion-tagging','alkemio-knowledge-base',$11,$7),
       ($6,601,'{}','{}',$10,true,'hidden','none','discussion-tagging','alkemio-knowledge-base',$12,$8)`, pgx.QueryExecModeSimpleProtocol,
		uuid.New(), uuid.New(), uuid.New(), uuid.New(), firstVC, laterVC, firstKB, laterKB, firstPersona, laterPersona,
		f.users[0].AccountID, f.users[1].AccountID)
	require.NoError(t, err)

	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, "%s", output)

	var kept []uuid.UUID
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT array_agg(e.id) FROM entity e JOIN profile p ON p.entity_id=e.id
	 WHERE e.handle IN ($1,'fixture-platform-hub','fixture-platform-vc')`, base).Scan(&kept))
	require.ElementsMatch(t, []uuid.UUID{sameHostPack, firstHub, firstVC}, kept)
	var handles []string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT array_agg(e.handle ORDER BY e.created_at)
 FROM entity e JOIN innovation_pack p ON p.id=e.id JOIN profile f ON f.entity_id=e.id
 WHERE p.listed AND e.id=ANY($1::uuid[])`, []uuid.UUID{firstPack, laterPack, sameHostPack, reservedPack}).Scan(&handles))
	require.Equal(t, []string{shortBase + "-3", shortBase + "-2", base, shortBase + "-1"}, handles)
	var rejected int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM entity WHERE id=ANY($1::uuid[])`,
		[]uuid.UUID{laterHub, laterVC, laterKB, laterPersona}).Scan(&rejected))
	require.Zero(t, rejected)
	var items []uuid.UUID
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT array_agg(target_entity_id) FROM entity_reference
 WHERE owner_entity_id=$1 AND role='item'`, firstHub).Scan(&items))
	require.ElementsMatch(t, []uuid.UUID{firstPack, laterPack}, items)
	var templateOwner uuid.UUID
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT e.parent_id FROM entity e
 JOIN template t ON t.id=e.id JOIN profile p ON p.entity_id=e.id WHERE e.id=$1`, laterTemplate).Scan(&templateOwner))
	require.Equal(t, laterPack, templateOwner)

	data, err := os.ReadFile(f.output) // #nosec G304 -- private synthetic fixture receipt.
	require.NoError(t, err)
	var summary struct{ Counts receipt.Report }
	require.NoError(t, json.Unmarshal(data, &summary))
	hub := summary.Counts["HUB01"]
	require.EqualValues(t, 6, hub.Read)
	require.EqualValues(t, 5, hub.Written)
	require.Equal(t, []uuid.UUID{laterHub}, hub.Refusals["duplicate_platform_handle"].IDs)
	require.Equal(t, receipt.Count{Read: 3, Written: 3}, summary.Counts["HUB01/handle_collision"])
	suffixed := summary.Counts["HUB01/handle_suffixed"]
	require.EqualValues(t, 2, suffixed.Written)
	require.Equal(t, []uuid.UUID{laterPack, firstPack}, suffixed.AlteredIDs)
	require.Equal(t, []receipt.URLChange{
		{SourceID: laterPack, OldPath: "/innovation-packs/" + base, NewHandle: shortBase + "-2"},
		{SourceID: firstPack, OldPath: "/innovation-packs/" + base, NewHandle: shortBase + "-3"},
	}, suffixed.URLChanges)
	require.Subset(t, summary.Counts["handle/served_url"].AlteredIDs, suffixed.AlteredIDs)
	require.Empty(t, summary.Counts["TPL01"].Refusals)
	require.EqualValues(t, 2, summary.Counts["HUB01/items"].Written)
	require.EqualValues(t, 1, summary.Counts["HUB01/items"].Refusals["missing_hub"].Count)
	require.Equal(t, []uuid.UUID{laterVC}, summary.Counts["VCA01"].Refusals["duplicate_platform_handle"].IDs)
	require.Equal(t, []uuid.UUID{laterKB}, summary.Counts["SPC05/knowledge_base"].Refusals["unavailable_knowledge_base_owner"].IDs)
	require.Equal(t, []uuid.UUID{laterPersona}, summary.Counts["VCA02"].Refusals["dependent_of_refused_vc"].IDs)
}

// The legacy promote value becomes the entity's promote fact; a source without the column
// and an unpromoted entity get the declared default (false).
func TestImporterCarriesPromoteFact(t *testing.T) {
	f := newImportFixture(t, "Promote host")
	ctx := t.Context()
	packs, vcs := []uuid.UUID{uuid.New(), uuid.New()}, []uuid.UUID{uuid.New(), uuid.New()}
	f.exec(t, `ALTER TABLE space ADD COLUMN promote boolean NOT NULL DEFAULT false;
ALTER TABLE innovation_pack ADD COLUMN promote boolean NOT NULL DEFAULT false;
ALTER TABLE virtual_contributor ADD COLUMN promote boolean NOT NULL DEFAULT false`)
	f.exec(t, `UPDATE space SET promote=true WHERE id=$1`, f.spaces[0])
	for i := range 2 {
		profile, kbProfile, kb, persona := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		f.exec(t, `INSERT INTO profile(id,version,"displayName",type) VALUES($1,1,'Promote pack','innovation-pack'),
 ($2,1,'Promote VC','virtual-contributor'),($3,1,'Promote knowledge base','space');
INSERT INTO innovation_pack(id,version,"nameID","listedInStore","profileId","accountId","rowId",promote)
 VALUES($4,1,'promote-pack-'||$6::int,true,$1,$5,700+$6::int,$6::int=0);
INSERT INTO actor(id,version,type,"nameID","profileId","createdDate")
 VALUES($7,1,'virtual-contributor','promote-vc-'||$6::int,$2,'2020-01-01Z');
INSERT INTO knowledge_base(id,version,"profileId") VALUES($8,1,$3);
INSERT INTO ai_persona(id,version,engine,prompt) VALUES($9,1,'guidance','[]');
INSERT INTO virtual_contributor(id,"rowId",settings,"platformSettings","aiPersonaID","listedInStore","searchVisibility",
 "dataAccessMode","interactionModes","bodyOfKnowledgeType","accountId","knowledgeBaseId",promote)
 VALUES($7,700+$6::int,'{}','{}',$9,true,'hidden','none','discussion-tagging','alkemio-knowledge-base',$5,$8,$6::int=0)`,
			profile, uuid.New(), kbProfile, packs[i], f.users[0].AccountID, i, vcs[i], kb, persona)
	}
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, "%s", output)
	promoted := map[uuid.UUID]bool{}
	rows, err := f.target.Query(ctx, `SELECT f.entity_id,(f.value).boolean_value FROM entity_fact f
 JOIN entity e ON e.id=f.entity_id AND e.entity_type=f.entity_type WHERE f.fact_id='promote'`)
	require.NoError(t, err)
	for rows.Next() {
		var id uuid.UUID
		var value bool
		require.NoError(t, rows.Scan(&id, &value))
		promoted[id] = value
	}
	require.NoError(t, rows.Err())
	var spaces int
	require.NoError(t, f.target.QueryRow(ctx, `SELECT count(*) FROM space`).Scan(&spaces))
	require.Len(t, promoted, spaces+len(packs)+len(vcs)) // every imported space, pack and VC carries the fact
	require.True(t, promoted[f.importedSpaceID(t, f.spaces[0])])
	require.False(t, promoted[f.importedSpaceID(t, f.spaces[3])])
	require.Equal(t, map[uuid.UUID]bool{packs[0]: true, packs[1]: false, vcs[0]: true, vcs[1]: false},
		map[uuid.UUID]bool{packs[0]: promoted[packs[0]], packs[1]: promoted[packs[1]], vcs[0]: promoted[vcs[0]], vcs[1]: promoted[vcs[1]]})
	report := f.report(t)
	for _, key := range []string{"SPC04/promote", "HUB01/promote", "VCA01/promote"} {
		require.Equal(t, int64(1), report[key].Read, key)
		require.Equal(t, int64(1), report[key].Written, key)
	}
}

func TestImporterTemplateRootSidebar(t *testing.T) {
	f := newImportFixture(t, "Template sidebar owner")
	set, manager := uuid.New(), uuid.New()
	f.exec(t, `INSERT INTO templates_set(id,version) VALUES($1,1);
 INSERT INTO templates_manager(id,version,"templatesSetId") VALUES($2,1,$1);
 UPDATE platform SET "templatesManagerId"=$2`, set, manager)
	tests := []struct {
		name     string
		level    int
		first    string
		want     string
		template uuid.UUID
	}{
		{name: "root-l0", level: 0, first: `{"sidebar":["about"]}`, template: uuid.New()},
		{name: "root-l1", level: 1, first: `{"sidebar":["community","about"]}`, want: `["community","about"]`, template: uuid.New()},
		{name: "root-l2", level: 2, first: `{"sidebar":[]}`, want: `[]`, template: uuid.New()},
		{name: "unset-l1", level: 1, first: `{}`, template: uuid.New()},
	}
	for i, tt := range tests {
		f.exec(t, `INSERT INTO profile(id,version,"displayName",type) VALUES ($1,1,$11,'template'),($2,1,$11,'space');
 INSERT INTO space_about(id,version,"profileId") VALUES($3,1,$2);
 INSERT INTO innovation_flow(id,version,settings) VALUES($4,1,'{}');
 INSERT INTO collaboration(id,version,"innovationFlowId") VALUES($5,1,$4);
 INSERT INTO template_content_space(id,version,"rowId",settings,level,"aboutId","createdDate","collaborationId")
 SELECT $6,1,$12,settings,$10,$3,'2012-03-04T05:06:07Z',$5 FROM space WHERE id=$9;
 INSERT INTO template(id,version,"nameID",type,"profileId","templatesSetId","contentSpaceId","rowId")
 VALUES($7,1,$11,'space',$1,$8,$6,$12);
 INSERT INTO innovation_flow_state(id,version,"displayName",settings,"sortOrder","innovationFlowId")
 VALUES(uuid_generate_v4(),1,'Later','{"sidebar":["activity"]}',5,$4),
       (uuid_generate_v4(),1,'First',$13,0,$4)`,
			uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), tt.template, set, f.spaces[0], tt.level, tt.name, 700+i, tt.first)
	}
	f.bindDSNs(t)
	out, err := f.run(t)
	require.NoError(t, err, string(out))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sidebar string
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT coalesce(s.settings->>'subspace_sidebar','')
 FROM entity e JOIN space s ON s.id=e.id WHERE e.parent_id=$1 AND e.authoring_scope_id=$1`, tt.template).Scan(&sidebar))
			if tt.want == "" {
				require.Empty(t, sidebar)
			} else {
				require.JSONEq(t, tt.want, sidebar)
			}
		})
	}
}

func TestImporterRestoresBundledTutorialMarkdown(t *testing.T) {
	f := newImportFixture(t, "Tutorial template host")
	specs, err := bootstrap.PlatformTemplates()
	require.NoError(t, err)
	var title, original string
	for _, spec := range specs {
		if spec.Slot != "tutorials" {
			continue
		}
		for _, post := range spec.Body.Posts {
			if post.Handle == "cleaning-up" {
				title, original = post.Profile.Name, *post.Profile.Description
			}
		}
	}
	require.Contains(t, original, "\n\n")
	flattened := strings.ReplaceAll(original, "\n", " ")
	custom := flattened + " Local instructions."
	stockPost := f.textCallout(t, f.spaces[0], &f.users[0].ID, "published", &flattened)
	customPost := f.textCallout(t, f.spaces[0], &f.users[0].ID, "published", &custom)
	spacePost := f.textCallout(t, f.spaces[0], &f.users[0].ID, "published", &flattened)
	set, manager, body, collab, posts, template := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	f.exec(t, `INSERT INTO profile(id,version,"displayName",type) VALUES ($1,1,'Tutorials','template'),($2,1,'Tutorial body','space');
 INSERT INTO space_about(id,version,"profileId") VALUES($3,1,$2);
 INSERT INTO templates_set(id,version) VALUES($4,1);
 INSERT INTO templates_manager(id,version,"templatesSetId") VALUES($5,1,$4);
 UPDATE platform SET "templatesManagerId"=$5;
 INSERT INTO callouts_set(id,version,type) VALUES($6,1,'collaboration');
 INSERT INTO collaboration(id,version,"calloutsSetId") VALUES($7,1,$6);
 INSERT INTO template_content_space(id,version,"rowId",settings,level,"aboutId","createdDate","collaborationId")
 SELECT $8,1,710,settings,0,$3,'2012-03-04T05:06:07Z',$7 FROM space WHERE id=$9;
 INSERT INTO template(id,version,"nameID",type,"profileId","templatesSetId","contentSpaceId","rowId")
 VALUES($10,1,'fixture-tutorials','space',$1,$4,$8,711);
 INSERT INTO template_default(id,version,type,"allowedTemplateType","templatesManagerId","templateId")
 VALUES(uuid_generate_v4(),1,'platform-space-tutorials','space',$5,$10);
 UPDATE callout SET "calloutsSetId"=$6 WHERE id IN ($11,$12);
 UPDATE profile SET "displayName"=$14 WHERE id IN (
   SELECT f."profileId" FROM callout c JOIN callout_framing f ON f.id=c."framingId" WHERE c.id IN ($11,$12,$13));`,
		uuid.New(), uuid.New(), uuid.New(), set, manager, posts, collab, body, f.spaces[0],
		template, stockPost, customPost, spacePost, title)
	f.bindDSNs(t)
	out, err := f.run(t)
	require.NoError(t, err, string(out))
	for id, expected := range map[uuid.UUID]string{stockPost: original, customPost: custom, spacePost: flattened} {
		var got string
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT description FROM profile WHERE entity_id=$1`, id).Scan(&got))
		require.Equal(t, expected, got)
	}
	repaired := f.report(t)["PRO06/tutorial_markdown"]
	require.EqualValues(t, 1, repaired.Written)
	require.Equal(t, []uuid.UUID{stockPost}, repaired.AlteredIDs)
}

// A template body whose legacy About title was cleared keeps its body: the template's nameID becomes its handle and
// the handle its title, so the template stays ready as a subspace default.
func TestImporterBlankTemplateBodyTitle(t *testing.T) {
	f := newImportFixture(t, "Template owner")
	set, manager, tpl, body, templateProfile, bodyProfile, bodyAbout := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := f.source.Exec(t.Context(), `
INSERT INTO profile(id,version,"displayName",type) VALUES ($1,1,'Fixture default','template'),($2,1,E'\t ','space');
INSERT INTO space_about(id,version,"profileId") VALUES($3,1,$2);
INSERT INTO templates_set(id,version) VALUES($4,1);
INSERT INTO templates_manager(id,version,"templatesSetId") VALUES($5,1,$4);
UPDATE platform SET "templatesManagerId"=$5;
INSERT INTO template_content_space(id,version,"rowId",settings,level,"aboutId","createdDate")
 SELECT $6,1,701,settings,1,$3,'2012-03-04T05:06:07Z' FROM space WHERE id=$8;
INSERT INTO template(id,version,"nameID",type,"profileId","templatesSetId","contentSpaceId","rowId")
 VALUES($7,1,'fixture-default','space',$1,$4,$6,702);
INSERT INTO template_default(id,version,type,"allowedTemplateType","templatesManagerId","templateId")
 VALUES (uuid_generate_v4(),1,'platform-subspace','space',$5,$7)`, pgx.QueryExecModeSimpleProtocol,
		templateProfile, bodyProfile, bodyAbout, set, manager, body, tpl, f.spaces[0])
	require.NoError(t, err)
	f.bindDSNs(t)
	out, err := f.run(t)
	require.NoError(t, err, string(out))
	var bodySpace uuid.UUID
	var handle, title string
	var ready bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT e.id,e.handle,p.display_name,template_ready($1) FROM entity e
 JOIN profile p ON p.entity_id=e.id WHERE e.entity_type='space' AND e.parent_id=$1`, tpl).Scan(&bodySpace, &handle, &title, &ready))
	require.Equal(t, "fixture-default", handle)
	require.Equal(t, handle, title)
	require.True(t, ready)
	require.Contains(t, f.report(t)["PRO06/handle_as_display_name"].AlteredIDs, bodySpace)
}

// A blank title on the catalogue template itself is not a template body: it is left for the profile check.
func TestImporterBlankCatalogueTemplateTitleIsNotRepaired(t *testing.T) {
	f := newImportFixture(t, "Template owner")
	set, manager, tpl, body, templateProfile, bodyProfile, bodyAbout := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := f.source.Exec(t.Context(), `
INSERT INTO profile(id,version,"displayName",type) VALUES ($1,1,E'\t ','template'),($2,1,'Fixture body','space');
INSERT INTO space_about(id,version,"profileId") VALUES($3,1,$2);
INSERT INTO templates_set(id,version) VALUES($4,1);
INSERT INTO templates_manager(id,version,"templatesSetId") VALUES($5,1,$4);
UPDATE platform SET "templatesManagerId"=$5;
INSERT INTO template_content_space(id,version,"rowId",settings,level,"aboutId","createdDate")
 SELECT $6,1,701,settings,1,$3,'2012-03-04T05:06:07Z' FROM space WHERE id=$8;
INSERT INTO template(id,version,"nameID",type,"profileId","templatesSetId","contentSpaceId","rowId")
 VALUES($7,1,'fixture-default','space',$1,$4,$6,702);
INSERT INTO template_default(id,version,type,"allowedTemplateType","templatesManagerId","templateId")
 VALUES (uuid_generate_v4(),1,'platform-subspace','space',$5,$7)`, pgx.QueryExecModeSimpleProtocol,
		templateProfile, bodyProfile, bodyAbout, set, manager, body, tpl, f.spaces[0])
	require.NoError(t, err)
	f.bindDSNs(t)
	out, err := f.run(t)
	require.NoError(t, err, string(out))
	var handle, title string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT e.handle,p.display_name FROM entity e JOIN profile p ON p.entity_id=e.id
 WHERE e.id=$1`, tpl).Scan(&handle, &title))
	require.Equal(t, "fixture-default", handle)
	require.Equal(t, "\t ", title, "only users and template bodies take their handle as title")
	report := f.report(t)
	require.Empty(t, report["PRO06/handle_as_display_name"].AlteredIDs)
	require.Empty(t, report["USR01/handle_as_display_name"].AlteredIDs)
}
