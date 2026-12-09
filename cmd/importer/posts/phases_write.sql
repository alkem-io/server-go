CREATE TEMP TABLE import_post_phases(payload jsonb CHECK((payload->'valid'='true'::jsonb) IS TRUE)) ON COMMIT DROP;
INSERT INTO import_post_phases VALUES($1::jsonb);
CREATE TEMP TABLE import_post_phase_columns ON COMMIT DROP AS
 SELECT c.*,uuidv7() id FROM import_post_phases p CROSS JOIN LATERAL
 jsonb_to_recordset(p.payload->'columns') c(set_id uuid,value text,sort_order integer);
-- Space and template-content-space ids are regenerated: flow owners go
-- through the import's legacy->new map.
CREATE TEMP TABLE import_post_flows ON COMMIT DROP AS
 SELECT f.id,m.target_id owner,f.current_state,f.settings FROM import_post_phases p
 CROSS JOIN LATERAL jsonb_to_recordset(p.payload->'flows') f(id uuid,owner uuid,current_state uuid,settings jsonb)
 JOIN import_entity_ids m ON m.source_id=f.owner AND m.source_table IN ('space','template_content_space');
INSERT INTO choice_set(id,attribute_type_id,owner_entity_id,name,settings)
 SELECT f.id,t.id,f.owner,'default',cfg.options->'stage_settings' || f.settings FROM import_post_flows f
 JOIN entity e ON e.id=f.owner
 JOIN entity_type_config cfg ON cfg.entity_type=e.entity_type
 CROSS JOIN attribute_type t WHERE t.namespace='core' AND t.name='stage'
 UNION ALL
 SELECT b.id,t.id,b.owner,'default',cfg.options->'stage_settings' FROM import_post_phases p
 CROSS JOIN LATERAL jsonb_to_recordset(p.payload->'boards') b(id uuid,owner uuid)
 JOIN entity e ON e.id=b.owner
 JOIN entity_type_config cfg ON cfg.entity_type=e.entity_type
 CROSS JOIN attribute_type t WHERE t.namespace='core' AND t.name='stage';
-- The naming rule: a blank phase becomes
-- 'Phase <n>', n its 1-based (sort_order,id) position in its flow; in a trim+casefold duplicate group the first by
-- (sort_order,id) keeps the name and each later one gets ' (2)', ' (3)' in that order. A resulting name that is still
-- taken in its flow (0 in both sources) stops the import at the distinct-name constraint. Posts stay bound by phase id.
CREATE FUNCTION pg_temp.import_phase_name(p_name text,p_position bigint,p_rank bigint) RETURNS text
LANGUAGE sql IMMUTABLE AS $$ SELECT CASE WHEN btrim(p_name)='' THEN 'Phase '||p_position
 WHEN p_rank>1 THEN p_name||' ('||p_rank||')' ELSE p_name END $$;
CREATE TEMP TABLE import_post_phase_names(id uuid PRIMARY KEY,flow uuid NOT NULL,source_name text NOT NULL,
 name text NOT NULL CHECK (btrim(name)<>''),key text NOT NULL,blank boolean NOT NULL,duplicate boolean NOT NULL,
 UNIQUE (flow,key)) ON COMMIT DROP; -- after naming every phase of a flow has a distinct, non-blank name
INSERT INTO import_post_phase_names
 SELECT id,flow,value,n,casefold(btrim(n) COLLATE pg_catalog.pg_unicode_fast),blank,NOT blank AND rank>1
 FROM (SELECT r.*,pg_temp.import_phase_name(r.value,r.position,r.rank) n FROM (
 SELECT s.id,s.flow,s.value,btrim(s.value)='' blank,row_number() OVER (PARTITION BY s.flow ORDER BY s.sort_order,s.id) position,
 row_number() OVER (PARTITION BY s.flow,casefold(btrim(s.value) COLLATE pg_catalog.pg_unicode_fast) ORDER BY s.sort_order,s.id) rank
 FROM import_post_phases p CROSS JOIN LATERAL jsonb_to_recordset(p.payload->'states') s(id uuid,flow uuid,value text,sort_order integer)
 WHERE s.flow IN (SELECT id FROM import_post_flows)) r) x;
INSERT INTO choice(id,choice_set_id,value,description,sort_order,settings)
 SELECT s.id,s.flow,n.name,s.description,s.sort_order,s.settings FROM import_post_phases p
 CROSS JOIN LATERAL jsonb_to_recordset(p.payload->'states') s(id uuid,flow uuid,description text,sort_order integer,settings jsonb)
 JOIN import_post_phase_names n ON n.id=s.id
 UNION ALL SELECT id,set_id,value,NULL,sort_order,'{}'::jsonb FROM import_post_phase_columns;
-- A stage's default post template is a stage_template_default row only where the legacy state has one and the template
-- is imported; a default naming no imported template is counted.
CREATE TEMP TABLE import_stage_templates ON COMMIT DROP AS
 SELECT s.id stage_id,s.default_template template_id,EXISTS(SELECT FROM template t WHERE t.id=s.default_template) found
 FROM import_post_phases p CROSS JOIN LATERAL jsonb_to_recordset(p.payload->'states') s(id uuid,flow uuid,default_template uuid)
 WHERE s.default_template IS NOT NULL AND s.flow IN (SELECT id FROM import_post_flows);
INSERT INTO stage_template_default(stage_id,template_id) SELECT stage_id,template_id FROM import_stage_templates WHERE found;
-- The four legacy boards are the post kind task_board.
UPDATE post target SET content_kind='task_board' FROM import_post_phases p
 CROSS JOIN LATERAL jsonb_to_recordset(p.payload->'boards') b(owner uuid) WHERE target.id=b.owner;
UPDATE space target SET current_stage_id=f.current_state FROM import_post_flows f WHERE target.id=f.owner;
UPDATE post target SET stage_id=COALESCE(b.stage_id,c.id)
 FROM import_post_phases p CROSS JOIN LATERAL
 jsonb_to_recordset(p.payload->'bindings') b(id uuid,stage_id uuid,column_set uuid,column_key text)
 LEFT JOIN import_post_phase_columns c ON c.set_id=b.column_set
 AND casefold(btrim(c.value) COLLATE pg_catalog.pg_unicode_fast)=b.column_key
 WHERE target.id=b.id;
CREATE TEMP TABLE import_post_comments_source(
 post_id uuid PRIMARY KEY,room_id uuid UNIQUE,source_created_at timestamptz,source_updated_at timestamptz,
 UNIQUE(room_id,post_id),FOREIGN KEY(room_id,post_id) REFERENCES import_comments_history(room_id,post_id),
 CHECK((room_id IS NULL)=(source_created_at IS NULL))) ON COMMIT DROP;
INSERT INTO import_post_comments_source SELECT * FROM jsonb_to_recordset((SELECT payload->'comments' FROM import_post_phases))
 c(post_id uuid,room_id uuid,source_created_at timestamptz,source_updated_at timestamptz);
ALTER TABLE import_comments_history ADD FOREIGN KEY(room_id,post_id) REFERENCES import_post_comments_source(room_id,post_id);
CREATE TEMP TABLE import_post_comments_rows(id uuid,post_id uuid,source_room uuid,carried boolean) ON COMMIT DROP;
WITH created AS (
 INSERT INTO entity(entity_type,parent_id,created_by)
 SELECT 'room',c.post_id,m.entity_id FROM import_post_comments_source c JOIN post p ON p.id=c.post_id
 JOIN post_kind k ON k.kind=p.content_kind LEFT JOIN import_comments_history h ON h.post_id=c.post_id
 CROSS JOIN entity_marker m WHERE k.has_room AND h.has_history IS DISTINCT FROM true AND NOT EXISTS(SELECT FROM entity a WHERE a.id=c.post_id AND a.authoring_scope_id IS NOT NULL) AND m.name='legacy-unrecorded-creator'
 RETURNING id,parent_id)
INSERT INTO import_post_comments_rows SELECT e.id,e.parent_id,c.room_id,false FROM created e JOIN import_post_comments_source c ON c.post_id=e.parent_id;
WITH carried AS ( -- the legacy room updatedDate is entity.updated_at
 INSERT INTO entity(id,entity_type,parent_id,created_by,created_at,updated_at)
 SELECT c.room_id,'room',c.post_id,m.entity_id,c.source_created_at,c.source_updated_at FROM import_post_comments_source c JOIN post p ON p.id=c.post_id
 JOIN post_kind k ON k.kind=p.content_kind JOIN import_comments_history h ON h.post_id=c.post_id
 CROSS JOIN entity_marker m WHERE k.has_room AND h.has_history AND NOT EXISTS(SELECT FROM entity a WHERE a.id=c.post_id AND a.authoring_scope_id IS NOT NULL) AND m.name='legacy-unrecorded-creator'
 RETURNING id,parent_id)
INSERT INTO import_post_comments_rows SELECT id,parent_id,id,true FROM carried;
INSERT INTO room(id,kind) SELECT id,'comments' FROM import_post_comments_rows;
CREATE TEMP TABLE import_post_comments_authoring ON COMMIT DROP AS SELECT count(*) n FROM import_post_comments_source c
 JOIN entity a ON a.id=c.post_id WHERE a.authoring_scope_id IS NOT NULL;
CREATE TEMP TABLE import_post_flow_refused ON COMMIT DROP AS
 SELECT f.id FROM import_post_phases p CROSS JOIN LATERAL jsonb_to_recordset(p.payload->'flows') f(id uuid)
 WHERE f.id NOT IN (SELECT id FROM import_post_flows);
-- Area keys (spine contract): PST04 flows/stages, PST06 comments rooms.
DECLARE import_post_phase_report CURSOR FOR SELECT jsonb_build_object(
 'PST04',jsonb_build_object('Read',jsonb_array_length(payload->'flows'),'Written',(SELECT count(*) FROM import_post_flows),
 'Skipped',(SELECT count(*) FROM import_post_flow_refused),'Refusals',CASE WHEN EXISTS(SELECT FROM import_post_flow_refused)
 THEN jsonb_build_object('space_not_imported',jsonb_build_object('Count',(SELECT count(*) FROM import_post_flow_refused),
 'IDs',(SELECT jsonb_agg(id ORDER BY id) FROM import_post_flow_refused))) ELSE '{}' END),
 'PST04/states',jsonb_build_object('Read',jsonb_array_length(payload->'states'),
 'Written',(SELECT count(*) FROM jsonb_to_recordset(payload->'states') s(flow uuid) WHERE s.flow IN (SELECT id FROM import_post_flows))),
 'PST04/named_phase',jsonb_build_object('Written',(SELECT count(*) FROM import_post_phase_names WHERE blank),
 'AlteredIDs',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM import_post_phase_names WHERE blank),'[]')),
 'PST04/renamed_phase',jsonb_build_object('Written',(SELECT count(*) FROM import_post_phase_names WHERE duplicate),
 'AlteredIDs',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM import_post_phase_names WHERE duplicate),'[]')),
 'PST04/first_phase',jsonb_build_object('Written',(SELECT count(*) FROM jsonb_to_recordset(payload->'bindings') b(moved boolean) WHERE moved),
 'AlteredIDs',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM jsonb_to_recordset(payload->'bindings') b(id uuid,moved boolean) WHERE moved),'[]')),
 'PST04/post_stage',jsonb_build_object('Written',(SELECT count(*) FROM jsonb_to_recordset(payload->'bindings') b(stage_id uuid,column_set uuid) WHERE stage_id IS NOT NULL OR column_set IS NOT NULL)),
 'PST04/board_columns',jsonb_build_object('Written',(SELECT count(*) FROM import_post_phase_columns)),
 'PST04/task_board',jsonb_build_object('Written',jsonb_array_length(payload->'boards')),
 'PST04/stage_template_default',jsonb_build_object('Read',(SELECT count(*) FROM import_stage_templates),
 'Written',(SELECT count(*) FROM import_stage_templates WHERE found),'Skipped',(SELECT count(*) FROM import_stage_templates WHERE NOT found),
 'Refusals',CASE WHEN EXISTS(SELECT FROM import_stage_templates WHERE NOT found) THEN jsonb_build_object('template_not_imported',
 jsonb_build_object('Count',(SELECT count(*) FROM import_stage_templates WHERE NOT found),
 'IDs',(SELECT jsonb_agg(stage_id ORDER BY stage_id) FROM import_stage_templates WHERE NOT found))) ELSE '{}' END),
 'PST04/stale_profile_annotation',jsonb_build_object('Read',jsonb_array_length(payload->'stale_profile_phase_ids'),'Skipped',jsonb_array_length(payload->'stale_profile_phase_ids'),'SkippedIDs',payload->'stale_profile_phase_ids'),
 'PST04/duplicate_profile_annotation',jsonb_build_object('Read',jsonb_array_length(payload->'duplicate_profile_phase_ids'),'Skipped',jsonb_array_length(payload->'duplicate_profile_phase_ids'),'SkippedIDs',payload->'duplicate_profile_phase_ids'),
 'PST06',jsonb_build_object('Read',(SELECT count(*) FROM import_post_comments_source),'Written',(SELECT count(*) FROM import_post_comments_rows)),
 'PST06/carried',jsonb_build_object('Written',(SELECT count(*) FROM import_post_comments_rows WHERE carried)),
 'PST06/initialized',jsonb_build_object('Written',(SELECT count(*) FROM import_post_comments_rows WHERE NOT carried),
 'AlteredIDs',ARRAY(SELECT id FROM import_post_comments_rows WHERE NOT carried ORDER BY id)),
 'PST06/omitted_empty_source',jsonb_build_object('Skipped',(SELECT count(*) FROM import_post_comments_rows WHERE NOT carried AND source_room IS NOT NULL),
 'SkippedIDs',ARRAY(SELECT source_room FROM import_post_comments_rows WHERE NOT carried AND source_room IS NOT NULL ORDER BY source_room)),
 'PST06/authoring_excluded',jsonb_build_object('Skipped',(SELECT n FROM import_post_comments_authoring))) FROM import_post_phases;
