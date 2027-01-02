-- name: ReadActivityPage :many
-- One app.CollectPage round of the feed: page_limit candidates after the cursor, each with its visible flag; the first
-- need-1 visible ones, the rows the page still serves, carry their message text.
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
), levels(ids) AS (
 -- The roots and their subspaces, walked down through space nodes only, never through the self-parented
 -- platform. Activity is written only for live space content (no template or knowledge-base activity),
 -- so no other descendant is a scope. Each level's children are read in one pass over its keys, not one probe per space.
 -- A child that is itself a root is left out: its subtree is walked from the roots, so no space is expanded twice.
 SELECT ARRAY(SELECT id FROM roots)
 UNION ALL
 SELECT c.ids FROM levels l CROSS JOIN LATERAL (
  -- in the type-parent index's order under a run-time limit (NULL: none), so the level is read through its keys
  SELECT array_agg(k.id) AS ids FROM (SELECT e.id FROM entity e
   WHERE e.entity_type='space' AND e.parent_id=ANY(l.ids) AND e.id<>e.parent_id
    AND e.id NOT IN (SELECT id FROM roots)
   ORDER BY e.parent_id,e.id LIMIT (SELECT NULL::bigint)) k
 ) c WHERE c.ids IS NOT NULL
), scopes AS (
 -- each space lists once: roots are distinct and a root's subtree is walked only from it
 SELECT unnest(l.ids) AS id FROM levels l
), scope_keys AS (
 -- One array of the scope keys, so the covering scope index is read in one pass; cap is the
 -- most keys a window may give before each scope gives only its newest rows
 SELECT k.ids,sqlc.arg(page_limit)::integer*cardinality(k.ids) AS cap FROM (SELECT ARRAY(SELECT id FROM scopes) AS ids) k
), filtered AS MATERIALIZED (
 -- A selected total reads the filtered keys once; the page is cut from them below and only its rows are
 -- read from the table. Read in the scope index's order under a run-time limit (NULL: none), activity is read through
 -- the scope keys, never whole.
 SELECT a.created_at,a.row_id,a.subject_id,a.scope_id FROM activity a
 WHERE sqlc.arg(with_total)::boolean AND a.scope_id=ANY((SELECT ids FROM scope_keys)::uuid[]) AND a.visibility
  AND (sqlc.narg(mine)::boolean IS NULL OR (a.actor_id=bound_actor())=sqlc.narg(mine)::boolean)
  AND (sqlc.narg(types)::text[] IS NULL OR a.type=ANY(sqlc.narg(types)::text[]))
  AND (sqlc.narg(exclude_types)::text[] IS NULL OR NOT (a.type=ANY(sqlc.narg(exclude_types)::text[])))
 ORDER BY a.scope_id,a.created_at DESC,a.row_id DESC LIMIT (SELECT NULL::bigint)
), windows(lo,span,c,r,n,created,rowid,subject,scope,many) AS (
 -- Without the total, time windows back from the cursor's month, adding their keys, until the page is full:
 -- the cursor's month on, then 1, 2, 4 ... months, the rest after 512 months. Months are UTC months, the month index's.
 -- A window is read in one pass over the scope keys, at most cap+1 of them. A window holding more keys than cap gives
 -- each scope's newest keys instead, read in index order, so a busy month costs the page, not the month. Both reads are
 -- ordered as an index, so even a small month is read through the scope keys, never by time. The first two windows, one
 -- month each, of more than one scope key (many) are read in the month index, where the month's keys of all the scopes
 -- lie together, so the window is about one probe, not one for each scope key (#448); wider windows and a single scope
 -- read the scope index. Months older than the page needs are never read. The cursor rides in the rows, so each window
 -- is planned for its scope keys.
 SELECT 'infinity'::timestamptz,1,sqlc.narg(after_created)::timestamptz,sqlc.narg(after_row)::bigint,0::bigint,
  '{}'::timestamptz[],'{}'::bigint[],'{}'::uuid[],'{}'::uuid[],(SELECT cardinality(ids)>1 FROM scope_keys)
 WHERE NOT sqlc.arg(with_total)::boolean
 UNION ALL
 SELECT x.lo,CASE WHEN w.lo='infinity' THEN 1 ELSE w.span*2 END,w.c,w.r,w.n+COALESCE(cardinality(COALESCE(d.created,p.created)),0),
  w.created||COALESCE(d.created,p.created),w.rowid||COALESCE(d.rowid,p.rowid),w.subject||COALESCE(d.subject,p.subject),
  w.scope||COALESCE(d.scope,p.scope),w.many
 FROM windows w
 CROSS JOIN LATERAL (SELECT CASE WHEN w.lo='infinity' THEN date_trunc('month',COALESCE(w.c,now()) AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'
  WHEN w.span>512 THEN '-infinity' ELSE ((w.lo AT TIME ZONE 'UTC')-w.span*interval '1 month') AT TIME ZONE 'UTC' END AS lo,
  -- a one-month window, the first two, of more than one scope key: its first and last month keys in the month index, the
  -- first window's open while no cursor bounds it; NULL reads the scope index
  CASE WHEN w.span>1 OR NOT w.many THEN NULL WHEN w.lo='infinity' THEN date_trunc('month',COALESCE(w.c,now()) AT TIME ZONE 'UTC')
   ELSE (w.lo AT TIME ZONE 'UTC')-interval '1 month' END AS first_month,
  CASE WHEN w.lo='infinity' THEN date_trunc('month',COALESCE(w.c,'infinity') AT TIME ZONE 'UTC')
   ELSE (w.lo AT TIME ZONE 'UTC')-interval '1 month' END AS last_month,
  -- the window's upper keyset bound: the cursor in the first window, the previous window's start after it. Written first in
  -- both reads, it is the index scan's start key, so no row at or after it is read; the window's start ends the scan.
  CASE WHEN w.lo='infinity' THEN COALESCE(w.c,'infinity') ELSE w.lo END AS hi,
  CASE WHEN w.lo='infinity' THEN COALESCE(w.r,0) ELSE '-9223372036854775808'::bigint END AS hi_row) x
 CROSS JOIN LATERAL (SELECT array_agg(pa.created_at) AS created,array_agg(pa.row_id) AS rowid,array_agg(pa.subject_id) AS subject,
  array_agg(pa.scope_id) AS scope,count(*)>(SELECT cap FROM scope_keys) AS dense
  -- the window's months bound the month index's keys, so the time bounds they hold are not written again; a NULL month
  -- reads none
  FROM ((SELECT a.created_at,a.row_id,a.subject_id,a.scope_id FROM activity a
  WHERE date_trunc('month',a.created_at AT TIME ZONE 'UTC') BETWEEN x.first_month AND x.last_month
  AND a.scope_id=ANY((SELECT ids FROM scope_keys)::uuid[]) AND a.visibility
  AND (a.created_at,a.row_id)<(x.hi,x.hi_row) AND a.created_at<=COALESCE(w.c,'infinity')
  AND (sqlc.narg(mine)::boolean IS NULL OR (a.actor_id=bound_actor())=sqlc.narg(mine)::boolean)
  AND (sqlc.narg(types)::text[] IS NULL OR a.type=ANY(sqlc.narg(types)::text[]))
  AND (sqlc.narg(exclude_types)::text[] IS NULL OR NOT (a.type=ANY(sqlc.narg(exclude_types)::text[])))
  ORDER BY date_trunc('month',a.created_at AT TIME ZONE 'UTC'),a.scope_id,a.created_at DESC,a.row_id DESC LIMIT (SELECT cap FROM scope_keys)+1)
  UNION ALL
  (SELECT a.created_at,a.row_id,a.subject_id,a.scope_id FROM activity a
  WHERE x.first_month IS NULL AND a.scope_id=ANY((SELECT ids FROM scope_keys)::uuid[]) AND a.visibility
  AND (a.created_at,a.row_id)<(x.hi,x.hi_row) AND a.created_at>=x.lo AND a.created_at<w.lo AND a.created_at<=COALESCE(w.c,'infinity')
  AND (sqlc.narg(mine)::boolean IS NULL OR (a.actor_id=bound_actor())=sqlc.narg(mine)::boolean)
  AND (sqlc.narg(types)::text[] IS NULL OR a.type=ANY(sqlc.narg(types)::text[]))
  AND (sqlc.narg(exclude_types)::text[] IS NULL OR NOT (a.type=ANY(sqlc.narg(exclude_types)::text[])))
  ORDER BY a.scope_id,a.created_at DESC,a.row_id DESC LIMIT (SELECT cap FROM scope_keys)+1)) pa) p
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
), page_keys AS (
 -- the page's first and last keys, and its month when it lies in one month and holds more than one scope
 SELECT CASE WHEN min(date_trunc('month',created_at AT TIME ZONE 'UTC'))=max(date_trunc('month',created_at AT TIME ZONE 'UTC'))
   AND count(DISTINCT scope_id)>1 THEN min(date_trunc('month',created_at AT TIME ZONE 'UTC')) END AS month,
  (array_agg(created_at ORDER BY created_at DESC,row_id DESC))[1] AS hi,(array_agg(row_id ORDER BY created_at DESC,row_id DESC))[1] AS hi_row,
  (array_agg(created_at ORDER BY created_at,row_id))[1] AS lo,(array_agg(row_id ORDER BY created_at,row_id))[1] AS lo_row
 FROM candidates
), page AS (
 -- Only the page rows are read from the table. The candidates are the feed's newest keys after the cursor, so the visible
 -- rows of their scopes between their first and last keys that pass the feed's filters are the candidates: a page of more
 -- than one scope within one month reads them so in the month index, where its scopes' keys lie together, not one probe
 -- for each scope (#448). Another page reads them by their own scope and row keys, the two keys of the scope index:
 -- row_id is the table's identity, so the key arrays name only the candidates. The candidates are visible rows of this
 -- snapshot, so no visibility test lets the visible-only index serve that read through all of a scope's keys, and no
 -- time bound gives the time-led primary key a probe for each row.
 SELECT pr.* FROM page_keys k CROSS JOIN LATERAL (
  SELECT a.created_at,a.row_id,a.subject_id,a.scope_id,a.id,a.type,a.actor_id,a.payload FROM activity a
  WHERE date_trunc('month',a.created_at AT TIME ZONE 'UTC')=k.month AND a.scope_id=ANY(ARRAY(SELECT scope_id FROM candidates))
   AND (a.created_at,a.row_id)<=(k.hi,k.hi_row) AND (a.created_at,a.row_id)>=(k.lo,k.lo_row) AND a.visibility
   AND (sqlc.narg(mine)::boolean IS NULL OR (a.actor_id=bound_actor())=sqlc.narg(mine)::boolean)
   AND (sqlc.narg(types)::text[] IS NULL OR a.type=ANY(sqlc.narg(types)::text[]))
   AND (sqlc.narg(exclude_types)::text[] IS NULL OR NOT (a.type=ANY(sqlc.narg(exclude_types)::text[])))
  UNION ALL
  SELECT a.created_at,a.row_id,a.subject_id,a.scope_id,a.id,a.type,a.actor_id,a.payload FROM activity a
  WHERE k.month IS NULL AND a.scope_id=ANY(ARRAY(SELECT scope_id FROM candidates)) AND a.row_id=ANY(ARRAY(SELECT row_id FROM candidates))
 ) pr
 WHERE NOT sqlc.arg(require_space_read)::boolean OR EXISTS(SELECT FROM readable WHERE id=sqlc.narg(space)::uuid)
), positions AS (
 -- the page is planned as one row (two key arrays of unknown length), so a join would scan readable once for each page
 -- row; an uncorrelated IN reads it once into a hash table, whatever the estimate. position counts the visible rows.
 SELECT v.*,row_number() OVER (PARTITION BY v.visible ORDER BY v.created_at DESC,v.row_id DESC) AS position FROM (SELECT page.*,
  COALESCE(page.scope_id IN (SELECT id FROM readable) AND page.subject_id IN (SELECT id FROM readable),false) AS visible FROM page) v
)
SELECT p.row_id,p.id,p.type,p.actor_id,p.subject_id,p.scope_id,p.payload,p.created_at,
 COALESCE(p.visible,false)::boolean AS visible,t.n AS total,COALESCE(msg.body,'')::text AS message_text,(msg.body IS NOT NULL)::boolean AS has_message_text,
 COALESCE(msg.media_type,'')::text AS message_media_type,COALESCE(msg.filename,'')::text AS message_filename
FROM total t LEFT JOIN positions p ON true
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
 WHERE sqlc.arg(with_message_text)::boolean AND p.position<sqlc.arg(need)::int
   AND p.visible AND p.type IN ('discussion-comment','post-comment','update-sent')
   AND m.id=(p.payload->>'message_id')::uuid AND m.owner_actor_id IS NULL AND m.payload ? 'body'
   AND NOT message_redacted(m.id)
 OFFSET 0
) msg ON true
ORDER BY p.created_at DESC,p.row_id DESC;

-- name: ReadLastVisibleActivity :many
-- Space.lastActivityAt of the admitted page spaces: each one's newest event of its own scope that the feed would show,
-- visible and less the activity policy's excluded types, whose subject the reader may READ. Each space reads its newest
-- events below its bound (none on its first round) in one probe of the scope index, at most take of them and skipping
-- the subjects an earlier round found unreadable, as candidates. One evaluation decides all the candidates' subjects. A
-- space whose candidates are all unreadable answers their subjects, the bound to resume from (its candidates are the
-- newest events below the old bound, so nothing above their oldest is left unread) and whether older events may remain
-- (it took take of them); the caller doubles take each round, so the rounds grow with the logarithm of the unreadable
-- events in front, not with their number.
WITH policy AS MATERIALIZED (
 SELECT (SELECT ARRAY(SELECT t FROM unnest(p.excluded) t) FROM entity_type_config pc
  CROSS JOIN LATERAL public.space_activity_policy(pc.options) p WHERE pc.entity_type='platform')::text[] AS excluded
), candidates AS MATERIALIZED (
 -- a space without any candidate keeps one row of NULLs
 SELECT s.id,COALESCE(k.n,0)>=sqlc.arg(take)::integer AS more,k.created_at,k.subject_id
 FROM unnest(sqlc.arg(spaces)::uuid[]) WITH ORDINALITY s(id,ord)
 LEFT JOIN LATERAL (SELECT x.created_at,x.subject_id,count(*) OVER () AS n FROM (
  SELECT a.created_at,a.subject_id FROM activity a WHERE a.scope_id=s.id AND a.visibility
   AND a.type<>ALL((SELECT p.excluded FROM policy p)::text[]) AND a.subject_id<>ALL(COALESCE(sqlc.arg(unreadable)::uuid[],'{}'))
   AND a.created_at<COALESCE((sqlc.arg(before)::timestamptz[])[s.ord],'infinity')
  ORDER BY a.created_at DESC LIMIT sqlc.arg(take)::integer) x) k ON true
), readable AS MATERIALIZED (
 -- the readable subjects as a set, joined to the candidates by key once, not searched as an array for each candidate
 SELECT v.target AS id FROM public.authz_evaluate(ARRAY(SELECT DISTINCT ROW(c.subject_id,'READ')::public.authz_demand
  FROM candidates c WHERE c.subject_id IS NOT NULL),false) v(target,privilege,allowed,proofs) WHERE v.allowed
)
SELECT c.id::uuid AS space_id,bool_or(r.id IS NOT NULL)::boolean AS found,
 COALESCE(max(c.created_at) FILTER (WHERE r.id IS NOT NULL),'epoch')::timestamptz AS last_activity_at,
 COALESCE(array_agg(DISTINCT c.subject_id) FILTER (WHERE c.subject_id IS NOT NULL AND r.id IS NULL),'{}')::uuid[] AS unreadable,
 -- the oldest candidate, inclusive: timestamps are microseconds, so below the next one is at or below it
 (COALESCE(min(c.created_at),'epoch')+interval '1 microsecond')::timestamptz AS resume_before,
 bool_and(c.more)::boolean AS more
FROM candidates c LEFT JOIN readable r ON r.id=c.subject_id GROUP BY c.id;
