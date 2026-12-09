-- Polls: the poll is the post's core.poll_option choice set with the source poll/option UUIDs; a vote is one per-actor
-- label per selected option; max 0 stays 0 (unlimited).
INSERT INTO choice_set(id,attribute_type_id,owner_entity_id,name,settings)
 SELECT p.id,t.id,p.post_id,'default',p.settings FROM import_post_kinds k
 CROSS JOIN LATERAL jsonb_to_recordset(k.payload->'polls') p(id uuid,post_id uuid,settings jsonb)
 JOIN attribute_type t ON t.namespace='core' AND t.name='poll_option';
-- Within one poll the first option by (sort_order, id) keeps its text and each later option with the exact same text
-- becomes '<text> (2)', '<text> (3)' in that order; options and votes keep their ids.
-- A suffixed text that still collides stops the import at the choice uniqueness constraint.
CREATE TEMP TABLE import_post_poll_options ON COMMIT DROP AS
 SELECT o.id,o.poll,o.value,o.sort_order,row_number() OVER (PARTITION BY o.poll,o.value ORDER BY o.sort_order,o.id) twin
 FROM import_post_kinds k CROSS JOIN LATERAL jsonb_to_recordset(k.payload->'options') o(id uuid,poll uuid,value text,sort_order integer);
INSERT INTO choice(id,choice_set_id,value,sort_order)
 SELECT id,poll,CASE WHEN twin>1 THEN value||' ('||twin||')' ELSE value END,sort_order FROM import_post_poll_options;
CREATE TEMP TABLE import_post_labels ON COMMIT DROP AS
 SELECT 'poll_vote' kind,v.id source_id,v.post_id,c.id value_id,v.actor,v.created_at FROM import_post_kinds k
 CROSS JOIN LATERAL jsonb_to_recordset(k.payload->'votes') v(id uuid,post_id uuid,actor uuid,created_at timestamptz,option text)
 LEFT JOIN choice c ON c.id::text=v.option AND c.choice_set_id IN (SELECT id FROM choice_set WHERE owner_entity_id=v.post_id)
 UNION ALL -- event type: a record-wide label (actor NULL) in the platform core.event_type vocabulary
 SELECT 'event_type',e.post_id,e.post_id,c.id,NULL,NULL FROM import_post_kinds k
 CROSS JOIN LATERAL jsonb_to_recordset(k.payload->'events') e(post_id uuid,value text)
 LEFT JOIN (choice c JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type t ON t.id=s.attribute_type_id
 AND t.namespace='core' AND t.name='event_type') ON c.value=e.value;
INSERT INTO label(entity_id,value_id,actor_id,created_at)
 SELECT l.post_id,l.value_id,l.actor,COALESCE(l.created_at,e.created_at) FROM import_post_labels l JOIN entity e ON e.id=l.post_id
 WHERE l.value_id IS NOT NULL;
-- Collections: the stored selection is an ordered entity_reference role=item; a target outside the import is counted.
-- A selected space is found under its regenerated id; a selected actor keeps its id.
CREATE TEMP TABLE import_post_selections ON COMMIT DROP AS
 SELECT s.post_id,t.id::text target,s.sort_order,EXISTS(SELECT FROM entity e WHERE e.id=t.id) found FROM import_post_kinds k
 CROSS JOIN LATERAL jsonb_to_recordset(k.payload->'selections') s(post_id uuid,target text,sort_order integer)
 CROSS JOIN LATERAL (SELECT COALESCE((SELECT m.target_id FROM import_entity_ids m WHERE m.source_table='space' AND m.source_id::text=s.target),
 CASE WHEN s.target ~* '^[0-9a-f-]{36}$' THEN s.target::uuid END) id) t;
INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order)
 SELECT post_id,target::uuid,'item',sort_order FROM import_post_selections WHERE found;
-- Payload links: a framing link is the post's cta link, a link response's link its item link; source link UUID kept.
INSERT INTO link(id,owner_entity_id,role,uri,title,description,created_by,created_at)
 SELECT l.id,l.post_id,t.id,l.uri,l.title,l.description,m.entity_id,l.created_at FROM import_post_kinds k
 CROSS JOIN LATERAL jsonb_to_recordset(k.payload->'links') l(id uuid,post_id uuid,role text,uri text,title text,description text,created_at timestamptz)
 JOIN attribute_type t ON t.namespace='core.link_role' AND t.name=l.role
 CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-creator';
-- Form answers: the stored snapshot, unchanged.
INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by,updated_at)
 SELECT a.post_id,t.id,a.answers,e.created_by,a.at FROM import_post_kinds k
 CROSS JOIN LATERAL jsonb_to_recordset(k.payload->'answers') a(post_id uuid,answers jsonb,at timestamptz)
 JOIN entity e ON e.id=a.post_id JOIN attribute_type t ON t.namespace='core' AND t.name='form_answers';
-- Area keys (spine contract).
DECLARE import_post_kinds_report CURSOR FOR SELECT COALESCE(jsonb_object_agg(key,value),'{}') FROM (
 SELECT 'PST10/poll' key,jsonb_build_object('Read',jsonb_array_length(payload->'polls'),'Written',jsonb_array_length(payload->'polls')) value FROM import_post_kinds
 UNION ALL SELECT 'PST10/renamed_option',jsonb_build_object('Written',count(*),'AlteredIDs',COALESCE(jsonb_agg(id ORDER BY id),'[]'))
 FROM import_post_poll_options WHERE twin>1
 UNION ALL SELECT 'PST10/options',jsonb_build_object('Read',jsonb_array_length(payload->'options'),'Written',jsonb_array_length(payload->'options')) FROM import_post_kinds
 UNION ALL SELECT 'PST07/links',jsonb_build_object('Read',jsonb_array_length(payload->'links'),'Written',jsonb_array_length(payload->'links')) FROM import_post_kinds
 UNION ALL SELECT 'PST11/answers',jsonb_build_object('Read',jsonb_array_length(payload->'answers'),'Written',jsonb_array_length(payload->'answers')) FROM import_post_kinds
 UNION ALL SELECT CASE kind WHEN 'poll_vote' THEN 'PST10/votes' ELSE 'PST12/event_type' END,jsonb_build_object('Read',count(*),
 'Written',count(*) FILTER (WHERE value_id IS NOT NULL),'Skipped',count(*) FILTER (WHERE value_id IS NULL),
 'Refusals',CASE WHEN count(*) FILTER (WHERE value_id IS NULL)>0 THEN jsonb_build_object('value_not_declared',jsonb_build_object(
 'Count',count(*) FILTER (WHERE value_id IS NULL),'IDs',jsonb_agg(source_id ORDER BY source_id) FILTER (WHERE value_id IS NULL))) ELSE '{}' END)
 FROM import_post_labels GROUP BY kind
 UNION ALL SELECT 'PST13/selections',jsonb_build_object('Read',count(*),'Written',count(*) FILTER (WHERE found),
 'Skipped',count(*) FILTER (WHERE NOT found),'Refusals',CASE WHEN count(*) FILTER (WHERE NOT found)>0 THEN
 jsonb_build_object('target_not_imported',jsonb_build_object('Count',count(*) FILTER (WHERE NOT found),
 'IDs',jsonb_agg(DISTINCT post_id) FILTER (WHERE NOT found))) ELSE '{}' END)
 FROM import_post_selections) r;
