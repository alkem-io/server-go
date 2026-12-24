-- name: ReadActivityPage :many
-- Authorize the scoped spaces in one evaluation before filtering the feed and cutting its keyset page.
-- with_total reads the filtered rows once, cuts the page from them and counts them in the same READ batch;
-- without it the page reads only the newest time windows it needs. The one total row drives the result, so an
-- empty page still answers.
WITH RECURSIVE roots AS (
 -- A direct space feed can use the space's READ gate. A role-filtered dashboard always starts from live credentials.
 SELECT s.id FROM space s WHERE s.id=sqlc.narg(space)::uuid AND sqlc.narg(roles)::text[] IS NULL
 UNION
 SELECT c.resource_id FROM credential c
 WHERE c.actor_id=bound_actor() AND c.resource_type='space'
   AND (sqlc.narg(space)::uuid IS NULL OR sqlc.narg(roles)::text[] IS NOT NULL)
   AND (sqlc.narg(space)::uuid IS NULL OR c.resource_id=sqlc.narg(space)::uuid)
   AND (c.expires_at IS NULL OR c.expires_at>now())
   AND c.role::text=ANY(COALESCE(sqlc.narg(roles)::text[],ARRAY['member','lead','admin']))
), scopes AS (
 -- The roots and their subspaces, walked down through space nodes only, never through the self-parented
 -- platform. Activity is written only for live space content (no template or knowledge-base activity),
 -- so no other descendant is a scope.
 SELECT r.id FROM roots r
 UNION
 SELECT e.id FROM scopes s
 CROSS JOIN LATERAL (SELECT id FROM entity WHERE entity_type='space' AND parent_id=s.id AND id<>parent_id OFFSET 0) e
), scope_keys AS (
 -- One array of the scope keys, so each activity partition's covering index is read in one pass; cap is the
 -- most keys a window may give before each scope gives only its newest rows
 SELECT k.ids,sqlc.arg(page_limit)::integer*cardinality(k.ids) AS cap FROM (SELECT ARRAY(SELECT id FROM scopes) AS ids) k
), filtered AS MATERIALIZED (
 -- A selected total reads the filtered keys once; the page is cut from them below and only its rows are
 -- read from the table. Read in the scope index's order under a run-time limit (NULL: none), the partitions are merged
 -- through their scope keys, so a small month is never read whole.
 SELECT a.created_at,a.row_id,a.subject_id,a.scope_id FROM activity a
 WHERE sqlc.arg(with_total)::boolean AND a.scope_id=ANY((SELECT ids FROM scope_keys)::uuid[]) AND a.visibility
  AND (sqlc.narg(mine)::boolean IS NULL OR (a.actor_id=bound_actor())=sqlc.narg(mine)::boolean)
  AND (sqlc.narg(types)::text[] IS NULL OR a.type=ANY(sqlc.narg(types)::text[]))
  AND (sqlc.narg(exclude_types)::text[] IS NULL OR NOT (a.type=ANY(sqlc.narg(exclude_types)::text[])))
 ORDER BY a.scope_id,a.created_at DESC,a.row_id DESC LIMIT (SELECT NULL::bigint)
), windows(lo,span,c,r,n,created,rowid,subject,scope) AS (
 -- Without the total, time windows back from the cursor's month, adding their keys, until the page is full:
 -- the cursor's month on, then 1, 2, 4 ... months (the activity partitions are months), the rest after 512 months.
 -- A window is read in one pass over the scope keys, at most cap+1 of them. A window holding more keys than cap gives
 -- each scope's newest keys instead, read in index order, so a busy month costs the page, not the month. Both reads are
 -- ordered as the scope keys, so even a small month is read through them, never by time. Months older
 -- than the page needs are never read. The cursor rides in the rows, so each window is planned for its scope keys.
 SELECT 'infinity'::timestamptz,1,sqlc.narg(after_created)::timestamptz,sqlc.narg(after_row)::bigint,0::bigint,
  '{}'::timestamptz[],'{}'::bigint[],'{}'::uuid[],'{}'::uuid[]
 WHERE NOT sqlc.arg(with_total)::boolean
 UNION ALL
 SELECT x.lo,CASE WHEN w.lo='infinity' THEN 1 ELSE w.span*2 END,w.c,w.r,w.n+COALESCE(cardinality(COALESCE(d.created,p.created)),0),
  w.created||COALESCE(d.created,p.created),w.rowid||COALESCE(d.rowid,p.rowid),w.subject||COALESCE(d.subject,p.subject),
  w.scope||COALESCE(d.scope,p.scope)
 FROM windows w
 CROSS JOIN LATERAL (SELECT CASE WHEN w.lo='infinity' THEN date_trunc('month',COALESCE(w.c,now()))
  WHEN w.span>512 THEN '-infinity' ELSE w.lo-w.span*interval '1 month' END AS lo,
  -- the window's upper keyset bound: the cursor in the first window, the previous window's start after it. Written first in
  -- both reads, it is the index scan's start key, so no row at or after it is read; the time bounds after it prune months.
  CASE WHEN w.lo='infinity' THEN COALESCE(w.c,'infinity') ELSE w.lo END AS hi,
  CASE WHEN w.lo='infinity' THEN COALESCE(w.r,0) ELSE '-9223372036854775808'::bigint END AS hi_row) x
 CROSS JOIN LATERAL (SELECT array_agg(pa.created_at) AS created,array_agg(pa.row_id) AS rowid,array_agg(pa.subject_id) AS subject,
  array_agg(pa.scope_id) AS scope,count(*)>(SELECT cap FROM scope_keys) AS dense
  FROM (SELECT a.created_at,a.row_id,a.subject_id,a.scope_id FROM activity a
  WHERE a.scope_id=ANY((SELECT ids FROM scope_keys)::uuid[]) AND a.visibility
  AND (a.created_at,a.row_id)<(x.hi,x.hi_row) AND a.created_at>=x.lo AND a.created_at<w.lo AND a.created_at<=COALESCE(w.c,'infinity')
  AND (sqlc.narg(mine)::boolean IS NULL OR (a.actor_id=bound_actor())=sqlc.narg(mine)::boolean)
  AND (sqlc.narg(types)::text[] IS NULL OR a.type=ANY(sqlc.narg(types)::text[]))
  AND (sqlc.narg(exclude_types)::text[] IS NULL OR NOT (a.type=ANY(sqlc.narg(exclude_types)::text[])))
  ORDER BY a.scope_id,a.created_at DESC,a.row_id DESC LIMIT (SELECT cap FROM scope_keys)+1) pa) p
 CROSS JOIN LATERAL (SELECT array_agg(da.created_at) AS created,array_agg(da.row_id) AS rowid,array_agg(da.subject_id) AS subject,
  array_agg(da.scope_id) AS scope FROM scopes s
  CROSS JOIN LATERAL (SELECT a.created_at,a.row_id,a.subject_id,a.scope_id FROM activity a
  WHERE a.scope_id=s.id AND a.visibility
  AND (a.created_at,a.row_id)<(x.hi,x.hi_row) AND a.created_at>=x.lo AND a.created_at<w.lo AND a.created_at<=COALESCE(w.c,'infinity')
  AND (sqlc.narg(mine)::boolean IS NULL OR (a.actor_id=bound_actor())=sqlc.narg(mine)::boolean)
  AND (sqlc.narg(types)::text[] IS NULL OR a.type=ANY(sqlc.narg(types)::text[]))
  AND (sqlc.narg(exclude_types)::text[] IS NULL OR NOT (a.type=ANY(sqlc.narg(exclude_types)::text[])))
  ORDER BY a.created_at DESC,a.row_id DESC LIMIT sqlc.arg(page_limit)::integer-w.n) da
  WHERE p.dense) d
 WHERE w.n<sqlc.arg(page_limit)::integer AND w.lo>'-infinity'
), candidates AS MATERIALIZED (
 -- the deepest window holds every key read
 (SELECT w.created[i]::timestamptz AS created_at,w.rowid[i]::bigint AS row_id,w.subject[i]::uuid AS subject_id,w.scope[i]::uuid AS scope_id
 FROM (SELECT * FROM windows ORDER BY lo LIMIT 1) w CROSS JOIN LATERAL generate_subscripts(w.created,1) i
 ORDER BY 1 DESC,2 DESC LIMIT sqlc.arg(page_limit)::integer)
 UNION ALL
 (SELECT f.created_at,f.row_id,f.subject_id,f.scope_id FROM filtered f
 WHERE sqlc.narg(after_created)::timestamptz IS NULL OR
    (f.created_at,f.row_id)<(sqlc.narg(after_created)::timestamptz,sqlc.narg(after_row)::bigint)
 ORDER BY f.created_at DESC,f.row_id DESC LIMIT sqlc.arg(page_limit)::integer)
), readable AS MATERIALIZED (
 -- Batch both the containing space and the actual subject, bounded by the keyset page
 -- and, when the total is selected, by the filtered rows (one batch for the page and the total).
 SELECT v.target AS id FROM public.authz_evaluate(ARRAY(
   SELECT ROW(s.id,'READ')::public.authz_demand FROM (
    SELECT scope_id AS id FROM candidates UNION SELECT subject_id FROM candidates
    UNION SELECT scope_id FROM filtered UNION SELECT subject_id FROM filtered
    UNION SELECT sqlc.narg(space)::uuid WHERE sqlc.arg(require_space_read)::boolean
   ) s
 ),false) v(target,privilege,allowed,proofs) WHERE v.allowed
), total AS (
 SELECT count(*) AS n FROM filtered f JOIN readable scope ON scope.id=f.scope_id JOIN readable subject ON subject.id=f.subject_id
), page AS (
 -- only the page rows are read from the table, by their own scope, time and row keys within the months they lie in. Every
 -- index that can serve this read is bound to those keys; the primary key, the one index led by time, by its time and row
 -- pair. row_id is the table's identity, so the key arrays name only the candidates. Read in the scope index's order under
 -- a run-time limit (NULL: none), as the total, so a month of a few rows is read through its keys too, never whole.
 SELECT a.created_at,a.row_id,a.subject_id,a.scope_id,a.id,a.type,a.actor_id,a.payload FROM activity a
 WHERE (NOT sqlc.arg(require_space_read)::boolean OR EXISTS(SELECT FROM readable WHERE id=sqlc.narg(space)::uuid))
  AND a.scope_id=ANY(ARRAY(SELECT scope_id FROM candidates)) AND a.visibility
  AND a.created_at>=(SELECT min(created_at) FROM candidates) AND a.created_at<=(SELECT max(created_at) FROM candidates)
  AND a.created_at=ANY(ARRAY(SELECT created_at FROM candidates)) AND a.row_id=ANY(ARRAY(SELECT row_id FROM candidates))
 ORDER BY a.scope_id,a.created_at DESC,a.row_id DESC LIMIT (SELECT NULL::bigint)
), positions AS (
 SELECT page.*,row_number() OVER (ORDER BY created_at DESC,row_id DESC) AS position FROM page
)
SELECT p.row_id,p.id,p.type,p.actor_id,p.subject_id,p.scope_id,p.payload,p.created_at,
 (scope.id IS NOT NULL AND subject.id IS NOT NULL)::boolean AS visible,t.n AS total,COALESCE(msg.body,'')::text AS message_text,(msg.body IS NOT NULL)::boolean AS has_message_text,
 COALESCE(msg.media_type,'')::text AS message_media_type,COALESCE(msg.filename,'')::text AS message_filename
FROM total t LEFT JOIN positions p ON true
LEFT JOIN readable scope ON scope.id=p.scope_id LEFT JOIN readable subject ON subject.id=p.subject_id
LEFT JOIN LATERAL (
 SELECT COALESCE(edit.body,m.payload->>'body')::text AS body,m.payload->>'media_type' AS media_type,m.payload->>'filename' AS filename
 FROM message m
 CROSS JOIN LATERAL (
  SELECT FROM entity room WHERE room.id=m.scope_id AND room.entity_type='room'
    AND (room.id=p.subject_id OR room.parent_id=p.subject_id) OFFSET 0
 ) room
 LEFT JOIN LATERAL (
  SELECT e.payload->>'body' AS body FROM message e
  WHERE e.relation_id=m.id AND e.scope_id=m.scope_id AND e.relation_kind='replace'
    AND e.owner_actor_id IS NULL AND e.payload ? 'body' AND NOT message_redacted(e.id)
  ORDER BY e.origin_server_ts DESC LIMIT 1
 ) edit ON true
 WHERE sqlc.arg(with_message_text)::boolean AND p.position<sqlc.arg(page_limit)::int
   AND scope.id IS NOT NULL AND subject.id IS NOT NULL AND p.type IN ('discussion-comment','post-comment','update-sent')
   AND m.id=(p.payload->>'message_id')::uuid AND m.owner_actor_id IS NULL AND m.payload ? 'body'
   AND NOT message_redacted(m.id)
 OFFSET 0
) msg ON true
ORDER BY p.created_at DESC,p.row_id DESC;

-- name: ReadLastVisibleActivity :many
-- Space.lastActivityAt of the admitted page spaces: each one's newest event of its own scope that the feed would show,
-- visible and less the activity policy's excluded types, whose subject the reader may READ. Each space walks windows back
-- from its bound (from now on its first round; the bound's month, then 1, 2, 4 ... months; the activity partitions are
-- months), never below the month the space was created in, skipping the subjects an earlier round found unreadable, and
-- gathers its newest events as candidates: a first round stops at the first window holding any (at most take of them), a
-- later round goes on until it holds take. One evaluation decides all the candidates' subjects. A space whose candidates
-- are all unreadable answers their subjects, the bound to resume from (its candidates are the newest events below the old
-- bound, so nothing above their oldest is left unread) and whether older events may remain; the caller takes four times
-- as many each round, so the rounds grow with the logarithm of the unreadable events in front, not with their number.
WITH RECURSIVE windows(id,lo,span,born,fill,excluded,n,created,subject) AS (
 SELECT s.id,COALESCE(b.bound,'infinity'),0,date_trunc('month',e.created_at),CASE WHEN b.bound IS NULL THEN 1 ELSE sqlc.arg(take)::integer END,
  (SELECT ARRAY(SELECT t FROM unnest(p.excluded) t) FROM entity_type_config pc
  CROSS JOIN LATERAL public.space_activity_policy(pc.options) p WHERE pc.entity_type='platform')::text[],
  0,'{}'::timestamptz[],'{}'::uuid[]
 FROM unnest(sqlc.arg(spaces)::uuid[]) WITH ORDINALITY s(id,ord) JOIN entity e ON e.id=s.id AND e.id=ANY(sqlc.arg(spaces)::uuid[])
 CROSS JOIN LATERAL (SELECT (sqlc.arg(before)::timestamptz[])[s.ord] AS bound) b
 UNION ALL
 SELECT w.id,x.lo,CASE WHEN w.span=0 THEN 1 ELSE w.span*2 END,w.born,w.fill,w.excluded,w.n+COALESCE(cardinality(k.created),0),
  w.created||COALESCE(k.created,'{}'),w.subject||COALESCE(k.subject,'{}')
 FROM windows w
 -- no window reaches below the month the space was created in
 CROSS JOIN LATERAL (SELECT GREATEST(CASE WHEN w.span=0 THEN date_trunc('month',LEAST(w.lo,now()))
  ELSE w.lo-w.span*interval '1 month' END,w.born) AS lo) x
 CROSS JOIN LATERAL (SELECT array_agg(a.created_at) AS created,array_agg(a.subject_id) AS subject FROM (
  SELECT a.created_at,a.subject_id FROM activity a WHERE a.scope_id=w.id AND a.visibility AND a.type<>ALL(w.excluded)
   AND a.subject_id<>ALL(COALESCE(sqlc.arg(unreadable)::uuid[],'{}')) AND a.created_at>=x.lo AND a.created_at<w.lo
  ORDER BY a.created_at DESC LIMIT sqlc.arg(take)::integer-w.n) a) k
 WHERE w.n<w.fill AND w.lo>w.born
), candidates AS MATERIALIZED (
 -- each space's deepest window holds all its candidates; the trailing NULL keeps a space without any. Older events may
 -- remain when the round stopped above the creation month or its last window may have held more than it took.
 SELECT d.id,d.lo>d.born OR d.n>=sqlc.arg(take)::integer AS more,
  unnest(d.created||NULL::timestamptz) AS created_at,unnest(d.subject||NULL::uuid) AS subject_id
 FROM (SELECT DISTINCT ON (w.id) w.id,w.lo,w.born,w.n,w.created,w.subject FROM windows w ORDER BY w.id,w.lo) d
), readable AS MATERIALIZED (
 SELECT ARRAY(SELECT v.target FROM public.authz_evaluate(ARRAY(SELECT DISTINCT ROW(c.subject_id,'READ')::public.authz_demand
  FROM candidates c WHERE c.subject_id IS NOT NULL),false) v(target,privilege,allowed,proofs) WHERE v.allowed) AS ids
)
SELECT c.id::uuid AS space_id,COALESCE(bool_or(c.subject_id=ANY((SELECT r.ids FROM readable r)::uuid[])),false)::boolean AS found,
 COALESCE(max(c.created_at) FILTER (WHERE c.subject_id=ANY((SELECT r.ids FROM readable r)::uuid[])),'epoch')::timestamptz AS last_activity_at,
 COALESCE(array_agg(DISTINCT c.subject_id) FILTER (WHERE c.subject_id IS NOT NULL
  AND NOT c.subject_id=ANY((SELECT r.ids FROM readable r)::uuid[])),'{}')::uuid[] AS unreadable,
 -- the oldest candidate, inclusive: timestamps are microseconds, so below the next one is at or below it
 (COALESCE(min(c.created_at),'epoch')+interval '1 microsecond')::timestamptz AS resume_before,
 bool_and(c.more)::boolean AS more
FROM candidates c GROUP BY c.id;
