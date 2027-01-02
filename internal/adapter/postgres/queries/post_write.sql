-- name: PostWriteState :many
WITH spaces AS MATERIALIZED (
 SELECT array_agg(a.id ORDER BY a.depth) AS ids FROM entity_ancestors(sqlc.arg(id)::uuid) a
 WHERE a.entity_type='space'
), target AS MATERIALIZED (
 SELECT p.*,e.parent_id,e.authoring_scope_id,e.created_by,
  COALESCE((spaces.ids[1])::uuid,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS space_id,
  ancestor.entity_type AS parent_type,
  COALESCE((spaces.ids[cardinality(spaces.ids)])::uuid,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS root_space,
  (SELECT (f.value).string_value FROM entity_fact f WHERE f.entity_id=p.id AND f.fact_id='draft_filter') AS status,
  COALESCE((frame.value).string_value,'')::text AS board_framing,
  COALESCE(doc.doc_type::text,'')::text AS response_document_type
 FROM post p CROSS JOIN spaces
 CROSS JOIN LATERAL (SELECT parent_id,authoring_scope_id,created_by FROM entity WHERE id=p.id OFFSET 0) e
 CROSS JOIN LATERAL (SELECT entity_type FROM entity WHERE id=e.parent_id OFFSET 0) ancestor
 LEFT JOIN entity_fact frame ON frame.entity_id=p.id AND frame.fact_id='board_framing'
 LEFT JOIN LATERAL (
  SELECT d.doc_type FROM entity child JOIN document d ON d.id=child.id AND d.role='content'
  WHERE child.parent_id=p.id AND p.content_kind='document' AND ancestor.entity_type='post'
  LIMIT 1
 ) doc ON true
 WHERE p.id=sqlc.arg(id)::uuid
), answers AS MATERIALIZED (
 SELECT result.* FROM authz_evaluate(ARRAY(
   SELECT ROW(t.id,question)::authz_demand FROM target t
   CROSS JOIN unnest(COALESCE(sqlc.narg(privileges)::text[]::authz_privilege[],enum_range(NULL::authz_privilege))) q(question)),false) AS result(target,privilege,allowed,proofs)
)
SELECT p.id,p.parent_id,p.parent_type,p.root_space,p.space_id,p.created_by,p.stage_id,p.content_kind,p.settings,p.allowed_response_types,p.board_framing,p.response_document_type,p.response_policy,p.response_defaults,p.authoring_scope_id,
 COALESCE(p.status,'')::text AS status,CURRENT_TIMESTAMP::timestamptz AS occurred_at,
 COALESCE(a.privilege::text,'')::text AS privilege
FROM target p LEFT JOIN answers a ON a.target=p.id AND a.allowed;

-- name: PostStatusTransition :one
SELECT to_state,control,privilege FROM lifecycle_transition
WHERE kind='post' AND from_state=sqlc.arg(status)::text AND event=sqlc.arg(event)::text;

-- name: UpdatePostFields :exec
-- No response_read_mode; comments_enabled is the post's entity_fact row.
WITH comments AS (
 INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT e.id,e.entity_type,'comments_enabled',ROW('boolean',sqlc.narg(comments_enabled)::boolean,NULL,NULL)::authz_scalar
 FROM entity e WHERE e.id=sqlc.arg(id)::uuid AND sqlc.narg(comments_enabled)::boolean IS NOT NULL
 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value
 WHERE entity_fact.value IS DISTINCT FROM EXCLUDED.value
 RETURNING entity_id
)
UPDATE post SET response_defaults=COALESCE(sqlc.narg(response_defaults)::jsonb,response_defaults),
 settings=COALESCE(sqlc.narg(settings)::jsonb,settings),response_policy=COALESCE(sqlc.narg(response_policy)::jsonb,response_policy),
 updated_at=now() WHERE id=sqlc.arg(id)::uuid;

-- name: SetTemplatePostKinds :exec
UPDATE post SET content_kind=COALESCE(sqlc.narg(content_kind)::authz_entity_kind,content_kind),
 allowed_response_types=COALESCE(sqlc.narg(allowed_response_types)::text[],allowed_response_types),
 response_policy=COALESCE(sqlc.narg(response_policy)::jsonb,response_policy),
 updated_at=now() WHERE id=sqlc.arg(id)::uuid;

-- name: UpdatePostProfile :exec
UPDATE profile SET display_name=COALESCE(sqlc.narg(display_name)::text,display_name),tagline=COALESCE(sqlc.narg(tagline)::text,tagline),description=COALESCE(sqlc.narg(description)::text,description),
 location=COALESCE(sqlc.narg(location)::jsonb,location),updated_at=now() WHERE entity_id=sqlc.arg(id)::uuid;

-- name: ApplyPostStatus :execrows
-- The status is the post's draft_filter fact, written with the publication columns.
WITH status AS (
 INSERT INTO entity_fact(entity_id,entity_type,fact_id,machine,value)
 SELECT e.id,e.entity_type,'draft_filter','post',ROW('string',NULL,NULL,sqlc.arg(status)::text)::authz_scalar
 FROM entity e WHERE e.id=sqlc.arg(id)::uuid
 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value
 WHERE entity_fact.value IS DISTINCT FROM EXCLUDED.value
 RETURNING entity_id
)
UPDATE post SET
 published_at=CASE WHEN sqlc.arg(status)::text='published' THEN CURRENT_TIMESTAMP ELSE published_at END,
 published_by=CASE WHEN sqlc.arg(status)::text='published' THEN sqlc.arg(actor)::uuid ELSE published_by END,updated_at=now()
 WHERE id IN (SELECT entity_id FROM status);

-- name: SetPostPublisher :execrows
UPDATE post SET published_at=COALESCE(sqlc.narg(published_at)::timestamptz,published_at),
 published_by=COALESCE(sqlc.narg(publisher)::uuid,published_by),updated_at=now()
WHERE post.id=sqlc.arg(id)::uuid AND (sqlc.narg(publisher)::uuid IS NULL
 OR EXISTS(SELECT 1 FROM entity WHERE entity.id=sqlc.narg(publisher)::uuid AND entity.entity_type='user'));

-- name: SetEventSchedule :exec
UPDATE post SET starts_at=sqlc.narg(starts_at)::timestamptz,ends_at=sqlc.narg(ends_at)::timestamptz,
 starts_on=sqlc.narg(starts_on)::text::date,ends_on=sqlc.narg(ends_on)::text::date,timezone=sqlc.narg(timezone)::text,
 roll_up=COALESCE(sqlc.narg(roll_up)::boolean,roll_up),updated_at=now()
WHERE id=sqlc.arg(id)::uuid AND content_kind='event';

-- name: WritePostChildren :many
SELECT e.id,p.stage_id,p.sort_order FROM post p JOIN entity e ON e.id=p.id
WHERE e.parent_id=sqlc.arg(parent)::uuid AND p.content_kind<>'form_response';

-- name: SetPostOrder :exec
WITH changed AS (
 UPDATE post p SET sort_order=(x.position-1)::integer,updated_at=now()
 FROM unnest(sqlc.arg(ids)::uuid[]) WITH ORDINALITY x(id,position)
 WHERE p.id=x.id AND p.sort_order<>(x.position-1) RETURNING p.id
)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM changed);

-- name: MovePostParent :exec
UPDATE entity SET parent_id=sqlc.arg(parent)::uuid,updated_at=now()
WHERE id=sqlc.arg(id)::uuid AND parent_id<>sqlc.arg(parent)::uuid;

-- name: MovePostPlacement :exec
UPDATE post SET stage_id=sqlc.narg(stage)::uuid,
 sort_order=COALESCE((SELECT max(p.sort_order)+1 FROM post p JOIN entity e ON e.id=p.id
   WHERE e.parent_id=sqlc.arg(parent)::uuid AND p.stage_id IS NOT DISTINCT FROM sqlc.narg(stage)::uuid
     AND p.content_kind<>'form_response'),0),
 updated_at=now() WHERE id=sqlc.arg(id)::uuid;

-- name: PostTransferChecks :one
-- A transfer between spaces uses the declared post kind and every document type the subtree can introduce.
WITH eligibility AS MATERIALIZED (
 SELECT COALESCE((k.options->>'cross_space_transfer')::boolean,false) AS eligible,p.response_policy,p.allowed_response_types
 FROM post p CROSS JOIN LATERAL (SELECT options FROM post_kind WHERE kind=sqlc.arg(kind)::authz_entity_kind OFFSET 0) k
 WHERE p.id=sqlc.arg(post)::uuid
), subtree AS MATERIALIZED (
 SELECT array_agg(t.id) FILTER (WHERE t.entity_type='document') AS documents,
        array_agg(t.id) FILTER (WHERE t.entity_type='post' AND t.depth>0) AS posts
 FROM entity_subtree(sqlc.arg(post)::uuid) t(id,entity_type,depth)
 WHERE (SELECT eligible FROM eligibility)
), policy AS MATERIALIZED (
 SELECT COALESCE(response_policy->'ordinary',response_policy) AS options,allowed_response_types FROM eligibility WHERE eligible
 UNION ALL
 SELECT COALESCE(p.response_policy->'ordinary',p.response_policy),p.allowed_response_types
 FROM post p WHERE p.id=ANY((SELECT posts FROM subtree)::uuid[])
), kinds AS MATERIALIZED (
 SELECT d.doc_type::text AS kind FROM document d WHERE d.id=ANY((SELECT documents FROM subtree)::uuid[])
 UNION
 SELECT d.kind FROM policy p
 CROSS JOIN (VALUES ('whiteboard','excalidraw'),('memo','richtext')) d(token,kind)
 WHERE d.token=ANY(p.allowed_response_types)
 UNION
 SELECT jsonb_array_elements_text(options->'allowed_document_types') FROM policy
 WHERE 'collabora_document'=ANY(allowed_response_types)
), cfg AS MATERIALIZED (
 SELECT options FROM entity_type_config WHERE entity_type='document'
), engines AS MATERIALIZED (
 SELECT cfg.options#>>ARRAY['document_types',k.kind,'engine'] AS engine FROM kinds k CROSS JOIN cfg
 UNION
 SELECT 'wopi' WHERE EXISTS (
  SELECT FROM policy WHERE 'collabora_document'=ANY(allowed_response_types) AND NOT options ? 'allowed_document_types')
), requirements AS MATERIALIZED (
 SELECT array_remove(array_agg(DISTINCT cfg.options#>>ARRAY['introduction_entitlement_by_engine',e.engine]),NULL) AS names
 FROM engines e CROSS JOIN cfg
)
SELECT COALESCE(eligible::boolean,false)::boolean AS eligible,
 COALESCE(CASE WHEN requirements.names IS NULL OR cardinality(requirements.names)=0 THEN true ELSE NOT EXISTS (
  SELECT unnest(requirements.names)
  EXCEPT
  SELECT e.entitlement FROM space_entitlements(sqlc.arg(destination)::uuid) e(entitlement,quantity)
 ) END,false)::boolean AS entitled
FROM eligibility CROSS JOIN requirements;

-- name: RescopeMovedPostActivity :exec
-- Transfer the existing feed entries, keeping their event-time data.
WITH subjects AS MATERIALIZED (
 SELECT array_agg(t.id ORDER BY t.id) AS ids FROM entity_subtree(sqlc.arg(post)::uuid) t(id,entity_type,depth)
)
UPDATE activity SET scope_id=sqlc.arg(scope)::uuid,root_id=sqlc.arg(root)::uuid
WHERE subject_id=ANY((SELECT ids FROM subjects)::uuid[])
 AND subject_id BETWEEN (SELECT ids[1] FROM subjects) AND (SELECT ids[cardinality(ids)] FROM subjects)
 AND (scope_id IS DISTINCT FROM sqlc.arg(scope)::uuid OR root_id IS DISTINCT FROM sqlc.arg(root)::uuid);

-- name: PostRetirementTree :many
WITH RECURSIVE tree AS (
 SELECT root.id,root.entity_type,0 AS depth FROM unnest(sqlc.arg(roots)::uuid[]) input(id)
 CROSS JOIN LATERAL (SELECT e.id,e.entity_type FROM entity e WHERE e.id=input.id OFFSET 0) root
 UNION ALL
 SELECT child.id,child.entity_type,tree.depth+1 FROM tree
 CROSS JOIN LATERAL (
  SELECT e.id,e.entity_type FROM entity e
  WHERE e.parent_id BETWEEN tree.id AND tree.id AND e.id<>e.parent_id
  ORDER BY e.parent_id,e.id OFFSET 0
 ) child
)
SELECT id,entity_type,depth::integer AS depth FROM tree WHERE entity_type<>'tombstone';

-- name: PostRetirementFiles :many
SELECT id FROM file WHERE bucket_id=ANY(sqlc.arg(owners)::uuid[]);

-- name: ReleaseRetiredPostMedia :exec
UPDATE message SET media_file_id=NULL,media_locator_id=NULL
WHERE scope_id=ANY(sqlc.arg(ids)::uuid[]) AND media_locator_id IS NOT NULL;

-- name: DeleteRetiredPostLinks :exec
-- A room locator's file binding is immutable. Delete the locator before the file.
DELETE FROM link WHERE owner_entity_id=ANY(sqlc.arg(ids)::uuid[]);

-- name: ClearRetiredPostContent :exec
WITH facts AS (DELETE FROM entity_fact WHERE entity_id=ANY(sqlc.arg(ids)::uuid[])),
 attrs AS (DELETE FROM entity_attribute WHERE entity_id=ANY(sqlc.arg(ids)::uuid[])),
 permissions AS (DELETE FROM credential WHERE resource_id=ANY(sqlc.arg(ids)::uuid[])),
 refs AS (DELETE FROM entity_reference WHERE owner_entity_id=ANY(sqlc.arg(ids)::uuid[])),
 owned AS (DELETE FROM file WHERE owner_entity_id=ANY(sqlc.arg(ids)::uuid[]) RETURNING id),
 released AS MATERIALIZED (SELECT array_agg(id ORDER BY id) AS ids FROM owned),
 tokens AS (DELETE FROM access_tokens t USING released r -- on the released key interval, as DetachFileReferences
  WHERE t.file_id BETWEEN r.ids[1] AND r.ids[cardinality(r.ids)] AND t.file_id=ANY(r.ids)),
 images AS (DELETE FROM gallery_item WHERE owner_entity_id=ANY(sqlc.arg(ids)::uuid[])),
 labels AS (DELETE FROM label WHERE entity_id=ANY(sqlc.arg(ids)::uuid[])),
 profiles AS (DELETE FROM profile WHERE entity_id=ANY(sqlc.arg(ids)::uuid[])),
 activities AS (UPDATE activity SET visibility=false WHERE subject_id=ANY(sqlc.arg(ids)::uuid[]))
DELETE FROM storage_bucket WHERE entity_id=ANY(sqlc.arg(ids)::uuid[]);

-- name: ClearRetiredPostChoices :exec
WITH defaults AS (DELETE FROM template_default WHERE owner_entity_id=ANY(sqlc.arg(ids)::uuid[]))
DELETE FROM choice_set WHERE owner_entity_id=ANY(sqlc.arg(ids)::uuid[]);

-- name: TombstoneRetiredPosts :exec
UPDATE entity SET entity_type='tombstone',handle=NULL,updated_at=now()
WHERE id=ANY(sqlc.arg(ids)::uuid[]);

-- name: PostEditKinds :many
SELECT kind,options FROM post_kind;

-- name: PostContentLink :one
SELECT l.id,l.uri,l.file_id FROM link l JOIN attribute_type a ON a.id=l.role
WHERE l.owner_entity_id=sqlc.arg(owner)::uuid AND a.namespace='core.link_role' AND a.name=sqlc.arg(role)::text
AND 1=(SELECT count(*) FROM link matching WHERE matching.owner_entity_id=l.owner_entity_id AND matching.role=l.role);

-- name: ApplyPostContentLink :execrows
UPDATE link SET uri=COALESCE(sqlc.narg(uri)::text,uri),
 file_id=CASE WHEN sqlc.narg(uri)::text IS NULL THEN file_id ELSE sqlc.narg(file)::uuid END,
 title=CASE WHEN sqlc.arg(title_set)::boolean THEN sqlc.narg(title)::text ELSE title END
WHERE id=sqlc.arg(id)::uuid
 AND (sqlc.narg(uri)::text IS NULL OR file_id IS NOT DISTINCT FROM sqlc.narg(previous_file)::uuid);

-- name: ClearPostCarriers :many
WITH links AS (
 DELETE FROM link l USING attribute_type a WHERE l.owner_entity_id=sqlc.arg(id)::uuid AND a.id=l.role
 AND a.namespace='core.link_role' AND ((sqlc.arg(framing)::boolean OR sqlc.arg(cta)::boolean) AND a.name='cta'
 OR sqlc.arg(links)::boolean AND a.name='reference') RETURNING l.file_id
), galleries AS (DELETE FROM gallery_item WHERE (sqlc.arg(framing)::boolean OR sqlc.arg(gallery)::boolean)
 AND owner_entity_id=sqlc.arg(id)::uuid RETURNING file_id),
 polls AS (
 DELETE FROM choice_set cs USING attribute_type a WHERE cs.owner_entity_id=sqlc.arg(id)::uuid
 AND a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='poll_option'
 AND (sqlc.arg(framing)::boolean OR sqlc.arg(poll)::boolean)
), items AS (DELETE FROM entity_reference WHERE sqlc.arg(framing)::boolean AND owner_entity_id=sqlc.arg(id)::uuid AND role='item'),
 framing AS (UPDATE post SET content_kind=CASE WHEN content_kind='task_board' THEN content_kind ELSE 'text' END,settings='{}',
 starts_at=NULL,ends_at=NULL,starts_on=NULL,ends_on=NULL,timezone=NULL,roll_up=false,updated_at=now()
 WHERE sqlc.arg(framing)::boolean AND id=sqlc.arg(id)::uuid)
SELECT file_id::uuid FROM galleries UNION SELECT file_id::uuid FROM links WHERE file_id IS NOT NULL;

-- name: PostFramingDocuments :many
SELECT d.id FROM document d JOIN entity e ON e.id=d.id WHERE e.parent_id=sqlc.arg(owner)::uuid AND d.role='content';

-- name: RenamePostRoom :exec
WITH room_keys AS MATERIALIZED (
 SELECT ARRAY(
  SELECT r.id FROM entity e
  CROSS JOIN LATERAL (SELECT r.id FROM room r WHERE r.id=e.id AND r.kind='comments' OFFSET 0) r
  WHERE e.parent_id=sqlc.arg(owner)::uuid AND e.entity_type='room'
 ) AS ids
)
UPDATE profile p SET display_name=sqlc.arg(name)::text,updated_at=now()
FROM room_keys k WHERE cardinality(k.ids)>0 AND p.entity_id=ANY(k.ids);

-- name: RemoveRetiredPostDetails :exec
WITH rooms AS (DELETE FROM room WHERE id=ANY(sqlc.arg(ids)::uuid[])),
 posts AS (DELETE FROM post WHERE id=ANY(sqlc.arg(ids)::uuid[])),
 spaces AS (DELETE FROM space WHERE id=ANY(sqlc.arg(ids)::uuid[])),
 templates AS (DELETE FROM template WHERE id=ANY(sqlc.arg(ids)::uuid[])),
 packs AS (DELETE FROM innovation_pack WHERE id=ANY(sqlc.arg(ids)::uuid[]))
DELETE FROM innovation_hub WHERE id=ANY(sqlc.arg(ids)::uuid[]);
