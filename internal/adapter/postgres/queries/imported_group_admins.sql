-- name: ImportedGroupsWithoutAdmins :many
WITH unmanaged AS MATERIALIZED (
  SELECT r.id AS room_id,roster.human_members
  FROM entity root JOIN entity e ON e.parent_id=root.id AND e.entity_type='room'
  JOIN room r ON r.id=e.id AND r.kind='group'
  CROSS JOIN LATERAL (
    SELECT coalesce(bool_or(c.role::text='admin'),false) AS has_admin,
      coalesce(bool_or(c.issued_by=(SELECT entity_id FROM entity_marker WHERE name='legacy-unrecorded-issuer')),false) AS imported,
      coalesce(array_agg(c.actor_id) FILTER(WHERE c.role::text='member' AND c.actor_type='user'),'{}')::uuid[] AS human_members
    FROM credential c WHERE c.resource_id=r.id AND (c.expires_at IS NULL OR c.expires_at>now())
  ) roster
  WHERE root.parent_id=platform_id() AND root.entity_type='messaging' AND NOT roster.has_admin
    AND (roster.imported OR e.created_by=(SELECT entity_id FROM entity_marker WHERE name='legacy-unrecorded-creator'))
)
SELECT r.room_id,r.human_members::uuid[] AS human_members,
  earliest.first_count,
  coalesce(earliest.author_id,'00000000-0000-0000-0000-000000000000')::uuid AS first_author,
  coalesce(actor.entity_type='user',false)::boolean AS human_author
FROM unmanaged r
CROSS JOIN LATERAL (
  -- An earliest message with no resolved author counts as an author of its own, so it never reads as an empty group.
  SELECT count(DISTINCT coalesce(first.sender_id,'00000000-0000-0000-0000-000000000000'::uuid)) AS first_count,
    (array_agg(first.sender_id))[1] AS author_id
  FROM (
    SELECT m.sender_id FROM message m
    WHERE m.scope_id=r.room_id AND m.state_key IS NULL AND m.owner_actor_id IS NULL
      AND m.kind_id=ANY(ARRAY(SELECT t.id FROM attribute_type t WHERE t.namespace='native' AND t.kind='message' AND t.name IN ('text','media')))
    ORDER BY m.created_at FETCH FIRST 1 ROW WITH TIES
  ) first
) earliest
LEFT JOIN entity actor ON actor.id=earliest.author_id;
