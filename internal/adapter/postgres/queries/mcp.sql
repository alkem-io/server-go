-- name: ReadMCPChoice :one
-- Select the requested capabilities of the effective actor only for an assistant requester.
SELECT COALESCE(a.kind::text,'')::text AS requester_kind,ARRAY(
 SELECT c.value FROM label l JOIN choice c ON c.id=l.value_id
 JOIN choice_set s ON s.id=c.choice_set_id
 JOIN attribute_type t ON t.id=s.attribute_type_id
 WHERE a.kind::public.authz_entity_kind='assistant' AND l.entity_id=pair.effective AND l.actor_id IS NULL
 AND c.value=ANY(sqlc.arg(tools)::text[]) AND t.namespace='core' AND t.name='assistant_capabilities' AND s.owner_entity_id IS NULL
)::text[] AS selected
FROM (SELECT bound_requester() AS requester,bound_actor() AS effective) pair
LEFT JOIN agent a ON a.id=pair.requester;

-- name: ReadMCPBoardMetadata :one
-- The caller has already checked the document face's READ. Return only the stored metadata.
SELECT e.created_by,a.value AS preview_settings
FROM document d JOIN entity e ON e.id=d.id
LEFT JOIN attribute_type t ON t.namespace='core' AND t.name='preview_settings' AND t.kind='setting'
LEFT JOIN entity_attribute a ON a.entity_id=d.id AND a.attribute_type_id=t.id
WHERE d.id=sqlc.arg(id)::uuid AND d.doc_type='excalidraw';

-- name: WhiteboardImportAssets :many
-- The board's UPDATE_CONTENT has been checked. Admit the entire source batch before preparing files.
SELECT b.entity_id AS bucket,b.max_file_size,b.allowed_mime,
 COALESCE(f.id,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS file_id,COALESCE(f.mime,'')::text AS mime,
 COALESCE(f.size,0)::bigint AS size,COALESCE(f.bucket_id=b.entity_id AND f.owner_entity_id=d.id,false)::boolean AS already_owned
FROM document d JOIN storage_bucket b ON b.entity_id=entity_bucket(d.id)
LEFT JOIN (
 SELECT source.id,source.mime,source.size,source.bucket_id,source.owner_entity_id FROM file source
 JOIN public.file_read_set(bound_actor(),sqlc.arg(sources)::uuid[]) AS v(id,can_read) ON v.id=source.id AND v.can_read
) f ON true
WHERE d.id=sqlc.arg(board)::uuid AND d.doc_type='excalidraw';

-- name: ListMCPWhiteboardCandidates :many
-- Resolve the ordering keys from the same eligible source. The nil-ID row marks an invalid anchor.
WITH anchor AS MATERIALIZED (
 SELECT e.id,e.updated_at,p.display_name
 FROM entity e JOIN document d ON d.id=e.id
 LEFT JOIN profile p ON p.entity_id=e.id AND sqlc.arg(sort_by)::text='name'
 WHERE e.id=sqlc.narg(after_id)::uuid AND d.doc_type='excalidraw'
  AND (NOT sqlc.arg(own_only)::boolean OR e.created_by=bound_actor())
), recent AS (
 SELECT e.id,e.created_by,e.created_at,e.updated_at,NULL::text AS display_name
 FROM entity e CROSS JOIN LATERAL (
  SELECT FROM document d WHERE d.id=e.id AND d.doc_type='excalidraw' OFFSET 0
 ) board
 WHERE NOT sqlc.arg(own_only)::boolean AND sqlc.arg(sort_by)::text='recent' AND e.entity_type='document'
  AND e.updated_at<=COALESCE((SELECT a.updated_at FROM anchor a),'infinity')
  AND (sqlc.narg(after_id)::uuid IS NULL OR e.updated_at<(SELECT a.updated_at FROM anchor a)
   OR (e.updated_at=(SELECT a.updated_at FROM anchor a) AND e.id>sqlc.narg(after_id)::uuid))
 ORDER BY e.updated_at DESC,e.id LIMIT sqlc.arg(sample)::integer
), oldest AS (
 SELECT e.id,e.created_by,e.created_at,e.updated_at,NULL::text AS display_name
 FROM entity e CROSS JOIN LATERAL (
  SELECT FROM document d WHERE d.id=e.id AND d.doc_type='excalidraw' OFFSET 0
 ) board
 WHERE NOT sqlc.arg(own_only)::boolean AND sqlc.arg(sort_by)::text='oldest' AND e.entity_type='document'
  AND e.updated_at>=COALESCE((SELECT a.updated_at FROM anchor a),'-infinity')
  AND (sqlc.narg(after_id)::uuid IS NULL OR (e.updated_at,e.id)>(SELECT a.updated_at,a.id FROM anchor a))
 ORDER BY e.updated_at,e.id LIMIT sqlc.arg(sample)::integer
), named AS MATERIALIZED (
 SELECT e.id,e.created_by,e.created_at,e.updated_at,p.display_name
 FROM profile p CROSS JOIN LATERAL (
  SELECT e.id,e.created_by,e.created_at,e.updated_at FROM entity e JOIN document d ON d.id=e.id
  WHERE e.id=p.entity_id AND d.doc_type='excalidraw' OFFSET 0
 ) e
 WHERE NOT sqlc.arg(own_only)::boolean AND sqlc.arg(sort_by)::text='name'
  AND (sqlc.narg(after_id)::uuid IS NULL OR (SELECT a.display_name IS NOT NULL FROM anchor a))
  AND p.display_name>=COALESCE((SELECT a.display_name FROM anchor a),'')
  AND (sqlc.narg(after_id)::uuid IS NULL OR (p.display_name,p.entity_id)>(SELECT a.display_name,a.id FROM anchor a))
 ORDER BY p.display_name,p.entity_id LIMIT sqlc.arg(sample)::integer
), nameless AS (
 -- A missing profile sorts after all names. Only read this tail if names did not fill the window.
 SELECT e.id,e.created_by,e.created_at,e.updated_at,NULL::text AS display_name
 FROM document d CROSS JOIN LATERAL (
  SELECT e.id,e.created_by,e.created_at,e.updated_at FROM entity e
  WHERE e.id=d.id
   AND NOT EXISTS(SELECT FROM profile p WHERE p.entity_id=e.id) OFFSET 0
 ) e
 WHERE NOT sqlc.arg(own_only)::boolean AND sqlc.arg(sort_by)::text='name' AND d.doc_type='excalidraw'
  AND (sqlc.narg(after_id)::uuid IS NULL OR EXISTS(
   SELECT FROM anchor a WHERE a.display_name IS NOT NULL OR d.id>a.id))
 ORDER BY d.id LIMIT GREATEST(sqlc.arg(sample)::integer-(SELECT count(*) FROM named),0)
), own AS (
 -- When a creator is named, start at their key and order only that creator's boards.
 SELECT e.id,e.created_by,e.created_at,e.updated_at,p.display_name
 FROM entity e CROSS JOIN LATERAL (
  SELECT FROM document d WHERE d.id=e.id AND d.doc_type='excalidraw' OFFSET 0
 ) board
 LEFT JOIN profile p ON p.entity_id=e.id AND sqlc.arg(sort_by)::text='name'
 WHERE sqlc.arg(own_only)::boolean AND e.created_by=bound_actor() AND e.entity_type='document'
  AND (sqlc.narg(after_id)::uuid IS NULL OR EXISTS(
   SELECT FROM anchor a WHERE CASE sqlc.arg(sort_by)::text
    WHEN 'name' THEN CASE WHEN a.display_name IS NULL THEN p.display_name IS NULL AND e.id>a.id
      ELSE p.display_name IS NULL OR (p.display_name,e.id)>(a.display_name,a.id) END
    WHEN 'oldest' THEN (e.updated_at,e.id)>(a.updated_at,a.id)
    ELSE e.updated_at<a.updated_at OR (e.updated_at=a.updated_at AND e.id>a.id) END))
 ORDER BY CASE WHEN sqlc.arg(sort_by)::text='name' THEN p.display_name END NULLS LAST,
  CASE WHEN sqlc.arg(sort_by)::text='oldest' THEN e.updated_at END,
  CASE WHEN sqlc.arg(sort_by)::text='recent' THEN e.updated_at END DESC,e.id
 LIMIT sqlc.arg(sample)::integer
), ordered AS MATERIALIZED (
 SELECT c.*,row_number() OVER (ORDER BY CASE WHEN sqlc.arg(sort_by)::text='name' THEN c.display_name END NULLS LAST,
  CASE WHEN sqlc.arg(sort_by)::text='oldest' THEN c.updated_at END,
  CASE WHEN sqlc.arg(sort_by)::text='recent' THEN c.updated_at END DESC,c.id) AS pos FROM (
 SELECT * FROM recent UNION ALL SELECT * FROM oldest UNION ALL SELECT * FROM named UNION ALL SELECT * FROM nameless UNION ALL SELECT * FROM own
 UNION ALL SELECT '00000000-0000-0000-0000-000000000000'::uuid,'00000000-0000-0000-0000-000000000000'::uuid,
  'epoch'::timestamptz,'epoch'::timestamptz,NULL::text
 WHERE sqlc.narg(after_id)::uuid IS NOT NULL AND NOT EXISTS(SELECT FROM anchor)
 ) c
), demand AS MATERIALIZED (
 SELECT array_agg(ROW(id,'READ')::public.authz_demand) AS asks FROM ordered
 WHERE id<>'00000000-0000-0000-0000-000000000000'::uuid
 -- Explicit IDs enter the shared page through its declared face carrier.
 AND EXISTS(SELECT FROM entity_type_config WHERE entity_type='document' AND read_meta_fields IS NOT NULL)
 HAVING count(*)>0
), readable AS MATERIALIZED (
 SELECT v.target FROM demand d CROSS JOIN LATERAL public.authz_evaluate(d.asks,false) v(target,privilege,allowed,proofs)
 WHERE v.allowed
)
SELECT c.id,c.created_by,c.created_at,c.updated_at,(r.target IS NOT NULL)::boolean AS readable
FROM ordered c LEFT JOIN readable r ON r.target=c.id ORDER BY c.pos;

-- name: ListMCPContributionCandidates :many
-- Select from one bounded scope before classifying and ordering responses.
WITH scoped AS (
 SELECT e.id,e.parent_id,e.created_by,e.created_at,e.updated_at,p.content_kind
 FROM entity e JOIN post p ON p.id=e.id
 JOIN entity parent ON parent.id=e.parent_id AND parent.entity_type='post'
 WHERE e.entity_type='post' AND e.parent_id=sqlc.narg(callout_id)::uuid
 UNION ALL
 SELECT e.id,e.parent_id,e.created_by,e.created_at,e.updated_at,p.content_kind
 FROM entity parent CROSS JOIN LATERAL (
  SELECT child.id,child.parent_id,child.created_by,child.created_at,child.updated_at
  FROM entity child WHERE child.parent_id=parent.id AND child.entity_type='post' OFFSET 0
 ) e JOIN post p ON p.id=e.id
 WHERE sqlc.narg(callout_id)::uuid IS NULL AND parent.entity_type='post' AND parent.parent_id=sqlc.narg(space_id)::uuid
 UNION ALL
 SELECT e.id,e.parent_id,e.created_by,e.created_at,e.updated_at,p.content_kind
 FROM entity e CROSS JOIN LATERAL (SELECT p.content_kind FROM post p WHERE p.id=e.id OFFSET 0) p
 JOIN entity parent ON parent.id=e.parent_id AND parent.entity_type='post'
 WHERE sqlc.narg(callout_id)::uuid IS NULL AND sqlc.narg(space_id)::uuid IS NULL
  AND e.entity_type='post' AND e.created_by=bound_actor()
), span AS MATERIALIZED (
 SELECT e.id,e.parent_id,e.created_by,e.created_at,e.updated_at,k.kind
 FROM scoped e CROSS JOIN LATERAL (
  SELECT COALESCE(CASE WHEN e.content_kind=sqlc.arg(document_kind)::authz_entity_kind THEN
   (SELECT d.doc_type FROM entity child JOIN document d ON d.id=child.id
    WHERE child.parent_id=e.id AND child.entity_type='document' AND d.role='content') END,e.content_kind)::text AS kind
 ) k
 WHERE k.kind=ANY(sqlc.arg(kinds)::text[])
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (e.updated_at,e.id)<(sqlc.narg(after_at)::timestamptz,sqlc.narg(after_id)::uuid))
 ORDER BY e.updated_at DESC,e.id DESC
 LIMIT sqlc.arg(sample)::integer
), demand AS MATERIALIZED (
 -- READ on every row of the span. Explicit IDs enter the shared page through the declared face carrier, as the face read
 -- the page is hydrated with.
 SELECT array_agg(ROW(d.id,'READ')::public.authz_demand) AS asks FROM span d
 WHERE EXISTS(SELECT FROM entity_type_config WHERE entity_type='post' AND read_meta_fields IS NOT NULL)
 HAVING count(*)>0
), readable AS MATERIALIZED (
 SELECT v.target FROM demand d CROSS JOIN LATERAL public.authz_evaluate(d.asks,false) v(target,privilege,allowed,proofs)
 WHERE v.allowed
)
SELECT s.id,s.parent_id AS callout_id,s.created_by,s.created_at,s.updated_at,s.kind,
 EXISTS(SELECT 1 FROM entity child JOIN room r ON r.id=child.id WHERE child.parent_id=s.id AND r.kind='comments') AS has_comments,
 (r.target IS NOT NULL)::boolean AS readable
FROM span s LEFT JOIN readable r ON r.target=s.id
ORDER BY s.updated_at DESC,s.id DESC;

-- name: ListMCPCommunityScopes :many
-- The caller's communities and their readable activity scopes in one read (#54). The communities are the live space
-- credentials, including space admins and leads without a member credential; a continuation names those it still pages.
-- Each community and its subspaces are walked through space nodes only (the self-parented platform stops a walk), and
-- every subspace, a community that is another's subspace included, takes its READ verdict in one distinct batch. A
-- community's own scope rides on its own READ, which the page statement decides.
WITH RECURSIVE roots AS MATERIALIZED (
 SELECT DISTINCT ON (c.resource_id) c.resource_id AS id,c.role::text AS role
 FROM credential c
 WHERE c.actor_id=bound_actor() AND c.resource_type=sqlc.arg(space_type)::authz_entity_type
  AND (c.expires_at IS NULL OR c.expires_at>now())
  AND (sqlc.narg(communities)::uuid[] IS NULL OR c.resource_id=ANY(sqlc.narg(communities)::uuid[]))
 ORDER BY c.resource_id,c.created_at,c.id
), scopes AS MATERIALIZED (
 SELECT r.id AS root_id,e.id FROM roots r JOIN entity e ON e.id=r.id AND e.entity_type=sqlc.arg(space_type)::authz_entity_type
 UNION ALL
 SELECT s.root_id,c.id FROM scopes s CROSS JOIN LATERAL (
  SELECT id FROM entity WHERE entity_type=sqlc.arg(space_type)::authz_entity_type AND parent_id=s.id AND id<>parent_id OFFSET 0) c
), readable AS MATERIALIZED (
 SELECT v.target FROM public.authz_evaluate(ARRAY(
  SELECT DISTINCT ROW(s.id,sqlc.arg(read_privilege)::authz_privilege)::public.authz_demand FROM scopes s WHERE s.id<>s.root_id
 ),false) v(target,privilege,allowed,proofs) WHERE v.allowed
)
SELECT r.id::uuid AS root_id,r.role,s.id::uuid AS scope_id FROM roots r JOIN scopes s ON s.root_id=r.id
LEFT JOIN readable v ON v.target=s.id -- one verdict per distinct subspace
WHERE s.id=r.id OR v.target IS NOT NULL
ORDER BY r.id,s.id;

-- name: ListMCPCommunityActivity :many
-- The admitted scope pairs apply to every community's equally sized window. Each pair is read once: its scope's newest
-- per_root rows below its root's cursor, from the scope index, then ranked within the root, so a busy scope costs the
-- page, not its window, and no root reads another's pairs. READ is decided on the subjects of the windows' rows.
WITH roots AS (
 SELECT id,(sqlc.arg(after_at)::timestamptz[])[ord] AS after_at,(sqlc.arg(after_row)::bigint[])[ord] AS after_row
 FROM unnest(sqlc.arg(roots)::uuid[]) WITH ORDINALITY r(id,ord)
), scopes AS (
 SELECT s.root_id,(sqlc.arg(scope_ids)::uuid[])[s.ord] AS id
 FROM unnest(sqlc.arg(scope_roots)::uuid[]) WITH ORDINALITY s(root_id,ord)
), newest AS (
 SELECT r.id AS root_id,a.row_id,a.id,a.type,a.actor_id,a.subject_id,a.created_at,a.payload,
  row_number() OVER (PARTITION BY r.id ORDER BY a.created_at DESC,a.row_id DESC) AS position
 FROM scopes s JOIN roots r ON r.id=s.root_id
 CROSS JOIN LATERAL (
  SELECT a.row_id,a.id,a.type,a.actor_id,a.subject_id,a.created_at,a.payload FROM activity a
  WHERE a.scope_id=s.id AND a.visibility AND a.created_at>=sqlc.arg(since)::timestamptz
   AND (sqlc.narg(types)::text[] IS NULL OR a.type=ANY(sqlc.narg(types)::text[]))
   AND (r.after_at IS NULL OR (a.created_at,a.row_id)<(r.after_at,r.after_row))
  ORDER BY a.created_at DESC,a.row_id DESC LIMIT sqlc.arg(per_root)::integer
 ) a
), page AS MATERIALIZED (
 SELECT * FROM newest WHERE position<=sqlc.arg(per_root)::integer
), readable AS MATERIALIZED (
 SELECT v.target FROM public.authz_evaluate(ARRAY(
  SELECT DISTINCT ROW(p.subject_id,'READ')::public.authz_demand FROM page p
 ),false) v(target,privilege,allowed,proofs) WHERE v.allowed
), excerpts AS MATERIALIZED (
 -- the readable page rows' excerpt messages by their keys, only when excerpts are asked
 SELECT DISTINCT m.id,m.scope_id FROM page a JOIN readable v ON v.target=a.subject_id
 CROSS JOIN LATERAL (SELECT m.id,m.scope_id FROM message m
  WHERE sqlc.arg(with_excerpts)::bool AND m.id=(a.payload->>'message_id')::uuid OFFSET 0) m
)
SELECT a.root_id::uuid AS root_id,a.row_id,a.id,a.type,a.actor_id,a.subject_id,a.created_at,
       m.scope_id AS message_room_id,m.id AS message_id,(v.target IS NOT NULL)::boolean AS readable
FROM page a LEFT JOIN readable v ON v.target=a.subject_id
LEFT JOIN excerpts m ON v.target IS NOT NULL AND m.id=(a.payload->>'message_id')::uuid
ORDER BY a.root_id,a.created_at DESC,a.row_id DESC;

-- name: ListMCPTemplateCandidates :many
-- The listed packs after the last pack read, newest first, each with its templates of the kinds (a pack without one is a
-- row of its own): the first span rows, then the rest of their last pack, since the list counts each shown pack's
-- templates. Listed packs are seen even when outside public discovery. READ is decided on the packs and their templates.
WITH bounds AS MATERIALIZED (
 SELECT (SELECT e.created_at FROM entity e WHERE e.id=sqlc.narg(after_pack)::uuid) AS after_at,
  (SELECT e.created_at FROM entity e WHERE e.id=sqlc.narg(pack_id)::uuid) AS pack_at
), packs AS (
 -- a named pack is the range of its own creation time, so both reads walk the pack order index; a pack is checked as
 -- listed as it is read, before its templates
 SELECT pe.id,pe.created_at FROM entity pe
 WHERE pe.entity_type='innovation_pack' AND (SELECT p.listed FROM innovation_pack p WHERE p.id=pe.id)
  AND pe.created_at<=COALESCE((SELECT b.after_at FROM bounds b),(SELECT b.pack_at FROM bounds b),'infinity')
  AND pe.created_at>=CASE WHEN sqlc.narg(pack_id)::uuid IS NULL THEN '-infinity' ELSE (SELECT b.pack_at FROM bounds b) END
  AND (sqlc.narg(pack_id)::uuid IS NULL OR pe.id=sqlc.narg(pack_id)::uuid)
  AND (sqlc.narg(after_pack)::uuid IS NULL OR pe.created_at<(SELECT b.after_at FROM bounds b) OR pe.id>sqlc.narg(after_pack)::uuid)
), templates AS NOT MATERIALIZED (
 SELECT e.parent_id,t.id,t.kind,e.created_at
 FROM entity e JOIN template t ON t.id=e.id
 WHERE e.entity_type='template' AND t.kind=ANY(sqlc.arg(kinds)::text[]::authz_entity_kind[])
  AND (t.kind<>sqlc.arg(document_kind)::authz_entity_kind OR EXISTS(
   -- OFFSET 0 keeps the probe keyed by the template, never a hash of every board in the database
   SELECT FROM entity child JOIN document d ON d.id=child.id WHERE child.parent_id=t.id AND d.doc_type=sqlc.arg(board_type)::authz_entity_kind OFFSET 0
  ))
), head AS MATERIALIZED (
 SELECT p.id AS pack_id,p.created_at AS pack_at,c.id,c.kind,c.created_at
 FROM packs p LEFT JOIN LATERAL (SELECT c.id,c.kind,c.created_at FROM templates c WHERE c.parent_id=p.id) c ON true
 ORDER BY p.created_at DESC,p.id,c.created_at DESC,c.id LIMIT sqlc.arg(span)::integer
), whole AS MATERIALIZED (
 SELECT * FROM head
 UNION ALL
 SELECT l.pack_id,l.pack_at,c.id,c.kind,c.created_at
 FROM (SELECT * FROM head ORDER BY pack_at,pack_id DESC,created_at,id DESC LIMIT 1) l
 JOIN templates c ON c.parent_id=l.pack_id AND (c.created_at<l.created_at OR c.created_at=l.created_at AND c.id>l.id)
), readable AS MATERIALIZED (
 -- Explicit IDs enter the shared page through their declared face carriers.
 SELECT v.target FROM public.authz_evaluate(ARRAY(
  SELECT DISTINCT ROW(w.pack_id,'READ')::public.authz_demand FROM whole w
  WHERE EXISTS(SELECT FROM entity_type_config WHERE entity_type='innovation_pack' AND read_meta_fields IS NOT NULL)
 )||ARRAY(
  SELECT ROW(w.id,'READ')::public.authz_demand FROM whole w
  WHERE w.id IS NOT NULL AND EXISTS(SELECT FROM entity_type_config WHERE entity_type='template' AND read_meta_fields IS NOT NULL)
 ),false) v(target,privilege,allowed,proofs) WHERE v.allowed
)
SELECT w.pack_id::uuid AS pack_id,COALESCE(w.id,w.pack_id)::uuid AS node_id,COALESCE(w.kind::text,'')::text AS kind,
       (rp.target IS NOT NULL)::boolean AS pack_readable,(rt.target IS NOT NULL)::boolean AS readable
FROM whole w
LEFT JOIN readable rp ON rp.target=w.pack_id
LEFT JOIN readable rt ON rt.target=w.id
ORDER BY w.pack_at DESC,w.pack_id,w.created_at DESC,w.id;

-- name: ReadMCPTemplateSection :one
-- Called for a READ-admitted template whose declared body is a section.
SELECT a.value
FROM template t JOIN template_kind k ON k.kind=t.kind
JOIN attribute_type d ON d.namespace||'.'||d.name=k.section_name
JOIN entity_attribute a ON a.entity_id=t.id AND a.attribute_type_id=d.id
WHERE t.id=sqlc.arg(id)::uuid;
