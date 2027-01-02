-- name: ReportingObservation :many
-- Freeze report operands in the producer's transaction. The shared spine reads each ancestor's fields once.
WITH RECURSIVE spine AS (
    SELECT e.id, e.parent_id, e.entity_type, e.handle
    FROM entity e WHERE e.id=ANY(sqlc.arg(subjects)::uuid[])
    UNION
    SELECT p.id, p.parent_id, p.entity_type, p.handle
    FROM spine s JOIN LATERAL (
        SELECT e.id, e.parent_id, e.entity_type, e.handle FROM entity e WHERE e.id=s.parent_id OFFSET 0
    ) p ON s.id<>s.parent_id
), links AS MATERIALIZED (
    SELECT DISTINCT ON (l.owner_entity_id) l.owner_entity_id, l.id, l.title
    FROM link l WHERE l.owner_entity_id=ANY(sqlc.arg(link_posts)::uuid[])
      AND l.role=(SELECT t.id FROM attribute_type t WHERE t.namespace='core.link_role' AND t.name='item')
    ORDER BY l.owner_entity_id, l.sort_order, l.id
), documents AS MATERIALIZED (
    SELECT DISTINCT ON (e.parent_id) e.parent_id, e.id, e.handle, d.doc_type
    FROM entity e JOIN document d ON d.id=e.id AND d.role='content'
    WHERE e.parent_id=ANY(sqlc.arg(document_posts)::uuid[]) AND e.entity_type='document'
    ORDER BY e.parent_id, e.id
), polls AS MATERIALIZED (
    SELECT cs.owner_entity_id, cs.settings->>'question' AS question
    FROM choice_set cs WHERE COALESCE(cs.owner_entity_id,'00000000-0000-0000-0000-000000000000'::uuid)=ANY(ARRAY(SELECT s.id FROM spine s WHERE s.entity_type='post'))
      AND cs.name='default' AND cs.attribute_type_id=(SELECT t.id FROM attribute_type t WHERE t.namespace='core' AND t.name='poll_option')
), posts AS MATERIALIZED (
    SELECT p.id, p.content_kind, p.response_defaults->>'title' AS form_title FROM post p
    WHERE p.id=ANY(ARRAY(SELECT s.id FROM spine s WHERE s.entity_type='post'))
), publication AS MATERIALIZED (
    SELECT f.entity_id, f.state FROM entity_fact f WHERE f.fact_id='draft_filter'
      AND f.entity_id=ANY(ARRAY(SELECT s.id FROM posts s))
), document_types AS MATERIALIZED (
    SELECT d.id,d.doc_type FROM document d
    WHERE d.id=ANY(ARRAY(SELECT s.id FROM spine s WHERE s.entity_type='document'))
), room_kinds AS MATERIALIZED (
    SELECT r.id,r.kind FROM room r
    WHERE r.id=ANY(ARRAY(SELECT s.id FROM spine s WHERE s.entity_type='room'))
), users AS MATERIALIZED (
    SELECT u.id,u.email ILIKE '%@alkem.io' AS alkemio FROM "user" u WHERE u.id=ANY(sqlc.arg(actors)::uuid[])
), guests AS MATERIALIZED (
    SELECT g.id,g.display_name FROM guest g WHERE g.id=ANY(sqlc.arg(actors)::uuid[])
), labels AS MATERIALIZED (
    SELECT pr.entity_id, pr.display_name FROM spine s
    CROSS JOIN LATERAL (SELECT p.entity_id, p.display_name FROM profile p WHERE p.entity_id=s.id OFFSET 0) pr
    WHERE s.entity_type IN ('space','post','document')
)
SELECT 'node'::text AS section, s.id, s.parent_id, s.entity_type::text AS entity_type,
       COALESCE(s.handle,'') AS handle, COALESCE(pr.display_name,'') AS name,
       COALESCE(p.content_kind::text,'')::text AS post_kind, COALESCE(f.state,'') AS state,
       COALESCE(d.doc_type::text,'')::text AS document_type, COALESCE(r.kind::text,'')::text AS room_kind,
       COALESCE(pol.question,'')::text AS poll_question, COALESCE(p.form_title,'')::text AS form_title,
       false AS alkemio
FROM spine s
LEFT JOIN labels pr ON pr.entity_id=s.id
LEFT JOIN posts p ON p.id=s.id
LEFT JOIN publication f ON f.entity_id=s.id
LEFT JOIN document_types d ON d.id=s.id
LEFT JOIN room_kinds r ON r.id=s.id
LEFT JOIN polls pol ON pol.owner_entity_id=s.id
UNION ALL
SELECT 'actor', e.id, e.parent_id, e.entity_type::text, '', COALESCE(g.display_name,''), '', '', '', '', '', '',
       COALESCE(u.alkemio,false)
FROM entity e LEFT JOIN users u ON u.id=e.id LEFT JOIN guests g ON g.id=e.id
WHERE e.id=ANY(sqlc.arg(actors)::uuid[])
UNION ALL
SELECT 'document', d.id, d.parent_id, '', COALESCE(d.handle,''), '', '', '', d.doc_type::text, '', '', '', false
FROM documents d
UNION ALL
SELECT 'link', l.id, l.owner_entity_id, '', '', COALESCE(l.title,''), '', '', '', '', '', '', false
FROM links l;
