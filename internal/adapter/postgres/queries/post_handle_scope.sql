-- name: ForumPostHandles :one
-- Forum-wide discussion handles (for now) and the duplicate-title refusal on create:
-- every handle the forum's posts use (posts whose parent's parent is this parent's parent),
-- the title's actual candidates (one more than those posts, so one is free), and whether one of them already has this
-- exact title. Go compares.
WITH forum AS (
 SELECT e.id,e.handle::text AS handle FROM entity c JOIN entity e ON e.parent_id=c.id AND e.entity_type='post'
 WHERE c.parent_id=(SELECT p.parent_id FROM entity p WHERE p.id=sqlc.arg(parent)::uuid)
)
SELECT ARRAY(SELECT f.handle FROM forum f WHERE f.handle IS NOT NULL)::text[] AS taken,
 ARRAY(SELECT handle_candidate(sqlc.arg(title)::text,n) FROM generate_series(0,(SELECT count(*) FROM forum)::integer) n)::text[] AS candidates,
 EXISTS(SELECT FROM forum f JOIN profile pr ON pr.entity_id=f.id WHERE pr.display_name=sqlc.arg(title)::text)::boolean AS title_taken;
