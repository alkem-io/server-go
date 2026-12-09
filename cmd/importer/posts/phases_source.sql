WITH selected AS (SELECT post_id id,source_kind FROM jsonb_to_recordset($1::jsonb) s(post_id uuid,source_kind text)
 WHERE source_kind IN ('callout','response','contribution')),
owners AS ( -- every collaboration owner: ordinary spaces and template content spaces
 SELECT id,level,"collaborationId" FROM admitted.space
 UNION ALL SELECT id,level,"collaborationId" FROM admitted.template_content_space
), flows AS (
 SELECT s.id owner,s.level,f.id,f.settings,f."currentStateID" current_state,f."updatedDate" used_at,
   f."profileId" profile_id,p.id found_profile,p."displayName" display_name,p.description
 FROM owners s JOIN admitted.collaboration c ON c.id=s."collaborationId"
 LEFT JOIN admitted.innovation_flow f ON f.id=c."innovationFlowId"
 LEFT JOIN admitted.profile p ON p.id=f."profileId"
 WHERE c."innovationFlowId" IS NOT NULL
), states AS (
 SELECT st.*,f.level,row_number() OVER(PARTITION BY f.id ORDER BY st."sortOrder",st.id) ordinal
 FROM flows f JOIN admitted.innovation_flow_state st ON st."innovationFlowId"=f.id
), main AS ( -- knowledge-base and template callouts have no flow
 SELECT p.id,s.id owner,f.id flow,t.id tagset,t.tags
 FROM selected p JOIN admitted.callout c ON c.id=p.id AND p.source_kind='callout'
 LEFT JOIN admitted.collaboration co ON co."calloutsSetId"=c."calloutsSetId"
 LEFT JOIN owners s ON s."collaborationId"=co.id
 LEFT JOIN flows f ON f.owner=s.id
 LEFT JOIN admitted.tagset t ON t."classificationId"=c."classificationId" AND t.name='flow-state'
), profile_phase_annotations AS (
 SELECT t.id,m.flow,t.tags,m.tags classification_phase FROM main m JOIN admitted.callout c ON c.id=m.id
 JOIN admitted.callout_framing f ON f.id=c."framingId"
 JOIN admitted.tagset t ON t."profileId"=f."profileId" AND lower(t.name)='flow-state' AND t."classificationId" IS NULL
), boards AS (
 SELECT m.id owner,tt.id,tt.type,t.type instance_type,tt.name definition_name,tt."allowedValues" allowed_values
 FROM main m JOIN admitted.callout c ON c.id=m.id
 JOIN admitted.tagset t ON t."classificationId"=c."classificationId" AND t.name='task'
 LEFT JOIN admitted.tagset_template tt ON tt.id=t."tagsetTemplateId"
), columns AS (
 SELECT b.id set_id,v.value,v.ordinality-1 sort_order
 FROM boards b CROSS JOIN LATERAL unnest(string_to_array(b.allowed_values,',')) WITH ORDINALITY v(value,ordinality)
), bindings AS (
 -- A post binds to the first phase of its flow with the exact spelling of its tag, (sort_order, id);
 -- one matching no phase of its own flow exactly (or with no phase tag; trim+casefold-only matches: 0 in both
 -- sources) is placed in the first phase, (sort_order, id)
 -- (legacy repair rule callouts.set.service.ts:788) and listed in the receipt.
 SELECT m.id,COALESCE(hit.id,first.id) stage_id,NULL::uuid column_set,NULL::text column_key,
 m.flow IS NOT NULL AND hit.id IS NULL moved
 FROM main m LEFT JOIN LATERAL (SELECT s.id FROM states s WHERE s."innovationFlowId"=m.flow AND s."displayName"=m.tags
 ORDER BY s."sortOrder",s.id LIMIT 1) hit ON true
 LEFT JOIN states first ON first."innovationFlowId"=m.flow AND first.ordinal=1
 UNION ALL
 SELECT p.id,NULL,b.id,CASE WHEN b.id IS NOT NULL THEN
   casefold(btrim(t.tags) COLLATE pg_catalog.pg_unicode_fast) END,false
 FROM selected p JOIN admitted.callout_contribution c ON
 (p.source_kind='response' AND c."postId"=p.id) OR (p.source_kind='contribution' AND c.id=p.id)
 LEFT JOIN boards b ON b.owner=c."calloutId"
 LEFT JOIN admitted.tagset t ON t."classificationId"=c."classificationId" AND t.name='task'
), comments AS (
 SELECT c.post_id,c.source_room_id room_id,c.source_room_created_at source_created_at,c.source_room_updated_at source_updated_at,
 c.source_found AND (c.source_room_id IS NULL OR (c.source_room_found AND c.owners=jsonb_build_array(c.post_id))) valid
 FROM jsonb_to_recordset((__COMMENTS_QUERY__)) c(post_id uuid,source_room_id uuid,source_room_created_at timestamptz,source_room_updated_at timestamptz,
 source_found boolean,source_room_found boolean,owners jsonb)
)
SELECT jsonb_build_object('stale_profile_phase_ids',ARRAY(SELECT a.id FROM profile_phase_annotations a WHERE NOT EXISTS(
 SELECT FROM states s WHERE s."innovationFlowId"=a.flow AND casefold(btrim(s."displayName") COLLATE pg_catalog.pg_unicode_fast)=casefold(btrim(a.tags) COLLATE pg_catalog.pg_unicode_fast)) ORDER BY a.id),
 'duplicate_profile_phase_ids',ARRAY(SELECT a.id FROM profile_phase_annotations a WHERE EXISTS(
 SELECT FROM states s WHERE s."innovationFlowId"=a.flow
 AND casefold(btrim(s."displayName") COLLATE pg_catalog.pg_unicode_fast)=casefold(btrim(a.tags) COLLATE pg_catalog.pg_unicode_fast)
 AND casefold(btrim(a.classification_phase) COLLATE pg_catalog.pg_unicode_fast)=casefold(btrim(a.tags) COLLATE pg_catalog.pg_unicode_fast)) ORDER BY a.id),
 'comments' ,COALESCE((SELECT jsonb_agg(to_jsonb(c) ORDER BY post_id) FROM comments c),'[]'),
 'flows',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',id,'owner',owner,'current_state',current_state,'used_at',used_at,'settings',
   CASE WHEN settings?'minimumNumberOfStates' THEN jsonb_build_object('min',settings->'minimumNumberOfStates') ELSE '{}'::jsonb END
   ||CASE WHEN settings?'maximumNumberOfStates' THEN jsonb_build_object('max',settings->'maximumNumberOfStates') ELSE '{}'::jsonb END
   ||CASE WHEN display_name IS NOT NULL THEN jsonb_build_object('display_name',display_name) ELSE '{}'::jsonb END
   ||CASE WHEN description IS NOT NULL THEN jsonb_build_object('description',description) ELSE '{}'::jsonb END)
   ORDER BY id) FROM flows),'[]'::jsonb),
 'states',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',st.id,'flow',st."innovationFlowId",'value',st."displayName",
   'default_template',st."defaultCalloutTemplateId",'used_at',st."updatedDate",
   'description',st.description,'sort_order',st."sortOrder",'settings',
   COALESCE((SELECT jsonb_object_agg(k.target,st.settings->k.source) FROM
     (VALUES('visible','visible'),('descriptionDisplayMode','description_display_mode'),('showPublishDetails','show_publish_details'),
       ('allowNewCallouts','allow_new_posts'),('sidebar','sidebar')) k(source,target)
     WHERE st.settings?k.source AND (st.level=0 OR k.source<>'sidebar')),'{}'::jsonb)
   ||CASE WHEN st.level=0 THEN jsonb_build_object('protected',st.ordinal<=4) ELSE '{}'::jsonb END)
   ORDER BY st."innovationFlowId",st."sortOrder",st.id) FROM states st),'[]'::jsonb),
 'boards',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',id,'owner',owner) ORDER BY id) FROM boards),'[]'::jsonb),
 'columns',COALESCE((SELECT jsonb_agg(to_jsonb(c) ORDER BY set_id,sort_order) FROM columns c),'[]'::jsonb),
 'bindings',COALESCE((SELECT jsonb_agg(to_jsonb(b) ORDER BY id) FROM bindings b),'[]'::jsonb),
 'valid',
 NOT EXISTS(SELECT FROM comments WHERE valid IS DISTINCT FROM true)
 AND (SELECT count(*) FROM bindings)=(SELECT count(*) FROM selected)
 AND NOT EXISTS(SELECT id FROM bindings GROUP BY id HAVING count(*)<>1)
 AND NOT EXISTS(SELECT owner FROM flows GROUP BY owner HAVING count(*)<>1)
 AND NOT EXISTS(SELECT FROM flows WHERE id IS NULL)
 AND NOT EXISTS(SELECT FROM flows WHERE profile_id IS NOT NULL AND found_profile IS NULL)
 AND NOT EXISTS(SELECT FROM flows f WHERE f.current_state IS NOT NULL AND NOT EXISTS(
   SELECT FROM states s WHERE s.id=f.current_state AND s."innovationFlowId"=f.id))
 AND NOT EXISTS(SELECT id FROM boards GROUP BY id HAVING count(*)<>1)
 AND NOT EXISTS(SELECT FROM main m WHERE m.flow IS NOT NULL AND NOT EXISTS(
   SELECT FROM bindings b WHERE b.id=m.id AND b.stage_id IS NOT NULL))
 AND NOT EXISTS(SELECT FROM boards WHERE id IS NULL OR type<>'select-one' OR instance_type<>'select-one'
   OR definition_name<>'task' OR COALESCE(allowed_values,'')='')
 AND NOT EXISTS(SELECT FROM columns WHERE btrim(value)='')
 AND NOT EXISTS(SELECT set_id FROM columns GROUP BY set_id,
   casefold(btrim(value) COLLATE pg_catalog.pg_unicode_fast) HAVING count(*)>1)
 AND NOT EXISTS(SELECT FROM bindings b WHERE b.column_set IS NOT NULL AND NOT EXISTS(
   SELECT FROM columns c WHERE c.set_id=b.column_set
   AND casefold(btrim(c.value) COLLATE pg_catalog.pg_unicode_fast)=b.column_key)));
