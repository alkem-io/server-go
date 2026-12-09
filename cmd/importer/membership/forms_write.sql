-- The legacy platform form lands on the platform entity, where the seed declares
-- core.application_form and finds it present at core's first start.
CREATE TEMP TABLE import_forms ON COMMIT DROP AS
 SELECT f.*,e.id loaded_owner FROM jsonb_to_recordset($1::jsonb->'forms') f(id uuid,resource uuid,resource_type text,value jsonb)
 LEFT JOIN import_entity_ids s ON f.resource_type='space' AND s.source_table IN ('space','template_content_space') AND s.source_id=f.resource
 LEFT JOIN entity e ON e.id=CASE WHEN f.resource_type='platform' THEN platform_id() ELSE COALESCE(s.target_id,f.resource) END AND e.entity_type::text=f.resource_type;
INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT f.loaded_owner,t.id,f.value,m.entity_id FROM import_forms f CROSS JOIN attribute_type t CROSS JOIN entity_marker m
 WHERE f.loaded_owner IS NOT NULL AND t.namespace='core' AND t.name='application_form' AND m.name='legacy-unrecorded-updater';
DECLARE import_membership_report CURSOR FOR SELECT jsonb_build_object(
 'form',jsonb_build_object('Read',($1::jsonb->>'forms_read')::bigint,
 'Written',(SELECT count(*) FROM import_forms WHERE loaded_owner IS NOT NULL),
 'Skipped',jsonb_array_length($1::jsonb->'orphan_form_ids')+(SELECT count(*) FROM import_forms WHERE loaded_owner IS NULL),
 'SkippedIDs',($1::jsonb->'orphan_form_ids')||COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM import_forms WHERE loaded_owner IS NULL),'[]')),
 'form/source_orphan',jsonb_build_object('Skipped',jsonb_array_length($1::jsonb->'orphan_form_ids'),'SkippedIDs',$1::jsonb->'orphan_form_ids'),
 'form/unloaded_endpoint',jsonb_build_object('Skipped',(SELECT count(*) FROM import_forms WHERE loaded_owner IS NULL),
 'SkippedIDs',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM import_forms WHERE loaded_owner IS NULL),'[]')))
 ||(SELECT jsonb_object_agg(k.kind,jsonb_build_object('Read',($1::jsonb->'request_read'->>k.kind)::bigint,
 'Written',(SELECT count(*) FROM import_requests r WHERE r.kind=k.kind AND skip IS NULL),
 'Skipped',(SELECT count(*) FROM import_requests r WHERE r.kind=k.kind AND skip IS NOT NULL)+(SELECT count(*) FROM jsonb_to_recordset($1::jsonb->'request_orphans') o(id uuid,kind text) WHERE o.kind=k.kind),
 'SkippedIDs',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM (
 SELECT id FROM import_requests r WHERE r.kind=k.kind AND skip IS NOT NULL
 UNION ALL SELECT id FROM jsonb_to_recordset($1::jsonb->'request_orphans') o(id uuid,kind text) WHERE o.kind=k.kind) s),'[]')))
 FROM (VALUES('membership_application'),('membership_invitation'),('platform_invitation')) k(kind))
 ||jsonb_build_object('nvp',jsonb_build_object('Read',($1::jsonb->>'nvp_read')::bigint,
 'Written',(SELECT count(DISTINCT a.source_id) FROM import_request_answers a JOIN import_requests r ON r.id=a.request_id WHERE r.skip IS NULL),
 'Skipped',jsonb_array_length($1::jsonb->'orphan_nvp_ids'),'SkippedIDs',$1::jsonb->'orphan_nvp_ids'),
 'platform_invitation/lowercased',jsonb_build_object('Written',(SELECT count(*) FROM import_invitation_emails),
 'AlteredIDs',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM import_invitation_emails),'[]')),
 'membership_request/restored_initial',jsonb_build_object('Written',(SELECT count(*) FROM import_requests WHERE skip IS NULL AND restored_initial),
 'AlteredIDs',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM import_requests WHERE skip IS NULL AND restored_initial),'[]')),
 'platform_invitation/dropped_name_value',jsonb_build_object('Skipped',jsonb_array_length($1::jsonb->'dropped_names'),'SkippedIDs',$1::jsonb->'dropped_names'),
 'membership_request/unrecorded_creator',jsonb_build_object('Written',(SELECT count(*) FROM import_requests WHERE skip IS NULL AND creator IS NULL),
 'AlteredIDs',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM import_requests WHERE skip IS NULL AND creator IS NULL),'[]')),
 'membership_request/parked_creator',jsonb_build_object('Written',(SELECT count(*) FROM import_requests WHERE skip IS NULL AND creator IS NOT NULL AND creator_absent),
 'AlteredIDs',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM import_requests WHERE skip IS NULL AND creator IS NOT NULL AND creator_absent),'[]')))
 ||COALESCE((SELECT jsonb_object_agg('membership_request/'||skip,jsonb_build_object('Skipped',n,'SkippedIDs',ids))
 FROM (SELECT skip,count(*) n,jsonb_agg(id ORDER BY id) ids FROM import_requests WHERE skip IS NOT NULL GROUP BY skip) s),'{}')
 ||COALESCE((SELECT jsonb_object_agg('membership_request/'||disposition||'_value',jsonb_build_object('Skipped',n,'SkippedIDs',ids))
 FROM (SELECT disposition,count(*) n,jsonb_agg(request_id ORDER BY request_id) ids
 FROM jsonb_to_recordset($1::jsonb->'roles') r(request_id uuid,disposition text) WHERE disposition IS NOT NULL GROUP BY disposition) s),'{}');
