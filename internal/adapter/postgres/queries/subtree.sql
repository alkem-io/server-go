-- name: ReadSubtreePage :many
-- One bound snapshot: F2 admits the root and position and supplies first+1 matching rows. F1 decides the remaining
-- selected references, and the same statement supplies the requested values.
-- resolve(url) passes the URL's handles instead of a root: the deepest entity of the existing route lookup is the root
-- (none: no walk, an empty page) and locator_depth the handles it consumed. An actor face (a listed actor,
-- a page's lead or host, an explicit actors id) reads actor_fields with its bound settings, notification overrides and selected
-- reference (settings.home_space.id), whose space reads like a parent; the viewer and the Matrix profiles read here.
WITH RECURSIVE route AS MATERIALIZED (
 SELECT p.id,p.depth FROM public.entity_by_path(sqlc.narg(handles)::text[]) p(id,entity_type,handle,depth) ORDER BY p.depth DESC LIMIT 1
), input AS MATERIALIZED (
 SELECT COALESCE(sqlc.narg(root)::uuid,(SELECT r.id FROM route r)) AS root,sqlc.arg(require_root)::boolean AS require_root,
  -- a node document's lists walk, to their own bound, below a root of the type declaring them (010 R42, R45), never another
  GREATEST(sqlc.arg(max_depth)::integer,v.list_depth) AS max_depth,
  sqlc.arg(include_root)::boolean AS include_root,v.valid AS filters_valid,
  -- An empty global kinds list selects no faces. A scoped empty list excludes only its scoped types.
  CASE WHEN v.valid AND cardinality(sqlc.narg(kinds)::text[])=0 AND sqlc.narg(kind_types)::text[] IS NULL THEN '{}'
   WHEN v.valid THEN sqlc.narg(types)::text[]::public.authz_entity_type[] END AS types,
  CASE WHEN v.valid THEN sqlc.narg(kinds)::text[]::public.authz_entity_kind[] END AS kinds,sqlc.narg(after)::uuid AS after,
  CASE WHEN v.list_depth IS NULL THEN sqlc.arg(first)::bigint ELSE sqlc.arg(list_first)::bigint END AS first,
  -- stop descent at these types below the root, listing their faces only if selected
  CASE WHEN v.valid THEN COALESCE(sqlc.narg(stop_at)::text[],'{}')::public.authz_entity_type[] END AS stop_at,
  CASE WHEN v.valid THEN sqlc.narg(kind_types)::text[]::public.authz_entity_type[] END AS kind_types,sqlc.arg(welcome_only)::boolean AS welcome_only,
  sqlc.arg(fields)::text[]::public.authz_read_field[] AS fields,sqlc.arg(can)::text[] AS can,
  sqlc.narg(actor_fields)::text[]::public.authz_read_field[] AS actor_fields,sqlc.arg(parents)::boolean AS parents,sqlc.arg(list)::boolean AS list,sqlc.narg(statuses)::text[] AS statuses,
  sqlc.arg(leads)::boolean AS leads,sqlc.narg(actors)::uuid[] AS actors,sqlc.narg(ids)::uuid[] AS ids,
  sqlc.arg(filter_keys)::text[] AS filter_keys,sqlc.narg(order_name)::text AS order_name,sqlc.arg(host)::boolean AS host,sqlc.arg(total)::boolean AS total,sqlc.arg(membership)::boolean AS membership,sqlc.narg(most_active_days)::bigint AS most_active_days,
  sqlc.arg(recent)::boolean AS recent,sqlc.arg(newest)::boolean AS newest,sqlc.narg(list_public)::boolean AS list_public,sqlc.arg(include_children)::boolean AS include_children,
  sqlc.narg(list_account)::uuid AS list_account,sqlc.narg(list_account_of)::uuid AS account_of,sqlc.narg(host_rule)::public.authz_privilege AS host_rule,
  sqlc.arg(parent_membership_status)::boolean AS parent_membership_status,
  sqlc.arg(spaces_content)::boolean AS spaces_content,
  sqlc.narg(reference_paths)::text[] AS reference_paths,
  sqlc.arg(meta_only)::boolean AS meta_only,sqlc.narg(meta_tiers)::jsonb AS meta_tiers,
  sqlc.narg(meta_choice_types)::jsonb AS meta_choice_types,sqlc.narg(meta_link_tiers)::jsonb AS meta_link_tiers,
  'READ'::public.authz_privilege AS read_privilege,bound_actor() AS actor,platform_id() AS platform
 -- an absent filter is valid without reading its enum's labels from the catalog
 FROM (SELECT (sqlc.narg(types)::text[] IS NULL OR sqlc.narg(types)::text[] <@ enum_range(NULL::public.authz_entity_type)::text[])
  AND (sqlc.narg(kinds)::text[] IS NULL OR sqlc.narg(kinds)::text[] <@ enum_range(NULL::public.authz_entity_kind)::text[])
  AND (sqlc.narg(kind_types)::text[] IS NULL OR sqlc.narg(kind_types)::text[] <@ enum_range(NULL::public.authz_entity_type)::text[])
  AND (sqlc.narg(stop_at)::text[] IS NULL OR sqlc.narg(stop_at)::text[] <@ enum_range(NULL::public.authz_entity_type)::text[]) AS valid,
  (SELECT (sqlc.narg(depths)::integer[])[array_position(sqlc.narg(depth_types)::text[],e.entity_type::text)]
   FROM entity e WHERE e.id=sqlc.narg(root)::uuid) AS list_depth) v
), walk AS MATERIALIZED (
 SELECT b.rank::bigint AS rank,b.id::uuid AS id,b.parent_id::uuid AS link,b.privileges::public.authz_privilege[] AS held,
  b.cursor_valid::boolean AS cursor_valid,b.ended::boolean AS ended,
  count(*) FILTER (WHERE b.rank>0) OVER () AS found
 FROM (SELECT * FROM input WHERE filters_valid AND NOT list AND root IS NOT NULL OFFSET 0) i
 CROSS JOIN LATERAL public.authz_subtree_batch(i.root,i.require_root,i.max_depth,i.include_root,i.types,
  '{READ,READ_META}'::public.authz_privilege[],i.after,false,(i.first+1)::integer,i.stop_at,i.kinds,i.kind_types,i.welcome_only) b(rank,id,depth,parent_id,privileges,cursor_valid,visited,resume_after,ended)
), member_anchors AS MATERIALIZED (
 -- One active entry-credential set, including anchors at every depth.
 SELECT e.id,e.parent_id,e.entity_type,e.handle,e.created_at,s.pinned,s.sort_order,s.settings
 FROM input i JOIN entity_type_config cfg ON cfg.entity_type='space' JOIN credential c ON c.actor_id=i.actor
  AND c.role::public.authz_relation=cfg.membership_entry_role AND (c.expires_at IS NULL OR c.expires_at>now())
 CROSS JOIN LATERAL (SELECT e.* FROM entity e WHERE e.id=c.resource_id AND e.entity_type=cfg.entity_type OFFSET 0) e
 CROSS JOIN LATERAL (SELECT s.* FROM space s WHERE s.id=e.id OFFSET 0) s
 WHERE (SELECT x.list AND x.membership AND x.root IS NULL FROM input x)
  AND e.authoring_scope_id IS NULL AND (i.statuses IS NULL OR
  (SELECT (f.value).string_value FROM entity_fact f
   WHERE f.entity_id=CASE WHEN e.parent_id=i.platform THEN e.id ELSE e.parent_id END AND f.fact_id='visibility')=ANY(i.statuses))
), parent_targets AS MATERIALIZED (
 SELECT p.id,p.settings,NULL::timestamptz AS anchor_created,i.host_rule AS privilege
 FROM input i CROSS JOIN LATERAL (SELECT s.id,s.settings FROM space s
  WHERE i.list AND (i.account_of IS NULL OR i.host_rule IS NOT NULL) AND s.id=COALESCE(i.root,i.account_of) OFFSET 0) p
 UNION ALL
 SELECT a.id,a.settings,a.created_at,NULL FROM input i,member_anchors a WHERE i.include_children
), parent_verdicts AS MATERIALIZED (
 -- The direct parent, membership scopes and editor host use the same admission batch.
 SELECT p.id,p.settings,p.anchor_created,v.allowed
 FROM (SELECT array_agg(ROW(id,COALESCE(privilege,(SELECT read_privilege FROM input)))::public.authz_demand) AS asks
  FROM parent_targets HAVING count(*)>0) d
 CROSS JOIN LATERAL public.authz_evaluate(d.asks,false) v(target,privilege,allowed,proofs)
 JOIN parent_targets p ON p.id=v.target AND (p.privilege IS NULL OR p.privilege=v.privilege)
), list_order AS MATERIALIZED (
 -- a spaces list: the top level promoted first, then by creation, or newest first with no promoted group (the admin
 -- lists, legacy 77fb57b60 platform.admin.service.ts:49-62), or a space's children in its sort_mode,
 -- the parent admitted alone first by F1 (a face-only, hidden or unknown parent lists nothing);
 -- a face-only row is listed only when every filter used is a declared read_meta_filter
 SELECT CASE WHEN i.recent THEN 'recent' WHEN i.most_active_days IS NOT NULL THEN 'most_active' WHEN i.root IS NULL AND i.newest THEN 'newest' WHEN i.root IS NULL THEN 'created' WHEN p.settings->>'sort_mode'='custom' THEN 'CUSTOM' ELSE 'ALPHABETICAL' END AS name,
  CASE WHEN i.account_of IS NOT NULL THEN p.allowed IS TRUE ELSE i.root IS NULL OR p.allowed END AS open,
  NOT i.recent AND i.filter_keys<@ARRAY(SELECT jsonb_array_elements_text(cfg.options->'read_meta_filters')) AS meta_ok,
  -- a PLATFORM_LIST_SPACES holder gets the exact total of the filtered, admitted set; it never selects rows
  CASE WHEN i.root IS NULL AND i.account_of IS NULL AND i.total THEN EXISTS(SELECT FROM public.authz_evaluate(
   ARRAY[ROW(i.platform,'PLATFORM_LIST_SPACES')::public.authz_demand],false) v WHERE v.allowed) ELSE false END AS holder
 FROM input i JOIN entity_type_config cfg ON cfg.entity_type='space' LEFT JOIN parent_verdicts p ON p.id=COALESCE(i.root,i.account_of)
 WHERE i.list AND (i.root IS NULL OR p.id IS NOT NULL)
), participation AS MATERIALIZED (
 -- Gate the scan itself: an unrequested recent list reads no activity entry.
 SELECT a.scope_id AS id,max(a.created_at)::timestamptz AS last FROM input i JOIN activity a ON a.actor_id=i.actor
  AND a.created_at>=CASE WHEN sqlc.arg(recent)::boolean THEN '-infinity'::timestamptz END
 WHERE sqlc.arg(recent)::boolean
 GROUP BY a.scope_id
), child_scopes AS MATERIALIZED (
 -- Direct children share one candidate path, including the admitted anchor scopes.
 SELECT COALESCE(i.root,i.platform) AS parent,NULL::timestamptz AS anchor_created,NULL::uuid AS anchor_id,o.name,
  i.root IS NULL AS top_level
 FROM input i JOIN list_order o ON o.open
 WHERE NOT i.membership AND NOT i.recent AND i.most_active_days IS NULL AND i.list_account IS NULL AND i.account_of IS NULL
 UNION ALL
 SELECT a.id,a.anchor_created,a.id,CASE WHEN a.settings->>'sort_mode'='custom' THEN 'CUSTOM' ELSE 'ALPHABETICAL' END,false
 FROM parent_verdicts a WHERE a.allowed AND a.anchor_created IS NOT NULL
), host_chain AS (
 SELECT h.id,h.parent_id,0 AS depth FROM input i JOIN list_order o ON o.open
 CROSS JOIN LATERAL (SELECT e.id,e.parent_id FROM entity e WHERE e.id=i.account_of OFFSET 0) h
 WHERE i.account_of IS NOT NULL
 UNION ALL
 SELECT p.id,p.parent_id,h.depth+1 FROM host_chain h
 CROSS JOIN LATERAL (SELECT e.id,e.parent_id FROM entity e WHERE e.id=h.parent_id OFFSET 0) p
 WHERE h.parent_id<>h.id
), account_spaces AS (
 -- An account's indexed roots and their descendants. Only the cursor keys are needed before READ.
 SELECT e.*::entity AS stored
 FROM (SELECT i.list_account,i.account_of FROM input i JOIN list_order o ON o.open
  WHERE i.list_account IS NOT NULL OR i.account_of IS NOT NULL OFFSET 0) i
 CROSS JOIN LATERAL (SELECT s.id FROM space s WHERE s.account_id=COALESCE(i.list_account,(
  SELECT root.account_id FROM host_chain h
  CROSS JOIN LATERAL (SELECT s.account_id FROM space s WHERE s.id=h.id AND s.account_id IS NOT NULL OFFSET 0) root
  ORDER BY h.depth DESC LIMIT 1
 )) OFFSET 0) s
 CROSS JOIN LATERAL (SELECT e.* FROM entity e WHERE e.id=s.id AND e.authoring_scope_id IS NULL OFFSET 0) e
 UNION ALL
 SELECT e.* FROM account_spaces a
 CROSS JOIN LATERAL (SELECT e.*::entity AS stored FROM entity e
  WHERE e.parent_id=(a.stored).id AND e.entity_type=(a.stored).entity_type AND e.id<>e.parent_id AND e.authoring_scope_id IS NULL OFFSET 0) e
), child_entities AS MATERIALIZED (
 SELECT e.id,e.parent_id,e.entity_type,e.handle,e.created_at,g.name,g.top_level,g.anchor_created,g.anchor_id
 FROM input i,child_scopes g
 CROSS JOIN LATERAL (SELECT e.id,e.parent_id,e.entity_type,e.handle,e.created_at,e.authoring_scope_id FROM entity e
  WHERE e.parent_id=g.parent AND e.entity_type='space' AND e.id<>e.parent_id OFFSET 0) e
 WHERE (NOT g.top_level OR e.authoring_scope_id IS NULL)
 AND (NOT i.include_children OR NOT EXISTS(SELECT FROM member_anchors a WHERE a.id=e.id))
), child_spaces AS MATERIALIZED (
 SELECT s.id,s.pinned,s.sort_order,s.settings FROM space s
 WHERE s.id=ANY(ARRAY(SELECT e.id FROM child_entities e))
), top_level_facts AS MATERIALIZED (
 -- Only top-level ordering needs these facts, keyed together and carried through to the admitted cards.
 SELECT f.entity_id,max((f.value).string_value) AS vis,bool_or((f.value).boolean_value) AS promote FROM entity_fact f
 WHERE f.entity_id=ANY(ARRAY(SELECT e.id FROM child_entities e WHERE e.top_level))
  AND f.fact_id IN ('visibility','promote') GROUP BY f.entity_id
), space_candidates AS (
 SELECT e.id,e.parent_id AS link,s.pinned,s.sort_order,s.settings,e.name='ALPHABETICAL' AS pr_c,pr.*::profile AS stored_profile,
  e.entity_type AS etype,e.handle,e.created_at,v.vis,e.anchor_created,e.anchor_id,e.name,true AS child,e.name='created' AND v.promote IS NOT TRUE AS unpromoted
 FROM input i,child_entities e JOIN child_spaces s USING(id)
 -- an alphabetical list reads every candidate's profile to order it: read it once here and carry it to the card (a NULL key
 -- reads nothing for the other orders)
 LEFT JOIN LATERAL (SELECT p.* FROM profile p WHERE p.entity_id=CASE WHEN e.name='ALPHABETICAL' THEN e.id END OFFSET 0) pr ON true
 LEFT JOIN top_level_facts v ON e.top_level AND v.entity_id=e.id
 WHERE NOT e.top_level OR v.vis=ANY(i.statuses)
 UNION ALL
 SELECT a.id,a.parent_id,a.pinned,a.sort_order,a.settings,false,NULL::profile,a.entity_type,a.handle,a.created_at,NULL,
  a.created_at,a.id,'created',false,true FROM member_anchors a
 UNION ALL
 SELECT a.id,a.parent_id,NULL,NULL,NULL,false,NULL::profile,a.entity_type,a.handle,a.created_at,NULL,
  NULL,NULL,'created',false,true
 -- Keep the recursive estimate out of the shared prepared plan.
 FROM unnest(ARRAY(SELECT a.stored FROM account_spaces a)) a
), candidate AS MATERIALIZED (
 -- Anchor groups keep created_at,id. Independent child lists are also ordered: CUSTOM by sort_order,
 -- otherwise pinned by sort_order followed by unpinned in Unicode root order. UUID breaks every tie.
 SELECT row_number() OVER (ORDER BY c.anchor_created,c.anchor_id,c.child,c.unpromoted,
   CASE WHEN c.name='created' THEN c.created_at END,CASE WHEN c.name='newest' THEN c.created_at END DESC,
   CASE WHEN c.name='newest' THEN c.id END DESC,CASE WHEN c.name='ALPHABETICAL' THEN NOT c.pinned END,
   CASE WHEN c.name='CUSTOM' OR c.name='ALPHABETICAL' AND c.pinned THEN c.sort_order END,
   CASE WHEN c.name='ALPHABETICAL' AND NOT c.pinned THEN (c.stored_profile).display_name END COLLATE "und-x-icu",c.id) AS pos,
  c.id,c.link,c.pinned,c.sort_order,c.settings,c.pr_c,c.stored_profile,c.etype,c.handle,c.created_at,c.vis
 FROM input i,space_candidates c
 WHERE i.list_public IS NULL OR COALESCE((SELECT (f.value).string_value='inherit' FROM entity_fact f
   WHERE f.entity_id=c.id AND f.fact_id='parent_rights_policy'),false)=i.list_public
 UNION ALL
 -- the most active: levels 0 and 1 ranked by each space's own visible events in the window, less the
 -- platform policy's excluded types (an absent policy refuses), legacy space.service.ts:880-913; a subspace takes its
 -- top-level parent's visibility. The window comes from the parameter itself, so an unrequested list reads no activity
 -- entry
 SELECT row_number() OVER (ORDER BY m.score DESC,CASE WHEN o.name='created' THEN e.created_at END,CASE WHEN o.name='ALPHABETICAL' THEN NOT s.pinned END,
   CASE WHEN o.name='CUSTOM' OR o.name='ALPHABETICAL' AND s.pinned THEN s.sort_order END,
   CASE WHEN o.name='ALPHABETICAL' AND NOT s.pinned THEN pr.display_name END COLLATE "und-x-icu",e.id),
  e.id,e.parent_id,s.pinned,s.sort_order,s.settings,o.name='ALPHABETICAL',pr.*::profile,
  e.entity_type,e.handle,e.created_at,NULL
 FROM input i JOIN list_order o ON o.open JOIN (SELECT a.scope_id,count(*) AS score FROM entity_type_config cfg
   CROSS JOIN LATERAL public.space_activity_policy(cfg.options) p
   JOIN activity a ON a.created_at>=now()-sqlc.narg(most_active_days)::bigint*interval '1 day' AND a.visibility AND a.type<>ALL(p.excluded)
   WHERE (SELECT x.list AND x.most_active_days IS NOT NULL FROM input x)
    AND cfg.entity_type='platform' GROUP BY a.scope_id) m ON true
  CROSS JOIN LATERAL (SELECT e.* FROM entity e WHERE e.id=m.scope_id AND e.entity_type='space' OFFSET 0) e
  CROSS JOIN LATERAL (SELECT s.* FROM space s WHERE s.id=e.id OFFSET 0) s
 LEFT JOIN LATERAL (SELECT p.* FROM profile p WHERE p.entity_id=CASE WHEN o.name='ALPHABETICAL' THEN e.id END OFFSET 0) pr ON true
 WHERE NOT i.membership AND NOT i.recent AND i.most_active_days IS NOT NULL AND (i.root IS NOT NULL OR e.authoring_scope_id IS NULL
  AND (e.parent_id=i.platform OR (SELECT x.parent_id FROM entity x WHERE x.id=e.parent_id)=i.platform) AND (SELECT (f.value).string_value FROM entity_fact f
   WHERE f.entity_id=CASE WHEN e.parent_id=i.platform THEN e.id ELSE e.parent_id END AND f.fact_id='visibility')=ANY(i.statuses))
 UNION ALL
 -- recent participation (legacy me.service.ts:366-405): the spaces at any depth the actor holds the space type's
 -- declared entry role on directly (the membership arm's rule), by its own latest activity there, latest first; the chunks
 -- READ-filter them before the limit
 SELECT row_number() OVER (ORDER BY r.last DESC,e.id),e.id,e.parent_id,s.pinned,s.sort_order,s.settings,false,NULL::profile,
  e.entity_type,e.handle,e.created_at,NULL
 FROM input i JOIN list_order o ON o.open JOIN participation r ON true
  CROSS JOIN LATERAL (SELECT e.* FROM entity e WHERE e.id=r.id AND e.entity_type='space' OFFSET 0) e
  CROSS JOIN LATERAL (SELECT s.* FROM space s WHERE s.id=e.id OFFSET 0) s
 WHERE i.recent AND EXISTS(SELECT FROM entity_type_config cfg JOIN credential c ON c.actor_id=i.actor AND c.resource_id=e.id
   AND c.role::public.authz_relation=cfg.membership_entry_role AND (c.expires_at IS NULL OR c.expires_at>now())
  WHERE cfg.entity_type='space')
), chunk(k,id,pos,held,listed,hi,found,cursor_ok) AS (
 -- F1 in chunks of first+1, each twice the last, after the cursor row, until first+1 rows are listed or no candidate
 -- lies beyond; the order match and the cursor row's candidacy are checked before the first, whose one call also decides
 -- the cursor row: its verdict gates the rest.
 -- Keep only paging keys and verdicts in the recursive rows. Card values are joined after the page is cut.
 SELECT 0,NULL::uuid,NULL::bigint,NULL::public.authz_privilege[],false,COALESCE(c.pos,0),0::bigint,
  i.after IS NULL OR i.order_name=o.name AND c.pos IS NOT NULL
 FROM input i JOIN list_order o ON o.open LEFT JOIN candidate c ON c.id=i.after
 UNION ALL
 SELECT w.k+1,d.id,d.pos,d.held,d.listed,w.hi+((i.first+1)<<w.k),w.found+count(*) FILTER (WHERE d.listed AND d.pos>w.hi) OVER (),
  CASE WHEN w.k=0 AND i.after IS NOT NULL THEN bool_or(d.listed AND d.id=i.after) OVER () ELSE w.cursor_ok END
 FROM chunk w CROSS JOIN input i CROSS JOIN list_order o CROSS JOIN LATERAL (
  SELECT NULL::uuid AS id,NULL::bigint AS pos,NULL::public.authz_privilege[] AS held,false AS listed
  UNION ALL
  SELECT c.id,c.pos,a.held,a.listed
  FROM (SELECT v.target,array_agg(v.privilege ORDER BY v.privilege) FILTER (WHERE v.allowed) AS held,
    coalesce(bool_or(v.allowed AND (v.privilege='READ' OR o.meta_ok)),false) AS listed
   FROM public.authz_evaluate(ARRAY(SELECT ROW(c.id,p.privilege)::public.authz_demand
    FROM candidate c CROSS JOIN (VALUES ('READ'::public.authz_privilege),('READ_META')) p(privilege)
    WHERE c.pos>w.hi AND c.pos<=w.hi+((i.first+1)<<w.k) OR w.k=0 AND c.id=i.after),false) v(target,privilege,allowed,proofs)
   GROUP BY v.target) a JOIN candidate c ON c.id=a.target) d
 WHERE w.id IS NULL AND w.cursor_ok AND w.found<=i.first AND EXISTS(SELECT FROM candidate c WHERE c.pos>w.hi)
), status AS MATERIALIZED (
 SELECT w.cursor_valid,w.held::text[] AS root_privileges,w.ended,w.found,NULL::text AS order_name FROM walk w WHERE w.rank=0
 UNION ALL SELECT true,NULL,true,0,NULL FROM input i WHERE i.root IS NULL AND NOT i.list
 UNION ALL
 -- the list's status: the last step's cursor answer, ended when no candidate lies beyond the last decided position
 SELECT l.cursor_ok,CASE WHEN o.open THEN '{READ}'::text[] ELSE '{}' END,NOT EXISTS(SELECT FROM candidate c WHERE c.pos>l.hi),l.found,o.name
 FROM list_order o LEFT JOIN LATERAL (SELECT * FROM chunk w WHERE w.id IS NULL ORDER BY w.k DESC LIMIT 1) l ON true
 UNION ALL SELECT true,'{}',true,0,NULL FROM input i WHERE i.list AND NOT EXISTS(SELECT FROM list_order)
), total AS MATERIALIZED (
 -- the holder's total: every candidate's listing verdict by the same rule as the chunks, in one call made only for a holder
 SELECT CASE WHEN o.holder THEN (SELECT count(DISTINCT v.target) FROM public.authz_evaluate(ARRAY(SELECT ROW(c.id,p.privilege)::public.authz_demand
   FROM candidate c CROSS JOIN (VALUES ('READ'::public.authz_privilege),('READ_META')) p(privilege)),false) v(target,privilege,allowed,proofs)
  WHERE v.allowed AND (v.privilege='READ' OR o.meta_ok)) END::bigint AS total
 FROM list_order o
), listed AS MATERIALIZED (
 SELECT l.rank,l.id,l.link,l.held,l.pinned,l.sort_order,l.settings,l.pr_c,l.stored_profile,l.etype,l.handle,
  l.created_at,l.vis FROM (
  SELECT w.rank,w.id,w.link,w.held,NULL::boolean AS pinned,NULL::integer AS sort_order,
   NULL::jsonb AS settings,NULL::boolean AS pr_c,NULL::profile AS stored_profile,
   NULL::public.authz_entity_type AS etype,NULL::text AS handle,NULL::timestamptz AS created_at,NULL::text AS vis
  FROM walk w WHERE w.rank>0
  UNION ALL
  SELECT p.rank,c.id,c.link,p.held,c.pinned,c.sort_order,c.settings,c.pr_c,c.stored_profile,
   c.etype,c.handle,c.created_at,c.vis
  FROM (SELECT row_number() OVER (ORDER BY c.pos) AS rank,c.id,c.pos,c.held FROM chunk c,input i,status s
   WHERE c.listed AND c.id IS DISTINCT FROM i.after AND s.cursor_valid AND s.order_name IS NOT NULL
   ORDER BY c.pos LIMIT (SELECT i.first+1 FROM input i)) p JOIN candidate c ON c.id=p.id AND c.pos=p.pos
  UNION ALL
  -- rows read by id (the template reads' page): their own verdicts decide their fields, never a walk's
  SELECT x.n,x.id,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL FROM input i,unnest(i.ids) WITH ORDINALITY x(id,n)) l,input i
 WHERE l.rank<=i.first+1
 UNION ALL
 -- a walked spaces post the reader may READ admits its selected spaces with the page rows, unranked, before
 -- the one face pass: AUTO the live host's direct children, CUSTOM its item references to live spaces (ReadPostFace keeps
 -- order, account and READ). Each distinct host or post is read by key once; a space the walk holds is not added again.
 SELECT DISTINCT ON (t.id) NULL::bigint,t.id,t.parent_id,NULL::public.authz_privilege[],NULL::boolean,NULL::integer,NULL::jsonb,
  NULL::boolean,NULL::profile,t.entity_type,t.handle,t.created_at,NULL::text
 FROM (SELECT DISTINCT w.link AS host,CASE WHEN p.mode='custom' THEN w.id END AS post FROM walk w
  CROSS JOIN LATERAL (SELECT COALESCE(p.settings#>>'{selection,mode}','auto') AS mode FROM post p
   WHERE p.id=w.id AND p.content_kind='spaces' OFFSET 0) p
  WHERE (SELECT i.spaces_content FROM input i) AND w.rank>0 AND 'READ'=ANY(w.held)) s
 CROSS JOIN LATERAL (SELECT FROM entity h WHERE h.id=s.host AND h.entity_type='space' AND h.authoring_scope_id IS NULL OFFSET 0) h
 CROSS JOIN LATERAL (SELECT c.id,c.parent_id,c.entity_type,c.handle,c.created_at FROM entity c
   WHERE s.post IS NULL AND c.parent_id=s.host AND c.entity_type='space' AND c.id<>c.parent_id
  UNION ALL
  SELECT c.id,c.parent_id,c.entity_type,c.handle,c.created_at FROM entity_reference x
   CROSS JOIN LATERAL (SELECT c.* FROM entity c WHERE c.id=x.target_entity_id AND c.entity_type='space'
    AND c.authoring_scope_id IS NULL OFFSET 0) c
   WHERE x.owner_entity_id=s.post AND x.role='item') t
 WHERE t.id<>ALL(ARRAY(SELECT w.id FROM walk w WHERE w.rank>0))
), page_carrier AS MATERIALIZED (
 -- List rows already carry the columns, and the walk and id arms read only their own entity keys.
 SELECT l.rank AS o,l.id,CASE WHEN l.etype IS NULL THEN e.parent_id ELSE l.link END AS link,COALESCE(l.link,e.parent_id) AS out_link,l.held,
  COALESCE(l.etype,e.entity_type) AS entity_type,COALESCE(l.handle,e.handle) AS handle,COALESCE(l.created_at,e.created_at) AS created_at,
  l.pinned IS NOT NULL AS sp_c,l.pinned,l.sort_order,l.settings,COALESCE(l.pr_c,false) AS pr_c,l.stored_profile,l.vis,e.created_by
 FROM listed l LEFT JOIN LATERAL (SELECT e.parent_id,e.entity_type,e.handle,e.created_at,e.created_by FROM entity e WHERE l.etype IS NULL AND e.id=l.id OFFSET 0) e ON true
), page_declaration AS MATERIALIZED (
 -- Read each present type by key. Face rules downstream reuse these same declarations.
 SELECT cfg.* FROM (SELECT DISTINCT p.entity_type FROM page_carrier p) t
 CROSS JOIN LATERAL (-- Seek the requested type once. An equality scan can otherwise re-read the tiny registry for every distinct type. A face
-- read's declaration rows carry only the columns it reads (declaration_columns).
SELECT c.* FROM (SELECT c.entity_type,c.is_actor,c.options,c.requires_profile,c.read_meta_fields,c.read_projection,c.read_can_rules,
 c.read_field_privileges,c.platform_read_fields,c.read_reference_privileges
 FROM entity_type_config c WHERE c.entity_type>=t.entity_type
 ORDER BY c.entity_type LIMIT 1) c WHERE c.entity_type=t.entity_type
) cfg
), base AS MATERIALIZED (
 SELECT p.* FROM page_carrier p JOIN page_declaration cfg ON cfg.entity_type=p.entity_type
 WHERE cfg.read_meta_fields IS NOT NULL OR (SELECT meta_only FROM input) AND NOT cfg.is_actor
  -- The selected GenericNode.privileges face adds only the addressed non-actor root or its direct knowledge-base child.
  OR NOT cfg.is_actor AND (
    p.id=sqlc.narg(root)::uuid OR (p.entity_type='knowledge_base' AND p.link=sqlc.narg(root)::uuid))
    AND 'privileges'=ANY(sqlc.arg(fields)::text[]) AND 'can.privileges'=ANY(sqlc.arg(can)::text[])
), lead AS MATERIALIZED (
 -- the page spaces' live lead credentials, read once for the lead references and each card's lead ids
 SELECT c.resource_id,c.actor_id FROM (SELECT c.resource_id,c.actor_id FROM credential c
   WHERE c.resource_id=ANY(ARRAY(SELECT p.id FROM base p)) AND c.role::public.authz_relation='lead'
    AND (c.expires_at IS NULL OR c.expires_at>now()) OFFSET 0) c
 -- each selection gate is decided once for the statement (a one-time filter), never joined per row
 WHERE (SELECT x.leads FROM input x)
), base_keys AS MATERIALIZED (
 -- the page rows' keys as one array for the statement
 SELECT ARRAY(SELECT b.id FROM base b) AS ids
), reference_roles AS MATERIALIZED (
 -- Keep the requested role keys and policy together for all owners: one row per role.
 SELECT r.name,r.allowed_entity_types AS allowed,r.options->'selected_reference' AS projection,
  ARRAY(SELECT jsonb_array_elements_text(r.options->'target_types')) AS targets
 FROM input i CROSS JOIN LATERAL (
  SELECT r.name,r.allowed_entity_types,r.options FROM attribute_type r
  WHERE r.namespace='entity_reference.role' AND r.name=ANY(i.fields::text[]) OFFSET 0
 ) r
), stored_edges AS MATERIALIZED (
 SELECT p.id,r.role,r.target_entity_id,d.projection,d.targets
 FROM base p CROSS JOIN LATERAL (SELECT r.role,r.target_entity_id FROM entity_reference r
  WHERE r.owner_entity_id=p.id AND r.role=ANY(ARRAY(SELECT d.name FROM reference_roles d)) OFFSET 0) r
 JOIN (SELECT DISTINCT d.name,d.allowed,d.projection,d.targets FROM reference_roles d) d ON d.name=r.role
 WHERE cardinality(d.allowed)=0 OR p.entity_type=ANY(d.allowed)
), stored_targets AS MATERIALIZED (
 -- Multiple owners can refer to the same target, such as a hosted space's account.
 SELECT t.id,t.parent_id,t.entity_type
 FROM (SELECT DISTINCT r.target_entity_id FROM stored_edges r) r
 CROSS JOIN LATERAL (SELECT t.id,t.parent_id,t.entity_type FROM entity t WHERE t.id=r.target_entity_id OFFSET 0) t
), stored_references AS MATERIALIZED (
 SELECT r.id,r.role,r.target_entity_id AS target,t.parent_id AS target_parent,t.entity_type AS target_type,r.projection
 FROM stored_edges r JOIN (SELECT DISTINCT t.id,t.parent_id,t.entity_type FROM stored_targets t) t ON t.id=r.target_entity_id
 WHERE cardinality(r.targets)=0 OR t.entity_type::text=ANY(r.targets)
), host_of AS MATERIALIZED (
 -- Space.host is the owner of the hosting account.
 SELECT r.id,r.target_parent AS host FROM stored_references r WHERE r.role='host'
), collection_parent AS MATERIALIZED (
 -- the page's boards, by key; the request's read privilege is read once for them all, never once per page row
 SELECT p.id,p.entity_type,p.content_kind,p.sort_order,p.stage_id,p.published_by
 FROM base h
 CROSS JOIN LATERAL (SELECT p.id,p.entity_type,p.content_kind,p.sort_order,p.stage_id,p.published_by
  FROM post p WHERE h.entity_type=p.entity_type AND p.id=h.id
   AND p.content_kind::text=ANY(sqlc.narg(child_owner_kinds)::text[]) OFFSET 0) p
 WHERE cardinality(sqlc.narg(child_owner_kinds)::text[])>0 AND (h.held IS NULL OR (SELECT i.read_privilege FROM input i)=ANY(h.held))
), collection_child AS MATERIALIZED (
 -- Selected board roots are page rows. Their direct child posts have no outer page cursor.
 SELECT o.id AS owner,e.id,e.entity_type,e.parent_id,e.handle,e.created_at,e.created_by
 FROM collection_parent o CROSS JOIN LATERAL (
  SELECT e.id,e.entity_type,e.parent_id,e.handle,e.created_at,e.created_by
  FROM entity e WHERE e.entity_type=o.entity_type AND e.parent_id=o.id OFFSET 0
 ) e
), curated_ref AS MATERIALIZED (
 -- a page space's curated references: its entity_reference rows of every role a caller may write,
 -- read once when curated is selected; each target is answered by its own verdict (refs)
 SELECT r.owner_entity_id AS id,r.target_entity_id AS target,r.role,r.sort_order
 FROM input i,base p JOIN entity_reference r ON r.owner_entity_id=p.id
  JOIN attribute_type t ON t.namespace=r.role_namespace AND t.name=r.role
 WHERE 'curated'=ANY(i.fields) AND p.entity_type='space' AND COALESCE(t.options#>>'{privileges,write}','')<>'internal'
), template_page AS MATERIALIZED (
 -- the page's templates with their kinds, one set
 SELECT p.id,t.kind FROM base p CROSS JOIN input i
 CROSS JOIN LATERAL (SELECT t.kind FROM template t WHERE t.id=p.id OFFSET 0) t
 WHERE i.fields&&'{body,kind}'::public.authz_read_field[] AND p.entity_type='template'
), template_root AS MATERIALIZED (
 -- the declared body root types of the page's template kinds, read by key once and reused for every template
 SELECT array_agg(k.kind) AS kinds,array_agg(k.body_root_type) AS roots FROM template_kind k
 WHERE k.kind=ANY(ARRAY(SELECT r.kind FROM template_page r)) AND (SELECT 'body'=ANY(x.fields) FROM input x)
), template_child AS MATERIALIZED (
 -- A selected body is the catalogue node's containment child of the declared root type.
 SELECT r.id AS owner,r.kind,c.id,c.entity_type,c.parent_id,c.handle,c.created_at,c.created_by
 FROM template_page r
 LEFT JOIN LATERAL (SELECT c.id,c.entity_type,c.parent_id,c.handle,c.created_at,c.created_by FROM entity c
  WHERE c.entity_type=((SELECT x.roots FROM template_root x))[array_position((SELECT x.kinds FROM template_root x),r.kind)]
  AND c.parent_id=r.id AND c.id<>r.id ORDER BY c.id LIMIT 1) c ON true
), structural_targets AS MATERIALIZED (
 SELECT e.id,e.entity_type,e.parent_id,e.handle,e.created_at,e.created_by,r.curated
 FROM (SELECT p.link AS id,false AS curated FROM base p,input i WHERE p.entity_type='template' AND 'scope'=ANY(i.fields)
  UNION SELECT c.target,true FROM curated_ref c) r
 CROSS JOIN LATERAL (SELECT e.id,e.entity_type,e.parent_id,e.handle,e.created_at,e.created_by
  FROM entity e WHERE e.id=r.id OFFSET 0) e
), structural_declaration AS MATERIALIZED (
 SELECT c.* FROM page_declaration c
 UNION ALL
 SELECT cfg.* FROM (SELECT DISTINCT r.entity_type FROM structural_targets r WHERE r.curated) k
 CROSS JOIN LATERAL (-- Seek the requested type once. An equality scan can otherwise re-read the tiny registry for every distinct type. A face
-- read's declaration rows carry only the columns it reads (declaration_columns).
SELECT c.* FROM (SELECT c.entity_type,c.is_actor,c.options,c.requires_profile,c.read_meta_fields,c.read_projection,c.read_can_rules,
 c.read_field_privileges,c.platform_read_fields,c.read_reference_privileges
 FROM entity_type_config c WHERE c.entity_type>=k.entity_type
 ORDER BY c.entity_type LIMIT 1) c WHERE c.entity_type=k.entity_type
) cfg
 WHERE NOT EXISTS(SELECT FROM page_declaration d WHERE d.entity_type=k.entity_type)
), structural_refs AS MATERIALIZED (
 SELECT c.id,c.ref,c.entity_type,c.parent_id AS link,c.handle,c.created_at,c.created_by
 FROM (
  SELECT c.id,'ref'::text AS ref,c.entity_type,c.parent_id,c.handle,c.created_at,c.created_by
  FROM template_child c WHERE c.id IS NOT NULL
  UNION ALL
  SELECT c.id,'child',c.entity_type,c.parent_id,c.handle,c.created_at,c.created_by
  FROM collection_child c WHERE sqlc.arg(child_faces)::boolean
 ) c WHERE c.id<>ALL((SELECT k.ids FROM base_keys k)::uuid[])
 UNION ALL
 SELECT e.id,CASE WHEN cfg.is_actor THEN 'actor' ELSE 'ref' END,
  e.entity_type,e.parent_id,e.handle,e.created_at,e.created_by
 FROM structural_targets e LEFT JOIN structural_declaration cfg ON e.curated AND cfg.entity_type=e.entity_type
), reference_owners AS MATERIALIZED (
 -- The page roots and its selected structural faces share the same stored-reference carriers.
 SELECT p.id,p.entity_type,p.created_by FROM base p
 UNION ALL
 SELECT r.id,r.entity_type,r.created_by FROM structural_refs r
 WHERE r.ref<>'actor'
), reference_declaration AS MATERIALIZED (
 SELECT c.* FROM structural_declaration c
 UNION ALL
 SELECT c.* FROM (SELECT o.entity_type FROM reference_owners o
  UNION SELECT r.target_type FROM stored_references r) k
 CROSS JOIN LATERAL (-- Seek the requested type once. An equality scan can otherwise re-read the tiny registry for every distinct type. A face
-- read's declaration rows carry only the columns it reads (declaration_columns).
SELECT c.* FROM (SELECT c.entity_type,c.is_actor,c.options,c.requires_profile,c.read_meta_fields,c.read_projection,c.read_can_rules,
 c.read_field_privileges,c.platform_read_fields,c.read_reference_privileges
 FROM entity_type_config c WHERE c.entity_type>=k.entity_type
 ORDER BY c.entity_type LIMIT 1) c WHERE c.entity_type=k.entity_type
) c
 WHERE NOT EXISTS(SELECT FROM structural_declaration p WHERE p.entity_type=k.entity_type)
), reference_slots AS MATERIALIZED (
 SELECT b.entity_type,b.field,b.table_name,b.column_name
 FROM ROWS FROM (unnest(sqlc.narg(ref_owner_types)::text[]::public.authz_entity_type[]),
  unnest(sqlc.narg(ref_fields)::text[]::public.authz_read_field[]),unnest(sqlc.narg(ref_tables)::text[]),
  unnest(sqlc.narg(ref_columns)::text[])) b(entity_type,field,table_name,column_name)
), reference_privileges AS MATERIALIZED (
 -- Expand the selected owners' live tiers once per type, then match the requested physical slots.
 SELECT c.entity_type,unnest(c.read_reference_privileges) AS rule FROM reference_declaration c
 WHERE c.entity_type=ANY(ARRAY(SELECT DISTINCT b.entity_type FROM reference_slots b))
), self_reference_bindings AS MATERIALIZED (
 SELECT b.entity_type,b.field,b.table_name,b.column_name,(p.rule).privilege AS privilege
 FROM reference_slots b JOIN reference_privileges p ON p.entity_type=b.entity_type AND (p.rule).field=b.field
 WHERE (p.rule).privilege IS NOT NULL
), stored_posts AS MATERIALIZED (
 -- The same keyed post row supplies both the FK slot and selected page fields.
 SELECT po.id,po.content_kind::text AS content_kind,po.sort_order,po.stage_id,po.published_by,ch.value AS stage_name
 FROM (
  SELECT id,content_kind,sort_order,stage_id,published_by FROM collection_parent
  UNION ALL
  SELECT po.id,po.content_kind,po.sort_order,po.stage_id,po.published_by FROM (
   -- the request's want and the post bindings are read once, and the collection parents are one hashed set
   SELECT p.id FROM reference_owners p WHERE p.entity_type='post'
    AND ((SELECT w.post FROM want w) OR EXISTS(SELECT FROM self_reference_bindings b WHERE b.entity_type='post' AND b.table_name='post'))
   UNION SELECT c.id FROM collection_child c
  ) k CROSS JOIN LATERAL (
   SELECT po.id,po.content_kind,po.sort_order,po.stage_id,po.published_by FROM post po
   WHERE po.id=k.id OFFSET 0
  ) po WHERE k.id NOT IN (SELECT p.id FROM collection_parent p)
 ) po LEFT JOIN LATERAL (SELECT c.value FROM choice c WHERE c.id=po.stage_id
  AND (SELECT 'stage'=ANY(i.fields) FROM input i) OFFSET 0) ch ON true
), target_field_rules AS MATERIALIZED (
 SELECT t.entity_type,unnest(t.read_field_privileges) AS rule FROM reference_declaration t
 WHERE t.entity_type IN (SELECT r.target_type FROM stored_references r)
), reference_keys(owner,field,target,privilege,is_actor) AS (
 SELECT CASE r.projection->>'owner' WHEN 'target_parent' THEN r.target_parent WHEN 'source' THEN r.id END,
  r.projection->>'field',r.target,(gate.rule).privilege,cfg.is_actor
 FROM input i,stored_references r
 JOIN reference_declaration cfg ON cfg.entity_type=r.target_type
 LEFT JOIN target_field_rules gate ON gate.entity_type=r.target_type AND (gate.rule).field::text=r.projection->>'target_field'
 WHERE r.projection->>'path'=ANY(COALESCE(i.reference_paths,'{}')||i.fields::text[]||COALESCE(i.actor_fields::text[],'{}'))
 UNION ALL
 SELECT p.id,b.field::text,
  CASE WHEN (b.table_name,b.column_name)=('entity','created_by') THEN COALESCE(p.created_by,e.created_by)
   WHEN (b.table_name,b.column_name)=('post','published_by')
    THEN pp.published_by END,b.privilege,true
 FROM self_reference_bindings b JOIN reference_owners p ON p.entity_type=b.entity_type
 -- a post owner's publisher from the stored posts already read, joined by key
 LEFT JOIN (SELECT DISTINCT s.id,s.published_by FROM stored_posts s) pp ON pp.id=p.id AND (b.table_name,b.column_name)=('post','published_by')
 LEFT JOIN LATERAL (SELECT e.created_by FROM entity e
  WHERE e.id=p.id AND p.created_by IS NULL AND (b.table_name,b.column_name)=('entity','created_by') OFFSET 0) e ON true
 UNION ALL
 -- one keyed comments target for Post.room and the declared can.comment operand on any owner type.
 SELECT p.id,'room',r.id,CASE WHEN sqlc.arg(comment_rooms)::boolean THEN i.read_privilege END,false
 FROM input i,reference_owners p CROSS JOIN LATERAL (
  SELECT e.id FROM entity e CROSS JOIN LATERAL (
   SELECT r.id FROM room r WHERE r.id=e.id AND r.kind='comments' OFFSET 0
  ) r WHERE e.parent_id=p.id ORDER BY e.id LIMIT 1
 ) r
 WHERE sqlc.arg(comment_rooms)::boolean OR 'comment'=ANY(i.can)
), selected_reference AS MATERIALIZED (
 SELECT DISTINCT k.owner,k.field,k.target,k.privilege,k.is_actor FROM reference_keys k WHERE k.owner IS NOT NULL
), actor_row AS MATERIALIZED (
 -- the actor faces: the page's leads and hosts, a listed actor and an explicit id (the viewer, the Matrix profiles)
 SELECT x.id,e.entity_type,e.parent_id AS link,e.handle,e.created_at FROM input i
 CROSS JOIN LATERAL (SELECT l.actor_id AS id FROM lead l UNION SELECT h.host FROM host_of h
   UNION SELECT l.id FROM listed l WHERE l.id<>ALL((SELECT k.ids FROM base_keys k)::uuid[]) UNION SELECT unnest(i.actors)
   UNION SELECT r.target FROM selected_reference r WHERE r.is_actor
   -- a pack template's provider: the owner of the account hosting its pack (the library card's provider)
   UNION SELECT a.parent_id FROM base p
    CROSS JOIN LATERAL (SELECT pk.parent_id FROM entity pk WHERE pk.id=p.link AND pk.entity_type='innovation_pack' OFFSET 0) pk
    CROSS JOIN LATERAL (SELECT a.parent_id FROM entity a WHERE a.id=pk.parent_id AND a.entity_type='account' OFFSET 0) a
    WHERE p.entity_type='template' AND 'provider'=ANY(i.fields)) x(id)
  CROSS JOIN LATERAL (SELECT e.entity_type,e.parent_id,e.handle,e.created_at FROM entity e WHERE e.id=x.id OFFSET 0) e
 WHERE (SELECT x.actor_fields IS NOT NULL FROM input x)
), actor_types AS MATERIALIZED (
 SELECT DISTINCT a.entity_type FROM actor_row a
), actor_declaration AS MATERIALIZED (
 SELECT c.* FROM reference_declaration c WHERE c.is_actor AND c.entity_type=ANY(ARRAY(SELECT k.entity_type FROM actor_types k))
 UNION ALL
 SELECT c.* FROM actor_types k CROSS JOIN LATERAL (-- Seek the requested type once. An equality scan can otherwise re-read the tiny registry for every distinct type. A face
-- read's declaration rows carry only the columns it reads (declaration_columns).
SELECT c.* FROM (SELECT c.entity_type,c.is_actor,c.options,c.requires_profile,c.read_meta_fields,c.read_projection,c.read_can_rules,
 c.read_field_privileges,c.platform_read_fields,c.read_reference_privileges
 FROM entity_type_config c WHERE c.entity_type>=k.entity_type
 ORDER BY c.entity_type LIMIT 1) c WHERE c.entity_type=k.entity_type
) c
 WHERE c.is_actor AND NOT EXISTS(SELECT FROM reference_declaration r WHERE r.entity_type=k.entity_type)
), actor_set AS MATERIALIZED (
 SELECT a.* FROM actor_row a JOIN actor_declaration c USING (entity_type)
), actor_attribute_bindings AS MATERIALIZED (
 SELECT cfg.entity_type,unnest((cfg.read_projection).entity_attribute_bindings) AS binding
 FROM actor_declaration cfg
 WHERE cfg.entity_type IN (SELECT a.entity_type FROM actor_set a)
), bound_field AS MATERIALIZED (
 -- Attribute bindings and privileges are shared by all selected actors of the same type. Only the bindings the requested
 -- fields match read their attribute type: the fenced match keeps that order whatever the statistics (#62).
 SELECT b.entity_type,b.field,t.read_privilege,cardinality(t.allowed_entity_types)=0 OR b.entity_type=ANY(t.allowed_entity_types) AS allowed_type
 FROM (SELECT b.entity_type,b.binding,f.field FROM actor_attribute_bindings b
  JOIN (SELECT unnest(i.actor_fields) AS field FROM input i) f
   ON f.field::text=array_to_string((b.binding).field_path,'.') OR f.field::text LIKE array_to_string((b.binding).field_path,'.')||'.%'
  OFFSET 0) b
 CROSS JOIN LATERAL (SELECT t.read_privilege,t.allowed_entity_types FROM attribute_type t WHERE t.id=(b.binding).attribute_type_id OFFSET 0) t
), home_reference_rules AS MATERIALIZED (
 -- Expand the declared reference slots and privileges once per type.
 SELECT cfg.entity_type,unnest((cfg.read_projection).reference_bindings) AS ref
 FROM actor_declaration cfg
 WHERE cfg.entity_type IN (SELECT a.entity_type FROM actor_set a)
), home_reference_privileges AS MATERIALIZED (
 SELECT cfg.entity_type,unnest(cfg.read_reference_privileges) AS rule
 FROM actor_declaration cfg WHERE cfg.entity_type=ANY(ARRAY(SELECT r.entity_type FROM home_reference_rules r))
), home_binding AS MATERIALIZED (
 -- A reference inside an attribute (settings.home_space.id) carries its declared target privilege.
 SELECT ref.entity_type,(ref.ref).field AS field,(ref.ref).field_path AS field_path,
  (b.binding).field_path AS binding_path,(b.binding).attribute_type_id AS attribute_type_id,
  (rp.rule).control::text AS control,(rp.rule).privilege AS privilege
 FROM input i,home_reference_rules ref
 JOIN actor_attribute_bindings b ON b.entity_type=ref.entity_type
  AND (ref.ref).field_path[1:cardinality((b.binding).field_path)]=(b.binding).field_path
  AND cardinality((ref.ref).field_path)>cardinality((b.binding).field_path)
 LEFT JOIN home_reference_privileges rp ON rp.entity_type=ref.entity_type AND (rp.rule).field=(ref.ref).field
 WHERE ((ref.ref).field=ANY(i.actor_fields) OR array_to_string((b.binding).field_path,'.')=ANY(i.actor_fields::text[]))
  AND (SELECT EXISTS(SELECT FROM bound_field WHERE read_privilege IS NOT NULL AND allowed_type))
), home AS MATERIALIZED (
 -- each actor's selected references: its leaf, target and declared target privilege; a leaf whose target the requester may
 -- not read is never answered (masked_leaves)
 SELECT a.id AS owner,hb.field,array_to_string(hb.field_path[cardinality(hb.binding_path)+1:],'.') AS leaf,
  (v.value#>>hb.field_path[cardinality(hb.binding_path)+1:]::text[])::uuid AS id,hb.control,hb.privilege
 FROM actor_set a JOIN home_binding hb ON hb.entity_type=a.entity_type
  JOIN entity_attribute v ON v.entity_id=a.id AND v.attribute_type_id=hb.attribute_type_id
 WHERE (SELECT EXISTS(SELECT FROM home_binding))
), up(id,link,space,entity_type) AS (
 -- every distinct entity above the page's spaces, read once however many rows and parents share it
 SELECT e.id,e.parent_id,e.entity_type='space',e.entity_type FROM (SELECT b.link AS id FROM base b
  UNION SELECT h.id FROM home h WHERE h.id IS NOT NULL) x CROSS JOIN LATERAL (SELECT e.* FROM entity e WHERE e.id=x.id OFFSET 0) e
 UNION
 SELECT e.id,e.parent_id,e.entity_type='space',e.entity_type FROM up u CROSS JOIN LATERAL (SELECT e.* FROM entity e WHERE e.id=u.link OFFSET 0) e
 WHERE u.link<>u.id
), chain(id,space,root,spaces,nearest) AS (
 -- carried down from the top (parent_id = id), never climbed per row: each entity's topmost space and its count of spaces
 SELECT u.id,u.space,CASE WHEN u.space THEN u.id END,u.space::integer,CASE WHEN u.space THEN u.id END
 FROM up u WHERE u.link=u.id
 UNION ALL
 SELECT u.id,u.space,COALESCE(c.root,CASE WHEN u.space THEN u.id END),c.spaces+u.space::integer,
  CASE WHEN u.space THEN u.id ELSE c.nearest END
 -- each recursive step joins only its own children among the already selected edges
 FROM chain c JOIN (SELECT DISTINCT u.id,u.link,u.space FROM up u WHERE u.id<>u.link) u ON u.link=c.id
), shown AS MATERIALIZED (
 -- a row's root is the topmost space above it (itself without one), its depth the spaces above it
 SELECT b.o,b.id,b.link,b.out_link,b.held,COALESCE(c.root,b.id) AS root,COALESCE(c.spaces,0) AS depth,b.entity_type,b.handle,b.created_at,
  b.sp_c,b.pinned,b.sort_order,b.settings,b.pr_c,b.stored_profile,CASE WHEN c.root IS NULL THEN b.vis END AS vis
 FROM base b LEFT JOIN chain c ON c.id=b.link
), refs AS MATERIALIZED (
 -- An actor or ancestor uses its own verdict, alongside the already gathered structural faces.
 SELECT a.id,'actor'::text AS ref,a.entity_type,a.link,a.handle,a.created_at FROM actor_set a
 UNION
 SELECT r.id,r.ref,e.entity_type,e.parent_id AS link,e.handle,e.created_at FROM (
  -- Selected object targets are unranked faces. Reuse a target already on the page.
  SELECT x.target AS id,'room_ref'::text AS ref FROM selected_reference x
  WHERE x.field='room' AND x.privilege IS NOT NULL AND x.target<>ALL(ARRAY(SELECT f.id FROM shown f))
  UNION
  -- A selected home or ancestor already listed uses its page rank and face: selected parents are every entity of the
  -- chain below the self-parented platform, whatever its type; a url composes over its spaces.
  SELECT c.id,'parent' FROM input i,chain c
  WHERE (i.parents AND c.id<>i.platform OR c.space AND 'url'=ANY(i.fields) OR c.id IN (SELECT h.id FROM home h))
   AND NOT EXISTS(SELECT FROM shown x WHERE x.id=c.id)) r
 CROSS JOIN LATERAL (SELECT e.id,e.entity_type,e.parent_id,e.handle,e.created_at FROM entity e WHERE e.id=r.id OFFSET 0) e
 UNION
 SELECT r.id,r.ref,r.entity_type,r.link,r.handle,r.created_at FROM structural_refs r
), face_types AS MATERIALIZED (
 -- Share the distinct type/face keys between the selected leaf and metadata demands.
 SELECT k.entity_type,k.actor,bool_or(k.page) AS page,bool_or(NOT k.page) AS reference
 FROM (SELECT p.entity_type,false AS actor,true AS page FROM shown p
       UNION ALL SELECT r.entity_type,r.ref='actor',false FROM refs r) k
 GROUP BY k.entity_type,k.actor
), face_declaration AS MATERIALIZED (
 SELECT c.* FROM reference_declaration c
 UNION ALL
 SELECT c.* FROM actor_declaration c WHERE NOT EXISTS(SELECT FROM reference_declaration r WHERE r.entity_type=c.entity_type)
 UNION ALL
 SELECT cfg.* FROM (SELECT DISTINCT k.entity_type FROM face_types k
  WHERE NOT EXISTS(SELECT FROM reference_declaration c WHERE c.entity_type=k.entity_type)
   AND NOT EXISTS(SELECT FROM actor_declaration a WHERE a.entity_type=k.entity_type)) t
 CROSS JOIN LATERAL (-- Seek the requested type once. An equality scan can otherwise re-read the tiny registry for every distinct type. A face
-- read's declaration rows carry only the columns it reads (declaration_columns).
SELECT c.* FROM (SELECT c.entity_type,c.is_actor,c.options,c.requires_profile,c.read_meta_fields,c.read_projection,c.read_can_rules,
 c.read_field_privileges,c.platform_read_fields,c.read_reference_privileges
 FROM entity_type_config c WHERE c.entity_type>=t.entity_type
 ORDER BY c.entity_type LIMIT 1) c WHERE c.entity_type=t.entity_type
) cfg
), selected_can_rules AS MATERIALIZED (
 -- Match only requested rules before expanding their operands.
 SELECT c.entity_type,c.rule,
  'Node'=ANY((c.rule).contexts) AND (c.rule).name::text=ANY(i.can) AS node_selected,
  'Actor'=ANY((c.rule).contexts) AND (c.rule).name::text=ANY(i.actor_fields::text[]) AS actor_selected
 FROM input i,(SELECT d.entity_type,unnest(d.read_can_rules) AS rule FROM face_declaration d) c
 WHERE c.entity_type IN (SELECT k.entity_type FROM face_types k WHERE NOT k.actor OR i.actor_fields IS NOT NULL)
  AND (('Node'=ANY((c.rule).contexts) AND (c.rule).name::text=ANY(i.can))
   OR ('Actor'=ANY((c.rule).contexts) AND (c.rule).name::text=ANY(i.actor_fields::text[])))
), type_rule AS MATERIALIZED (
 SELECT m.entity_type,(m.rule).name AS name,COALESCE((m.required).resource,'self') AS resource,
  COALESCE((m.required).privilege,m.optional) AS privilege,(m.required).privilege IS NULL AS any_of,m.node_selected,m.actor_selected
 FROM (SELECT r.*,unnest(CASE WHEN (r.required).resource IS NULL AND cardinality((r.rule).any_of)>0
  THEN (r.rule).any_of ELSE ARRAY[NULL::public.authz_privilege] END) AS optional
 FROM (SELECT r.*,unnest(CASE WHEN cardinality((r.rule).all_of)>0 THEN (r.rule).all_of
  ELSE ARRAY[NULL::public.authz_read_can_operand] END) AS required FROM selected_can_rules r) r) m
), read_field_type AS MATERIALIZED (
 -- Expand each type's declarations before joining them to its node and actor faces.
 SELECT k.entity_type,k.actor,(f.rule).field AS field,(f.rule).privilege AS privilege,(f.rule).field=ANY(f.platform_read_fields) AS platform_scoped,
  k.page AND (f.rule).privilege NOT IN ('READ','READ_META') AND (f.rule).field=ANY(i.fields) AS page,
  k.reference AND ((f.rule).field=ANY(CASE WHEN k.actor THEN i.actor_fields ELSE i.fields END)
   OR split_part((f.rule).field::text,'.',1)=ANY((CASE WHEN k.actor THEN i.actor_fields ELSE i.fields END)::text[])) AS reference
 FROM input i,face_types k JOIN (
  SELECT cfg.entity_type,cfg.platform_read_fields,unnest(cfg.read_field_privileges) AS rule
  FROM face_declaration cfg
 ) f ON f.entity_type=k.entity_type
), meta_field AS MATERIALIZED (
 SELECT false AS actor,f.field::text FROM input i CROSS JOIN unnest(i.fields) f(field)
 WHERE f.field='links' OR 'about'=ANY(i.fields)
 UNION
 SELECT true,f.field::text FROM input i CROSS JOIN unnest(i.actor_fields) f(field)
 WHERE f.field='links' OR 'about'=ANY(i.actor_fields)
), meta_tier AS MATERIALIZED (
 SELECT DISTINCT k.entity_type,k.actor,t.privilege::public.authz_privilege AS privilege
 FROM (SELECT DISTINCT x.entity_type,x.actor FROM face_types x) k JOIN meta_field f USING (actor)
 CROSS JOIN input i CROSS JOIN JSON_TABLE(i.meta_tiers->k.entity_type::text->f.field,
  '$[*]' COLUMNS(privilege text PATH '$')) t
 WHERE f.field<>'links' OR i.meta_link_tiers ? k.entity_type::text
), operand AS MATERIALIZED (
 SELECT p.id,r.name,r.resource,r.privilege,
  -- the read resources as db/seed/types/vocab-authz_read_resource.tsv defines them: source is the owner and destination the
  -- furthest space. The containing space and the comments room are optional; responses are decided on the post itself.
  CASE r.resource WHEN 'self' THEN p.id WHEN 'source' THEN p.id WHEN 'root' THEN p.root WHEN 'destination' THEN p.root
   WHEN 'space' THEN public.entity_space(p.id) WHEN 'responses' THEN p.id WHEN 'platform' THEN i.platform
   WHEN 'comments' THEN cr.targets[array_position(cr.owners,p.id)]
  END AS target,r.any_of
 FROM input i,(SELECT s.id,s.root,s.entity_type,false AS actor FROM shown s
  UNION ALL SELECT f.id,COALESCE(c.root,parent.root),f.entity_type,f.ref='actor' FROM refs f LEFT JOIN chain c ON c.id=f.id
  LEFT JOIN shown parent ON f.ref='child' AND parent.id=f.link
  WHERE NOT EXISTS(SELECT FROM shown s WHERE s.id=f.id)) p JOIN type_rule r ON r.entity_type=p.entity_type
  AND CASE WHEN p.actor THEN r.actor_selected ELSE r.node_selected END
 -- the comments rooms, read once per statement as owner and target arrays, never scanned per operand row
 CROSS JOIN (SELECT array_agg(x.owner) AS owners,array_agg(x.target) AS targets FROM selected_reference x WHERE x.field='room') cr
), demand AS (
 SELECT o.target,o.privilege FROM operand o WHERE o.target IS NOT NULL AND o.privilege IS NOT NULL
  AND NOT (o.target=o.id AND o.privilege IN ('READ','READ_META'))
 UNION SELECT CASE WHEN f.platform_scoped THEN i.platform ELSE p.id END,f.privilege
 FROM shown p JOIN read_field_type f ON f.entity_type=p.entity_type AND f.page CROSS JOIN input i
 UNION SELECT r.id,unnest(CASE WHEN r.ref='actor' AND 'privileges'=ANY(sqlc.narg(actor_fields)::text[])
  OR r.entity_type='post' AND 'post.can.privileges'=ANY(sqlc.arg(can)::text[])
  THEN enum_range(NULL::public.authz_privilege) ELSE '{READ,READ_META}'::public.authz_privilege[] END)
 FROM refs r WHERE r.ref NOT IN ('child','room_ref')
  OR r.entity_type='post' AND 'post.can.privileges'=ANY(sqlc.arg(can)::text[])

 UNION SELECT c.id,i.read_privilege FROM collection_child c CROSS JOIN input i
 -- a row read by id holds no walk's privileges: its own READ and READ_META are decided here
 -- Each concrete can selection asks for the privilege sets of its own type.
 UNION SELECT p.id,unnest(CASE WHEN requested.full_set THEN (SELECT enum_range(NULL::public.authz_privilege))
  ELSE '{READ,READ_META}'::public.authz_privilege[] END)
 FROM shown p CROSS JOIN LATERAL (SELECT 'can.privileges'=ANY(sqlc.arg(can)::text[]) OR
  ('forum.can.privileges'=ANY(sqlc.arg(can)::text[]) AND p.entity_type IN ('forum','forum_category')) OR
  ('post.can.privileges'=ANY(sqlc.arg(can)::text[]) AND p.entity_type='post') AS full_set) requested
 WHERE p.held IS NULL OR requested.full_set
 UNION SELECT CASE WHEN f.platform_scoped THEN i.platform ELSE r.id END,f.privilege
 FROM refs r JOIN read_field_type f ON f.entity_type=r.entity_type AND f.actor=(r.ref='actor') AND f.reference CROSS JOIN input i
 UNION SELECT p.id,t.privilege FROM shown p JOIN meta_tier t ON t.entity_type=p.entity_type AND NOT t.actor
 UNION SELECT r.id,t.privilege FROM refs r JOIN meta_tier t ON t.entity_type=r.entity_type AND t.actor=(r.ref='actor')
 UNION SELECT a.id,b.read_privilege FROM actor_set a JOIN bound_field b USING (entity_type) WHERE b.read_privilege IS NOT NULL
 UNION SELECT h.id,h.privilege FROM home h WHERE h.id IS NOT NULL AND h.privilege IS NOT NULL
 UNION SELECT r.target,r.privilege FROM selected_reference r WHERE r.privilege IS NOT NULL AND r.target IS NOT NULL
  AND (NOT r.is_actor OR EXISTS(SELECT FROM actor_set a WHERE a.id=r.target))
), demands AS MATERIALIZED (
 SELECT ARRAY(SELECT ROW(d.target,d.privilege)::public.authz_demand FROM demand d) AS list
), verdict AS MATERIALIZED (
 SELECT v.target,v.privilege FROM demands d,public.authz_evaluate(d.list,false) v(target,privilege,allowed,proofs)
 WHERE cardinality(d.list)>0 AND v.allowed
), answered_leaves AS (
 -- a reference inside a settings value is answered only on an affirmative verdict: its target's READ or READ_META and the
 -- declared reference privilege; a reference without a declaration answers nothing (fail closed, never a NULL verdict)
 SELECT x.owner,x.field,x.leaf,x.id,(x.id IN (SELECT y.target FROM verdict y WHERE y.privilege IN ('READ','READ_META'))) IS TRUE
  AND (x.control='no_requirement' OR (x.id,x.privilege) IN (SELECT y.target,y.privilege FROM verdict y)) IS TRUE AS answered
 FROM home x
), answer AS MATERIALIZED (
 SELECT x.owner,((array_agg(x.id) FILTER (WHERE x.field='settings.home_space.id' AND x.answered))[1])::uuid AS home_id,
  array_agg(x.leaf) FILTER (WHERE NOT x.answered)::text[] AS masked_leaves
 FROM answered_leaves x GROUP BY x.owner
), shown_privileges AS MATERIALIZED (
 SELECT p.id,unnest(p.held) AS privilege FROM shown p
), can AS MATERIALIZED (
 -- match all operands against one set of affirmative answers, including the page's listing privileges
 SELECT o.id,o.name,bool_or(v.id IS NOT NULL) FILTER (WHERE o.any_of) IS NOT FALSE
  AND bool_and(v.id IS NOT NULL) FILTER (WHERE NOT o.any_of) IS NOT FALSE AS ok
 FROM operand o LEFT JOIN (
  SELECT v.target AS id,v.privilege FROM verdict v
  UNION SELECT p.id,p.privilege FROM shown_privileges p
 ) v ON v.id=o.target AND v.privilege=o.privilege
 GROUP BY o.id,o.name HAVING bool_and(o.target IS NOT NULL OR o.resource IN ('comments','space'))
), node AS MATERIALIZED (
 -- one row per page space and reference with its listing privileges, decided privileges and can flags, grouped from one
 -- stream: rows are never looked up one by one, so a low row estimate cannot make this quadratic. An id reached as several
 -- references is never answered by an arbitrary one of them: its node face takes the page row's role, else a child's, else a
 -- parent's, else the first other reference's, and an actor reference adds its actor face (face_row); root and depth come
 -- from a reference that carries them (a parent's chain), in that same order
 SELECT u.id,(CASE WHEN bool_or(u.ref='page') THEN 'page' WHEN bool_or(u.ref='child') THEN 'child' WHEN bool_or(u.ref='parent') THEN 'parent'
   ELSE min(u.ref) FILTER (WHERE u.ref<>'actor') END)::text AS ref,COALESCE(bool_or(u.ref='actor'),false) AS actor_face,
  array_agg(DISTINCT u.ref ORDER BY u.ref) FILTER (WHERE u.ref IS NOT NULL) AS roles,
  ((array_agg(u.root ORDER BY u.root IS NULL,CASE u.ref WHEN 'page' THEN 0 WHEN 'child' THEN 1 WHEN 'parent' THEN 2 WHEN 'actor' THEN 4 ELSE 3 END,u.ref)
   FILTER (WHERE u.ref IS NOT NULL))[1])::uuid AS root,
  ((array_agg(u.depth ORDER BY u.root IS NULL,CASE u.ref WHEN 'page' THEN 0 WHEN 'child' THEN 1 WHEN 'parent' THEN 2 WHEN 'actor' THEN 4 ELSE 3 END,u.ref)
   FILTER (WHERE u.ref IS NOT NULL))[1])::bigint AS depth,max(u.rank) AS rank,
  -- the page row's link, else a reference's: every reference carries the entity's parent
  COALESCE((array_agg(u.link) FILTER (WHERE u.ref='page'))[1],(array_agg(u.link) FILTER (WHERE u.ref IS NOT NULL))[1])::uuid AS link,
  max(u.own_roles) AS own_roles,
  max(u.lead_ids) AS lead_ids,
  -- These columns come from the same entity row for every face of an id.
  any_value(u.entity_type)::public.authz_entity_type AS entity_type,
  any_value(u.parent)::uuid AS parent,any_value(u.handle)::text AS handle,
  any_value(u.created_at)::timestamptz AS created_at,
  COALESCE(bool_or(u.sp_c),false) AS sp_c,bool_or(u.pinned) AS pinned,max(u.sort_order) AS sort_order,
  (any_value(u.settings) FILTER (WHERE u.sp_c))::jsonb AS settings,COALESCE(bool_or(u.pr_c),false) AS pr_c,
  any_value(u.stored_profile) AS stored_profile,
  (array_agg(u.held ORDER BY u.held) FILTER (WHERE u.held IS NOT NULL))::text[] AS held,
  COALESCE(array_agg(DISTINCT u.privilege ORDER BY u.privilege) FILTER (WHERE u.privilege IS NOT NULL),'{}') AS privileges,
  array_agg(DISTINCT u.can ORDER BY u.can) FILTER (WHERE u.can IS NOT NULL) AS can_known,
  array_agg(DISTINCT u.can ORDER BY u.can) FILTER (WHERE u.can_ok) AS can_true
 FROM (SELECT p.id,'page'::text AS ref,p.root,p.depth,p.o AS rank,p.out_link AS link,NULL::text AS held,NULL::public.authz_privilege AS privilege,
   NULL::text AS can,NULL::boolean AS can_ok,p.entity_type,p.link AS parent,p.handle,p.created_at,
   p.sp_c,p.pinned,p.sort_order,p.settings,p.pr_c,p.stored_profile,NULL::text[] AS own_roles,NULL::uuid[] AS lead_ids FROM shown p
  UNION ALL SELECT p.id,NULL,NULL,NULL,NULL,NULL,p.privilege::text,p.privilege,NULL,NULL,NULL,NULL,NULL,NULL,
   NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL FROM shown_privileges p
  -- a parent's root and depth (the spaces above it) from the carried chain
  UNION ALL SELECT r.id,r.ref,COALESCE(c.root,parent.root),COALESCE(c.spaces-1,parent.depth,-1),NULL,r.link,NULL,NULL,NULL,NULL,r.entity_type,r.link,r.handle,r.created_at,
   NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL FROM refs r
   LEFT JOIN chain c ON c.id=r.id AND r.ref='parent'
   LEFT JOIN shown parent ON r.ref='child' AND parent.id=r.link
  UNION ALL SELECT v.target,NULL,NULL,NULL,NULL,NULL,NULL,v.privilege,NULL,NULL,NULL,NULL,NULL,NULL,
   NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL FROM verdict v
  UNION ALL SELECT c.id,NULL,NULL,NULL,NULL,NULL,NULL,NULL,c.name::text,c.ok,NULL,NULL,NULL,NULL,
   NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL FROM can c
  UNION ALL SELECT o.id,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,o.roles,NULL FROM own_role o
  UNION ALL SELECT lo.id,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,lo.ids FROM lead_of lo) u
 GROUP BY u.id HAVING bool_or(u.ref IS NOT NULL)
), face_row AS MATERIALIZED (
 -- every face an id answers: its node face for the fields the page row and its other references ask, and its actor face
 -- for those its actor references ask, each under its own tier; an id reached both ways answers both
 SELECT n.id,n.ref,n.root,n.depth,n.rank,n.link,n.own_roles,n.lead_ids,n.entity_type,n.parent,n.handle,n.created_at,n.sp_c,n.pinned,
  n.sort_order,n.settings,n.pr_c,n.stored_profile,n.held,n.privileges,n.can_known,n.can_true,n.roles FROM node n WHERE n.ref IS NOT NULL
 UNION ALL
 SELECT n.id,'actor',n.root,n.depth,NULL::bigint,n.parent,n.own_roles,n.lead_ids,n.entity_type,n.parent,n.handle,n.created_at,n.sp_c,n.pinned,
  n.sort_order,n.settings,n.pr_c,n.stored_profile,n.held,n.privileges,n.can_known,n.can_true,n.roles FROM node n WHERE n.actor_face
), faces AS MATERIALIZED (
 -- Reuse the disclosed set for every face carrier. Undisclosed references keep their identity only. A child reference
 -- discloses only on READ; a node face that another reference also reached discloses on READ_META as that one does
 SELECT n.* FROM face_row n WHERE n.ref='page' OR 'READ'=ANY(n.privileges)
  OR (n.ref='actor' OR NOT n.roles<@'{child,actor}'::text[]) AND 'READ_META'=ANY(n.privileges)
), tier_group AS MATERIALIZED (
 -- each reference kind, entity type and privilege set the page's rows share, with its type's declared fields, those its
 -- privileges allow (a platform-scoped field by the platform's verdicts) and an actor type's bound fields they do not
 -- reach: the declarations and the bindings are each read once for the page, never per group and field
 SELECT t.lead,t.entity_type,t.privileges,array_agg(f.field) AS declared,
  array_agg(f.field) FILTER (WHERE CASE WHEN f.platform_scoped THEN f.privilege=ANY(pv.held) ELSE f.privilege=ANY(t.privileges) END) AS passed,
  COALESCE(array_agg(b.field) FILTER (WHERE b.field IS NOT NULL AND NOT COALESCE(b.read_privilege=ANY(t.privileges),false)),'{}') AS denied
 FROM (SELECT DISTINCT h.ref='actor' AS lead,h.entity_type,h.privileges FROM face_row h) t
 -- the platform's allowed privileges, read from the verdicts once per statement, never per type
 CROSS JOIN (SELECT ARRAY(SELECT v.privilege FROM verdict v,input x WHERE v.target=x.platform) AS held) pv
 LEFT JOIN read_field_type f ON f.entity_type=t.entity_type AND f.actor=t.lead
 LEFT JOIN bound_field b ON t.lead AND b.entity_type=t.entity_type
 GROUP BY t.lead,t.entity_type,t.privileges
), selected_fields AS MATERIALIZED (
 SELECT false AS lead,f AS field FROM input i CROSS JOIN unnest(i.fields) f
 UNION SELECT true,f FROM input i CROSS JOIN unnest(i.actor_fields) f
), tier_input AS MATERIALIZED (
 SELECT t.*,cfg.options->>'handle' AS handle_policy,cfg.read_meta_fields,i.meta_only,cfg.requires_profile,
  CASE WHEN t.lead AND i.actor_fields&&'{settings,apply}' THEN (SELECT b.attribute_type_id FROM unnest((cfg.read_projection).entity_attribute_bindings)
   b(attribute_type_id,field_path,output_path,expected_kind) WHERE b.field_path='{settings}') END AS settings_attribute
 FROM tier_group t CROSS JOIN input i JOIN face_declaration cfg ON cfg.entity_type=t.entity_type
), tier AS MATERIALIZED (
 -- Match shared tier groups to the selected fields, expanded once for the statement.
 SELECT t.lead,t.entity_type,t.privileges,t.handle_policy,t.settings_attribute,
  COALESCE(array_agg(f.field::text ORDER BY f.field) FILTER (WHERE f.field IS NOT NULL
   AND CASE WHEN f.field=ANY(t.declared) THEN f.field=ANY(t.passed)
    WHEN 'READ'=ANY(t.privileges) THEN t.read_meta_fields IS NOT NULL
      -- PRINCIPLES #6 protects the obligatory About core of a type with a profile.
      OR t.meta_only AND t.requires_profile AND f.field IN ('displayName','tagline')
    ELSE f.field=ANY(t.read_meta_fields) AND 'READ_META'=ANY(t.privileges) END
   AND NOT f.field=ANY(t.denied)),'{}')::text[] AS allowed_fields
 FROM tier_input t LEFT JOIN selected_fields f ON f.lead=t.lead
 GROUP BY t.lead,t.entity_type,t.privileges,t.handle_policy,t.settings_attribute
), tag_face AS MATERIALIZED (
 -- Only disclosed faces with a selected label field supply owner keys for the label read. The tiers that allow one are
 -- read once for the statement, and each face joins its tier.
 SELECT h.id AS entity_id,a.allowed_fields,h.ref='actor' AS profile
 FROM (SELECT DISTINCT h.id,h.ref,h.entity_type,h.privileges FROM faces h) h
 JOIN (SELECT DISTINCT a.lead,a.entity_type,a.privileges,a.allowed_fields FROM tier a WHERE a.privileges IS NOT NULL
    AND ('tags'=ANY(a.allowed_fields) OR a.lead AND a.allowed_fields&&sqlc.narg(profile_label_names)::text[])) a
  ON a.lead=(h.ref='actor') AND a.entity_type=h.entity_type AND a.privileges=h.privileges
 WHERE (SELECT 'tags'=ANY(i.fields) OR 'tags'=ANY(i.actor_fields) OR sqlc.narg(profile_label_names)::text[] IS NOT NULL FROM input i)
), tag_label AS MATERIALIZED (
 -- each owner's labels are read once by its key, whichever of its faces allow them, and each face keeps its own fields:
 -- an owner's node and actor faces carry their fields on its one row, so no label is matched by joining the faces again
 SELECT k.entity_id,l.value_id,l.sort_order,l.actor_id,
  (CASE WHEN p.profile THEN k.actor_fields ELSE k.node_fields END)::text[] AS allowed_fields,p.profile
 FROM (SELECT f.entity_id,min(f.allowed_fields) FILTER (WHERE NOT f.profile) AS node_fields,
   min(f.allowed_fields) FILTER (WHERE f.profile) AS actor_fields FROM tag_face f GROUP BY f.entity_id) k
 CROSS JOIN LATERAL (SELECT l.value_id,l.sort_order,l.actor_id FROM label l WHERE l.entity_id=k.entity_id OFFSET 0) l
 CROSS JOIN (SELECT false AS profile UNION ALL SELECT true) p
 WHERE CASE WHEN p.profile THEN k.actor_fields ELSE k.node_fields END IS NOT NULL
), tag_value AS MATERIALIZED (
 SELECT v.id,v.value,v.choice_set_id FROM choice v
 WHERE v.id=ANY(ARRAY(SELECT DISTINCT l.value_id FROM tag_label l))
), tag_set AS MATERIALIZED (
 -- One set of declarations classifies referenced choice sets, with the profile names supplied by Go.
 SELECT s.id,t.name FROM choice_set s CROSS JOIN LATERAL (SELECT name FROM attribute_type
  WHERE id=s.attribute_type_id AND namespace='core' AND name=ANY(ARRAY['tags']||sqlc.narg(profile_label_names)::text[])
  AND (name='tags' OR kind='choice_set') OFFSET 0) t
 WHERE s.id=ANY(ARRAY(SELECT DISTINCT v.choice_set_id FROM tag_value v))
), face_labels AS MATERIALIZED (
 -- Tags and actor-owned profile labels travel in stored order on the selected face.
 SELECT l.entity_id,array_agg(l.value ORDER BY l.sort_order,l.id) FILTER (WHERE l.name='tags')::text[] AS tags,
  array_agg(l.name ORDER BY l.sort_order,l.id) FILTER (WHERE l.name<>'tags')::text[] AS profile_names,
  array_agg(l.value ORDER BY l.sort_order,l.id) FILTER (WHERE l.name<>'tags')::text[] AS profile_values
 -- an id's node and actor faces read its labels once: a label both faces allow is one value
 FROM (SELECT DISTINCT l.entity_id,l.value_id,l.sort_order,l.actor_id,v.id,v.value,s.name FROM tag_label l JOIN tag_value v ON v.id=l.value_id
  JOIN tag_set s ON s.id=v.choice_set_id
  WHERE s.name=ANY(l.allowed_fields) AND (s.name='tags' OR l.profile AND l.actor_id IS NULL)) l
 GROUP BY l.entity_id
), root_status AS MATERIALIZED (
 -- Only a selected status needs the root visibility. A top-level list can reuse the value it read for eligibility.
 SELECT r.root,(CASE WHEN 'status'=ANY(sqlc.arg(fields)::text[]||sqlc.narg(actor_fields)::text[]) THEN
  COALESCE(max(r.vis),(SELECT (f.value).string_value FROM entity_fact f WHERE f.entity_id=r.root AND f.fact_id='visibility'))
 END)::text AS status
 FROM (SELECT s.root,s.vis FROM shown s UNION ALL SELECT h.root,NULL FROM node h WHERE h.root IS NOT NULL) r GROUP BY r.root
), own_role AS MATERIALIZED (
 -- the viewer's own live roles on the page spaces, one read of the viewer's credentials
 SELECT c.resource_id AS id,array_agg(c.role::text ORDER BY c.role::text) AS roles
 FROM input i JOIN credential c ON c.actor_id=i.actor AND (c.expires_at IS NULL OR c.expires_at>now())
 -- one index scan over the viewer's entries with the page ids as array keys
 WHERE 'membership'=ANY(i.fields) AND c.resource_id=ANY(ARRAY(SELECT p.id FROM shown p)||
  CASE WHEN i.parent_membership_status THEN ARRAY(SELECT DISTINCT p.link FROM shown p) ELSE '{}'::uuid[] END)
 GROUP BY c.resource_id
), lead_of AS MATERIALIZED (
 SELECT l.resource_id AS id,array_agg(l.actor_id ORDER BY l.actor_id) AS ids FROM lead l GROUP BY l.resource_id
), parent_type AS MATERIALIZED (
 -- each row's parent's type and whether it is the self-parented root, once per distinct parent: from the climb above the
 -- page, else read once (a lead's account)
 SELECT x.parent AS id,COALESCE(u.entity_type,e.entity_type) AS entity_type,COALESCE(u.link=u.id,e.parent_id=e.id) AS root
 FROM (SELECT DISTINCT h.parent FROM node h) x LEFT JOIN up u ON u.id=x.parent
  LEFT JOIN LATERAL (SELECT e.entity_type,e.parent_id,e.id FROM entity e WHERE u.id IS NULL AND e.id=x.parent OFFSET 0) e ON true
), route_rule AS MATERIALIZED (
 -- the canonical route declaration of each parent type, child type, space level and kind condition among the rows (one per
 -- condition by construction; each row takes the one its own kind matches: a whiteboard's /whiteboards, an event's
 -- /calendar). A declaration through an intermediate type (via_type: a discussion on the forum through its category)
 -- matches the row's actual parent as that type, never also directly, and projects its declaring parent's fixed
 -- segment as the URL root (global_handle)
 SELECT k.parent_type,k.child_type,k.depth,r.child_kind,r.via_type,
  CASE WHEN r.via_type IS NULL THEN r.prefix ELSE (SELECT f.prefix||f.fixed_handle FROM entity_route_declarations f
   WHERE f.child_type=ANY(r.parent_types) AND f.fixed_handle IS NOT NULL AND 'platform'=ANY(f.parent_types))||r.prefix END AS prefix,
  r.global_handle OR r.via_type IS NOT NULL AS global_handle,r.fixed_handle
 FROM (SELECT DISTINCT p.entity_type AS parent_type,h.entity_type AS child_type,COALESCE(h.depth,0)::integer AS depth
  FROM node h JOIN parent_type p ON p.id=h.parent) k
 JOIN entity_route_declarations r ON r.child_type=k.child_type
  AND CASE WHEN r.via_type IS NULL THEN k.parent_type=ANY(r.parent_types) AND k.depth>=COALESCE(r.min_level,k.depth)
   AND k.depth<=COALESCE(r.max_level,k.depth) ELSE r.via_type=k.parent_type END
), undeclared_by_type AS MATERIALIZED (
 -- one row per actor type: the bound fields it cannot read
 SELECT b.entity_type,array_agg(b.field::text) AS fields FROM bound_field b
 WHERE b.read_privilege IS NULL OR NOT b.allowed_type GROUP BY b.entity_type
), want AS MATERIALIZED (
 -- which card extras the request selected, decided once: an unselected extra reads nothing
 SELECT ARRAY['activityScore']&&f AS activity,ARRAY['entitlements']&&f AS entitlements,
  ARRAY['kind','body','provider']&&f AS template,ARRAY['contentKind','stage','sortOrder']&&f AS post,
  x.host OR ARRAY['activityScore','entitlements','kind','body','provider','contentKind','stage','sortOrder',
   'settings','guidelines','applicationForm','curated']&&f AS any,
  ARRAY['videoCallUrl']&&f AS video,x.save_template,
  ARRAY['settings']&&f AS facts,ARRAY['guidelines','applicationForm']&&f AS attributes
 FROM (SELECT COALESCE(i.fields::text[],'{}')||COALESCE(i.actor_fields::text[],'{}') AS f,i.host,
  COALESCE('saveAsTemplate'=ANY(i.can),false) AS save_template FROM input i) x
), activity_of AS MATERIALIZED (
 -- a page space's activity score: its own visible events over the platform policy's window less its excluded
 -- types, counted once for the page's spaces by the scope index; the window is the one policy row's value carried into
 -- a fenced probe, so only the window's activity entries are read
 SELECT x.scope_id AS id,count(*) AS score
 FROM entity_type_config pc CROSS JOIN LATERAL public.space_activity_policy(pc.options) p
 CROSS JOIN LATERAL (SELECT x.scope_id FROM activity x WHERE x.scope_id=ANY(ARRAY(SELECT h.id FROM node h WHERE h.entity_type='space'))
  AND x.created_at>=now()-p."window" AND x.visibility AND x.type<>ALL(p.excluded)
  -- a bound from the parameters alone (NULL unless activityScore is requested), so an unrequested score reads no
  -- activity entry; when requested it bounds nothing and the policy window applies
  AND x.created_at>=CASE WHEN 'activityScore'=ANY(sqlc.arg(fields)::text[]) OR 'activityScore'=ANY(sqlc.narg(actor_fields)::text[])
   THEN '-infinity'::timestamptz END OFFSET 0) x
 WHERE (SELECT w.activity FROM want w) AND pc.entity_type='platform'
 GROUP BY x.scope_id
), template_source AS MATERIALIZED (
 -- saveAsTemplate's facts beside its one gate for every shown row whose type declares the rule
 -- (space and post): a live (non-authoring) source and its containing space
 SELECT h.id,h.root,e.entity_type,e.parent_id,e.authoring_scope_id IS NULL AS live FROM faces h
 CROSS JOIN LATERAL (SELECT e.entity_type,e.parent_id,e.authoring_scope_id FROM entity e WHERE e.id=h.id OFFSET 0) e
 WHERE (SELECT w.save_template FROM want w)
  AND h.entity_type=ANY(ARRAY(SELECT DISTINCT r.entity_type FROM type_rule r WHERE r.name::text='saveAsTemplate'))
), template_parent AS MATERIALIZED (
 -- Page parents already carry their nearest space. Supplemental references can have a parent outside the page's chains.
 SELECT p.id,CASE WHEN c.id IS NULL THEN entity_space(p.id) ELSE c.nearest END AS space
 FROM (SELECT DISTINCT t.parent_id AS id FROM template_source t WHERE t.entity_type<>'space') p
 LEFT JOIN chain c ON c.id=p.id
), template_row AS MATERIALIZED (
 -- a row's containing space and its root: the root's entitlements are the space's (AKS01: only a root carries account_id)
 SELECT t.id,CASE WHEN t.entity_type='space' THEN t.id ELSE p.space END AS space,
  COALESCE(t.root,CASE WHEN t.entity_type='space' THEN t.id ELSE p.space END) AS root,t.live
 FROM template_source t LEFT JOIN template_parent p ON p.id=t.parent_id
), root_entitlement AS MATERIALIZED (
 -- each root's active plan entitlements, one space_entitlements call per root for the whole statement: the page spaces'
 -- entitlements and the save-as-template entitlement both read it
 SELECT k.root,ARRAY(SELECT e.entitlement FROM public.space_entitlements(k.root) e ORDER BY e.entitlement) AS entitlements
 FROM (SELECT COALESCE(h.root,h.id) AS root FROM node h WHERE (SELECT w.entitlements FROM want w) AND h.entity_type='space'
  UNION SELECT t.root FROM template_row t WHERE t.root IS NOT NULL) k
), entitlement_of AS MATERIALIZED (
 -- a page space's root's active plan entitlements (space_entitlements), read once per root
 SELECT h.id,r.entitlements FROM node h JOIN root_entitlement r ON r.root=COALESCE(h.root,h.id)
 WHERE (SELECT w.entitlements FROM want w) AND h.entity_type='space'
), page_template AS MATERIALIZED (
 SELECT h.id,h.parent FROM node h WHERE (SELECT w.template FROM want w) AND h.entity_type='template'
), template_pack AS MATERIALIZED (
 SELECT pk.id,pk.parent_id FROM (SELECT DISTINCT h.parent FROM page_template h) scope
 CROSS JOIN LATERAL (SELECT pk.id,pk.parent_id FROM entity pk
  WHERE pk.id=scope.parent AND pk.entity_type='innovation_pack' OFFSET 0) pk
 WHERE (SELECT 'provider'=ANY(i.fields) FROM input i)
), template_account AS MATERIALIZED (
 SELECT ac.id,ac.parent_id FROM (SELECT DISTINCT p.parent_id FROM template_pack p) pk
 CROSS JOIN LATERAL (SELECT ac.id,ac.parent_id FROM entity ac
  WHERE ac.id=pk.parent_id AND ac.entity_type='account' OFFSET 0) ac
), template_of AS MATERIALIZED (
 -- Read each hosting pack and account once, even when the page contains many of their templates.
 SELECT h.id,c.kind::text AS kind,c.id AS body_id,ac.parent_id AS provider_id
 FROM page_template h LEFT JOIN template_child c ON c.owner=h.id
 LEFT JOIN template_pack pk ON pk.id=h.parent LEFT JOIN template_account ac ON ac.id=pk.parent_id
), space_fact_type AS MATERIALIZED (
 -- The settings projection uses these same defaults for each page space and ancestor.
 SELECT t.fact_id,t.default_value FROM fact_type t
 WHERE (SELECT w.facts FROM want w) AND EXISTS(SELECT FROM node h WHERE h.entity_type='space')
  AND t.entity_type='space' AND t.fact_id IN
   ('allow_callouts','allow_guests','allow_platform_support_as_admin','allow_subspaces','inherit_membership','membership_policy','subspace_invites')
), setting_spaces AS MATERIALIZED (
 SELECT DISTINCT h.id FROM node h WHERE (SELECT w.facts FROM want w) AND h.entity_type='space'
), stored_space_settings AS MATERIALIZED (
 SELECT f.entity_id,f.fact_id,f.value FROM entity_fact f
 WHERE f.entity_id=ANY(ARRAY(SELECT s.id FROM setting_spaces s))
  AND f.fact_id=ANY(ARRAY(SELECT t.fact_id FROM space_fact_type t))
), fact_of AS MATERIALIZED (
 -- a space's settings facts as the evaluator reads them (its row, else the type default), typed, once for the page's
 -- spaces; the adapter merges them into Space.settings as flat fact-id keys
 SELECT h.id,
  bool_or((COALESCE(f.value,t.default_value)).boolean_value) FILTER (WHERE t.fact_id='allow_callouts') AS allow_callouts,
  bool_or((COALESCE(f.value,t.default_value)).boolean_value) FILTER (WHERE t.fact_id='allow_guests') AS allow_guests,
  bool_or((COALESCE(f.value,t.default_value)).boolean_value) FILTER (WHERE t.fact_id='allow_platform_support_as_admin') AS allow_platform_support_as_admin,
  bool_or((COALESCE(f.value,t.default_value)).boolean_value) FILTER (WHERE t.fact_id='allow_subspaces') AS allow_subspaces,
  bool_or((COALESCE(f.value,t.default_value)).boolean_value) FILTER (WHERE t.fact_id='inherit_membership') AS inherit_membership,
  max((COALESCE(f.value,t.default_value)).string_value) FILTER (WHERE t.fact_id='membership_policy') AS membership_policy,
  bool_or((COALESCE(f.value,t.default_value)).boolean_value) FILTER (WHERE t.fact_id='subspace_invites') AS subspace_invites
 FROM setting_spaces h CROSS JOIN space_fact_type t LEFT JOIN stored_space_settings f ON f.entity_id=h.id AND f.fact_id=t.fact_id
 GROUP BY h.id
), attribute_of AS MATERIALIZED (
 -- selected stored application forms and guidelines, keyed by the disclosed page faces.
 SELECT v.entity_id AS id,(array_agg(v.value) FILTER (WHERE t.name='guidelines'))[1] AS guidelines,
  (array_agg(v.value) FILTER (WHERE t.name='application_form'))[1] AS application_form
 FROM attribute_type t JOIN entity_attribute v ON v.attribute_type_id=t.id
  AND v.entity_id=ANY(ARRAY(SELECT h.id FROM faces h
   WHERE h.ref<>'actor' OR 'applicationForm'=ANY(sqlc.narg(actor_fields)::text[])))
 WHERE (SELECT w.attributes FROM want w) AND t.namespace='core' AND t.name IN ('guidelines','application_form')
 GROUP BY v.entity_id
), archived_of AS MATERIALIZED (
 -- the faces whose archived fact is true, read once by the keys of the faces of the types that declare it
 SELECT f.entity_id AS id FROM entity_fact f
 WHERE f.fact_id='archived' AND (f.value).boolean_value AND f.entity_id=ANY(ARRAY(SELECT h.id FROM faces h
  WHERE h.entity_type=ANY(ARRAY(SELECT t.entity_type FROM fact_type t WHERE t.fact_id='archived'
   AND t.entity_type=ANY(ARRAY(SELECT DISTINCT x.entity_type FROM faces x))))))
), meta_selection AS (
 SELECT false AS actor,i.fields AS asked,i.meta_link_tiers,sqlc.arg(banner_meta)::boolean AS banner,
  sqlc.narg(meta_sections)::uuid[] AS sections,sqlc.narg(meta_choices)::uuid[] AS choices,sqlc.narg(meta_links)::uuid[] AS links FROM input i
 UNION ALL SELECT true,i.actor_fields,i.meta_link_tiers,sqlc.arg(actor_banner_meta)::boolean,
  sqlc.narg(actor_meta_sections)::uuid[],sqlc.narg(actor_meta_choices)::uuid[],sqlc.narg(actor_meta_links)::uuid[] FROM input i
), meta_face AS MATERIALIZED (
 -- Profile columns already travel on the face. Only separately stored carriers need targets.
 SELECT h.id,h.entity_type,q.actor,q.asked,lt.allowed AS typed_links,q.banner,q.sections,q.choices,q.links
 FROM meta_selection q
 CROSS JOIN LATERAL (SELECT 'about'=ANY(q.asked) AND
  (q.banner OR cardinality(q.sections||q.choices||q.links)>0) AS extensions) w
 CROSS JOIN LATERAL (SELECT h.id,h.entity_type,h.privileges FROM faces h
  WHERE (h.ref='actor')=q.actor AND (w.extensions OR 'links'=ANY(q.asked)) OFFSET 0) h
 CROSS JOIN LATERAL (SELECT 'links'=ANY(q.asked) AND
  (q.meta_link_tiers->>h.entity_type::text)::public.authz_privilege=ANY(h.privileges) AS allowed) lt
 WHERE w.extensions OR lt.allowed
), meta_target AS MATERIALIZED (
 -- an id answered by its node and its actor face reads its carriers once, for what either face asked: each face keeps only
 -- its own when it is decoded
 SELECT m.id,any_value(m.entity_type) AS entity_type,
  COALESCE(min(m.asked) FILTER (WHERE NOT m.actor),'{}')||COALESCE(min(m.asked) FILTER (WHERE m.actor),'{}') AS asked,
  bool_or(m.typed_links) AS typed_links,bool_or(m.banner) AS banner,
  COALESCE(min(m.sections) FILTER (WHERE NOT m.actor),'{}')||COALESCE(min(m.sections) FILTER (WHERE m.actor),'{}') AS sections,
  COALESCE(min(m.choices) FILTER (WHERE NOT m.actor),'{}')||COALESCE(min(m.choices) FILTER (WHERE m.actor),'{}') AS choices,
  COALESCE(min(m.links) FILTER (WHERE NOT m.actor),'{}')||COALESCE(min(m.links) FILTER (WHERE m.actor),'{}') AS links
 FROM meta_face m GROUP BY m.id
), facet_target AS MATERIALIZED (
 SELECT h.id,h.entity_type,h.sections,h.choices FROM meta_target h
 WHERE cardinality(h.sections)>0 OR cardinality(h.choices)>0
), facet_set AS MATERIALIZED (
 -- The owners' sets are read once by the owners' keys.
 SELECT s.owner_entity_id AS owner,s.id AS set_id,s.attribute_type_id,s.settings,s.name FROM choice_set s
 WHERE s.owner_entity_id=ANY(ARRAY(SELECT h.id FROM facet_target h WHERE cardinality(h.choices)>0))
), meta_set AS MATERIALIZED (
 -- A set is kept for a selected choice attribute its owner's type declares; each owner's type and selected attributes
 -- are joined to the sets once for the statement, and the bound declarations read once.
 SELECT s.owner,s.set_id,s.attribute_type_id,s.settings,s.name
 FROM (SELECT DISTINCT s.owner,s.set_id,s.attribute_type_id,s.settings,s.name FROM facet_set s) s
 JOIN (SELECT DISTINCT h.id,h.entity_type,h.choices FROM facet_target h WHERE cardinality(h.choices)>0) h ON h.id=s.owner
 WHERE s.attribute_type_id=ANY(h.choices)
  AND ((SELECT i.meta_choice_types FROM input i)->(h.entity_type::text))?s.attribute_type_id::text
), meta_choice AS MATERIALIZED (
 SELECT s.owner,s.set_id,c.id,c.sort_order,c.settings,c.value,c.description
 FROM meta_set s CROSS JOIN LATERAL (SELECT c.id,c.sort_order,c.settings,c.value,c.description
  FROM choice c WHERE c.choice_set_id=s.set_id OFFSET 0) c
), profile_of AS MATERIALIZED (
 -- The alphabetic list carries its stored profile. Seek the remaining distinct face keys.
 SELECT k.id,p.* FROM (SELECT DISTINCT h.id FROM faces h WHERE NOT h.pr_c) k
 CROSS JOIN LATERAL (SELECT p.* FROM profile p WHERE p.entity_id=k.id OFFSET 0) p
 UNION ALL
 SELECT h.id,(h.stored_profile).* FROM faces h
 WHERE h.pr_c AND h.ref='page'
), banner_metadata AS MATERIALIZED (
 -- Banner is the only variable-ratio image. One set read for the distinct selected files in this snapshot. IS TRUE keeps
 -- the banner targets a hashed lookup: a bare IN can become a nested-loop semi-join that rescans the CTE for each profile.
 SELECT f.id,f.content_metadata FROM file f
 WHERE f.id=ANY(ARRAY(SELECT p.banner_file_id FROM profile_of p
  WHERE (p.id IN (SELECT m.id FROM meta_target m WHERE m.banner)) IS TRUE AND p.banner_file_id IS NOT NULL
   AND (sqlc.arg(banner_meta)::boolean OR sqlc.arg(actor_banner_meta)::boolean)))
), meta_link AS MATERIALIZED (
 SELECT h.id,l.id AS link_id,l.role,l.sort_order,l.title,l.description,l.uri,
  -- a selected role's link file is read unless no selected field shows one (meta_link_files false: content links without a file)
  CASE WHEN 'links.file'=ANY(h.asked) OR l.role=ANY(h.links) AND sqlc.narg(meta_link_files)::boolean IS NOT FALSE THEN l.file_id END AS file_id
 FROM meta_target h JOIN link l ON l.owner_entity_id=h.id AND (h.typed_links OR l.role=ANY(h.links))
 WHERE h.typed_links OR cardinality(h.links)>0
), meta_link_file AS MATERIALIZED (
 SELECT f.id,f.mime,f.size FROM (SELECT ARRAY(SELECT DISTINCT l.file_id FROM meta_link l WHERE l.file_id IS NOT NULL) AS ids) x
 CROSS JOIN LATERAL public.file_read_set(bound_actor(),x.ids) AS a(id,can_read)
 CROSS JOIN LATERAL (SELECT f.id,f.mime,f.size FROM file f WHERE f.id=a.id OFFSET 0) f
 WHERE cardinality(x.ids)>0 AND a.can_read
), preference_actors AS MATERIALIZED (
 SELECT h.id FROM faces h
 WHERE (SELECT 'notificationPrefs'=ANY(i.actor_fields) FROM input i) AND h.ref='actor'
  AND ((h.entity_type,h.privileges) IN (SELECT f.entity_type,f.privileges FROM tier f
   WHERE f.lead AND 'notificationPrefs'=ANY(f.allowed_fields))) IS TRUE
), preference_values AS MATERIALIZED (
 SELECT p.user_id,p.purpose_id,p.in_app,p.email,p.push FROM notification_preference p
 WHERE p.user_id=ANY(ARRAY(SELECT h.id FROM preference_actors h))
), meta_value AS (
 -- Extension values remain stored rows. Profile and image values travel on the face itself.
 SELECT h.id,'section'::text AS carrier,v.attribute_type_id::text AS key,NULL::uuid AS item,NULL::integer AS item_order,
  v.value,NULL::text AS text_value,NULL::text AS detail,NULL::text AS uri,
  NULL::uuid AS file_id,NULL::text AS file_mime,NULL::bigint AS file_size,NULL::boolean[] AS flags
 FROM facet_target h CROSS JOIN LATERAL (SELECT v.attribute_type_id,v.value FROM entity_attribute v
  WHERE v.entity_id=h.id AND v.attribute_type_id=ANY(h.sections) OFFSET 0) v
 WHERE cardinality(h.sections)>0
 UNION ALL SELECT s.owner,'choice_set',s.attribute_type_id::text,s.set_id,NULL,s.settings,s.name,NULL,NULL,NULL,NULL,NULL,NULL FROM meta_set s
 UNION ALL SELECT c.owner,'choice',c.set_id::text,c.id,c.sort_order,c.settings,c.value,c.description,NULL,NULL,NULL,NULL,NULL
 FROM meta_choice c
 UNION ALL SELECT c.owner,'label',c.set_id::text,c.id,b.sort_order,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL
 FROM meta_choice c CROSS JOIN LATERAL (SELECT b.sort_order FROM label b
  WHERE b.entity_id=c.owner AND b.value_id=c.id AND b.actor_id IS NULL OFFSET 0) b
 UNION ALL SELECT l.id,'link_role',l.role::text,l.link_id,l.sort_order,NULL,l.title,l.description,l.uri,f.id,f.mime,f.size,NULL
 FROM meta_link l LEFT JOIN meta_link_file f ON f.id=l.file_id
 UNION ALL SELECT c.id,'curated',c.role,c.target,c.sort_order,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL FROM curated_ref c
 UNION ALL SELECT c.owner,'collection_child','',c.id,p.sort_order,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL
 FROM collection_child c CROSS JOIN input i
 JOIN stored_posts p ON p.id=c.id
 JOIN node o ON o.id=c.owner AND i.read_privilege=ANY(o.privileges)
 JOIN verdict v ON v.target=c.id AND v.privilege=i.read_privilege
 UNION ALL SELECT r.owner,'selected_reference',r.field,
  CASE WHEN v.target IS NOT NULL AND (NOT r.is_actor OR a.id IS NOT NULL) THEN r.target END,
  NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL FROM selected_reference r
 LEFT JOIN verdict v ON v.target=r.target AND v.privilege=r.privilege
 LEFT JOIN actor_set a ON a.id=r.target AND r.is_actor
 WHERE r.field<>'room' OR r.privilege IS NOT NULL
 UNION ALL SELECT p.user_id,'notification_preference','',p.purpose_id,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,
  ARRAY[p.in_app,p.email,p.push] FROM preference_values p
), extra AS MATERIALIZED (
 -- the page rows' extras and hosts as one narrow row per row that has any, so the card joins them once
 SELECT h.id,ho.host,tp.kind,tp.body_id,tp.provider_id,po.content_kind,po.sort_order,po.stage_id,po.stage_name,ao.score,
  eo.entitlements,fo.allow_callouts,fo.allow_guests,fo.allow_platform_support_as_admin,fo.allow_subspaces,fo.inherit_membership,
  fo.membership_policy,fo.subspace_invites,ax.guidelines,ax.application_form
 FROM node h LEFT JOIN host_of ho ON h.ref='page' AND ho.id=h.id LEFT JOIN stored_posts po ON po.id=h.id LEFT JOIN template_of tp ON tp.id=h.id
  LEFT JOIN activity_of ao ON ao.id=h.id LEFT JOIN entitlement_of eo ON eo.id=h.id
  LEFT JOIN fact_of fo ON fo.id=h.id LEFT JOIN attribute_of ax ON ax.id=h.id
 WHERE (SELECT w.any FROM want w)
  AND NOT (ho.id IS NULL AND po.id IS NULL AND tp.id IS NULL AND ao.id IS NULL AND eo.id IS NULL
   AND fo.id IS NULL AND ax.id IS NULL)
), promote_default AS MATERIALIZED (
 -- the declared promote default of each type that may answer promote, read once per type, never per row
 SELECT t.entity_type,d.value FROM (SELECT DISTINCT a.entity_type FROM tier a WHERE 'promote'=ANY(a.allowed_fields)) t
 CROSS JOIN LATERAL (SELECT (d.default_value).boolean_value AS value FROM fact_type d
  WHERE d.fact_id='promote' AND d.entity_type=t.entity_type OFFSET 0) d
), phase_set AS MATERIALIZED (
 -- the default phase set of each shown subspace whose settings are asked: the spaces' sets are read once by the spaces'
 -- keys (the fence keeps the scan on those keys alone), then the stage set named default is kept
 SELECT s.id,s.owner FROM (SELECT s.id,s.owner_entity_id AS owner,s.attribute_type_id,s.name FROM choice_set s
  WHERE s.owner_entity_id=ANY(ARRAY(SELECT h.id FROM faces h
   WHERE h.entity_type='space' AND h.parent<>(SELECT i.platform FROM input i)
    AND 'settings'=ANY(CASE WHEN h.ref='actor' THEN (SELECT i.actor_fields FROM input i) ELSE (SELECT i.fields FROM input i) END)
    AND NOT EXISTS (SELECT FROM template tp WHERE tp.id=h.parent AND tp.settings->>'level'='0'))) OFFSET 0) s
 WHERE s.name='default' AND s.attribute_type_id=(SELECT st.id FROM attribute_type st WHERE st.namespace='core' AND st.name='stage')
), first_phase AS MATERIALIZED (
 -- each set's first phase, the sets' phases read once by the sets' keys
 SELECT DISTINCT ON (s.owner) s.owner AS id,c.settings->'sidebar' AS sidebar
 FROM choice c JOIN phase_set s ON s.id=c.choice_set_id
 WHERE c.choice_set_id=ANY(ARRAY(SELECT s.id FROM phase_set s))
 ORDER BY s.owner,c.sort_order,c.id
), card AS (
 -- the values of every page space and every reference its reader may face; the others keep their identity only
 SELECT h.rank,h.id,h.link,h.held,h.ref,h.entity_type,h.handle,h.created_at,
  h.privileges,
  -- a reference row answers only what its arm reads: host, memberCount, membership and leads are page-only columns below,
  -- so they are masked (null or UNAVAILABLE, never a manufactured empty value) until the reference read projects them
  CASE WHEN h.ref IN ('page','actor') THEN a.allowed_fields
   ELSE array_remove(array_remove(array_remove(array_remove(a.allowed_fields,'host'),'memberCount'),'membership'),'leads') END AS allowed_fields,
  h.can_known,h.can_true,
  -- a stored value exists only where its type declares the fact (entity_fact's key to fact_type)
  (CASE WHEN 'promote'=ANY(a.allowed_fields) THEN COALESCE((promoted.value).boolean_value,pd.value) END)::boolean AS promote,
  (CASE WHEN s.id IS NOT NULL THEN rs.status END)::text AS status,(CASE WHEN s.id IS NOT NULL THEN h.depth END)::integer AS depth,
  (CASE WHEN s.id IS NOT NULL THEN COALESCE(CASE WHEN h.ref='page' THEN i.list_public END,
   (parent_rights_policy.value).string_value='inherit') END)::boolean AS is_content_public,s.pinned,
  COALESCE(s.sort_order,CASE WHEN h.x_sort_order IS NOT NULL AND 'sortOrder'=ANY(a.allowed_fields) THEN h.x_sort_order END) AS sort_order,
  CASE WHEN s.id IS NOT NULL AND h.ref='page' AND 'memberCount'=ANY(i.fields) THEN (SELECT count(*) FROM credential c WHERE c.resource_id=h.id
   AND c.role::public.authz_relation='member' AND (c.expires_at IS NULL OR c.expires_at>now())) END::bigint AS member_count,
  -- an empty or unread list stays NULL off the page row: the row carries no value nobody reads (Go ranges over nil)
  CASE WHEN h.ref='page' OR h.ref<>'actor' AND 'parent'=ANY(h.roles) AND i.parent_membership_status THEN COALESCE(h.own_roles,'{}') END AS own_roles,
  CASE WHEN h.ref='page' THEN COALESCE(h.lead_ids,'{}') END AS lead_ids,
  h.x_host AS host_id,
  -- a fixed-handle declaration (the forum's /forum) projects its segment for the handle-less entity
  CASE WHEN COALESCE(rr.fixed_handle,h.handle) IS NOT NULL THEN rr.prefix||ARRAY[COALESCE(rr.fixed_handle,h.handle)] END AS url_parts,
  (COALESCE(CASE WHEN COALESCE(rr.fixed_handle,h.handle) IS NOT NULL AND rr.prefix IS NOT NULL THEN up.root OR rr.global_handle END,false))::boolean AS url_root,
  -- Space.settings, the core.space_settings value, for every listed or referenced space; an actor's
  -- settings are its bound attribute value, a space actor's its core.space_settings value; each row's own tier masks it
  CASE WHEN h.ref='actor' THEN COALESCE(actor_settings.value,CASE WHEN 'settings'=ANY(i.actor_fields) THEN s.settings END)
   WHEN 'settings'=ANY(i.fields) THEN s.settings END AS settings,
  -- the actor-only values below are guarded outside their reads, so a space card runs none of them
  CASE WHEN requested_actor.id IS NOT NULL THEN
   h.x_undeclared_fields END::text[] AS undeclared_fields,
  requested_actor.home_id::uuid AS home_id,
  requested_actor.masked_leaves AS masked_leaves,
  (CASE WHEN h.ref='actor' AND 'url'=ANY(a.allowed_fields) THEN a.handle_policy END)::text AS handle_policy,
  -- a user face's names, email and phone, each under its declared field privilege
  (CASE WHEN 'firstName'=ANY(a.allowed_fields) THEN un.first_name END)::text AS first_name,
  (CASE WHEN 'lastName'=ANY(a.allowed_fields) THEN un.last_name END)::text AS last_name,
  (CASE WHEN 'email'=ANY(a.allowed_fields) THEN un.email END)::text AS email,
  (CASE WHEN 'phone'=ANY(a.allowed_fields) THEN un.phone END)::text AS phone,
  CASE WHEN w.save_template THEN h.id IN (
   SELECT t.id FROM template_row t WHERE t.live AND t.root=ANY(ARRAY(
    SELECT r.root FROM root_entitlement r WHERE 'space-flag-save-as-template'=ANY(r.entitlements)
   ))
  ) END::boolean AS template_ready,
  -- the page-read extras above, each only where the row's tier allows the field; an absent value or an unrequested
  -- extra is decided before the tier is looked at, so a card that requested none scans no field list
  (CASE WHEN h.x_kind IS NOT NULL AND a.allowed_fields&&ARRAY['kind','body'] THEN h.x_kind END)::text AS template_kind,
  (CASE WHEN h.x_body_id IS NOT NULL AND 'body'=ANY(a.allowed_fields) THEN h.x_body_id END)::uuid AS body_id,
  (CASE WHEN h.x_provider_id IS NOT NULL AND 'provider'=ANY(a.allowed_fields) THEN h.x_provider_id END)::uuid AS provider_id,
  (CASE WHEN h.x_content_kind IS NOT NULL AND 'contentKind'=ANY(a.allowed_fields) THEN h.x_content_kind END)::text AS content_kind,
  (CASE WHEN h.x_stage_id IS NOT NULL AND 'stage'=ANY(a.allowed_fields) THEN h.x_stage_id END)::uuid AS stage_id,
  (CASE WHEN h.x_stage_name IS NOT NULL AND 'stage'=ANY(a.allowed_fields) THEN h.x_stage_name END)::text AS stage_name,
  -- a space's video call room (the managed room id, else the space's id, with the platform's call base, read once)
  (CASE WHEN w.activity AND s.id IS NOT NULL AND 'activityScore'=ANY(a.allowed_fields) THEN COALESCE(h.x_score,0) END)::bigint AS activity_score,
  (CASE WHEN h.x_entitlements IS NOT NULL AND s.id IS NOT NULL AND 'entitlements'=ANY(a.allowed_fields) THEN h.x_entitlements END)::text[] AS entitlements,
  (CASE WHEN w.video AND s.id IS NOT NULL AND 'videoCallUrl'=ANY(a.allowed_fields) THEN COALESCE(s.settings->>'video_call_room_id',s.id::text) END)::text AS video_call_room,
  (CASE WHEN w.video AND s.id IS NOT NULL AND 'videoCallUrl'=ANY(a.allowed_fields) THEN sqlc.arg(video_call_base_url)::text END)::text AS video_call_base,
  -- the space's settings facts, typed; Space.guidelines/applicationForm; Space.audience (the
  -- parent rights policy fact, mapped by the adapter); each where the row's tier allows the field
  (CASE WHEN 'settings'=ANY(a.allowed_fields) THEN h.x_allow_callouts END)::boolean AS allow_callouts,
  (CASE WHEN 'settings'=ANY(a.allowed_fields) THEN h.x_allow_guests END)::boolean AS allow_guests,
  (CASE WHEN 'settings'=ANY(a.allowed_fields) THEN h.x_allow_platform_support_as_admin END)::boolean AS allow_platform_support_as_admin,
  (CASE WHEN 'settings'=ANY(a.allowed_fields) THEN h.x_allow_subspaces END)::boolean AS allow_subspaces,
  (CASE WHEN 'settings'=ANY(a.allowed_fields) THEN h.x_inherit_membership END)::boolean AS inherit_membership,
  (CASE WHEN 'settings'=ANY(a.allowed_fields) THEN h.x_membership_policy END)::text AS membership_policy,
  (CASE WHEN 'settings'=ANY(a.allowed_fields) THEN h.x_subspace_invites END)::boolean AS subspace_invites,
  (CASE WHEN h.x_guidelines IS NOT NULL AND 'guidelines'=ANY(a.allowed_fields) THEN h.x_guidelines END)::jsonb AS guidelines,
  (CASE WHEN h.x_application_form IS NOT NULL AND 'applicationForm'=ANY(a.allowed_fields) THEN h.x_application_form END)::jsonb AS application_form,
  (CASE WHEN s.id IS NOT NULL AND 'audience'=ANY(a.allowed_fields) THEN (parent_rights_policy.value).string_value END)::text AS parent_rights_policy,
  -- a subspace serves its first phase's sidebar as Space.settings.subspace_sidebar (the phase is the one place it is stored):
  -- Go sets it on the space row's settings, or drops the key when the first phase has none; first_phase holds only the
  -- shown subspaces whose settings are asked, and an actor's own settings value takes no sidebar
  (h.x_phase_owner IS NOT NULL AND (h.ref IS DISTINCT FROM 'actor' OR actor_settings.value IS NULL))::boolean AS subspace_sidebar_phase,
  (CASE WHEN jsonb_typeof(h.x_sidebar)='array' THEN h.x_sidebar END)::jsonb AS subspace_sidebar
 -- D5's join order first, and an actor's
 -- type config and home answer are read by actor rows only
 -- the extras ride on the narrow node row (a fenced subquery keeps the card's join list D5's)
 FROM (SELECT h.*,ex.host AS x_host,ex.kind AS x_kind,ex.body_id AS x_body_id,ex.provider_id AS x_provider_id,ex.content_kind AS x_content_kind,ex.sort_order AS x_sort_order,ex.stage_id AS x_stage_id,ex.stage_name AS x_stage_name,ex.score AS x_score,ex.entitlements AS x_entitlements,
  ex.allow_callouts AS x_allow_callouts,ex.allow_guests AS x_allow_guests,ex.allow_platform_support_as_admin AS x_allow_platform_support_as_admin,
  ex.allow_subspaces AS x_allow_subspaces,ex.inherit_membership AS x_inherit_membership,ex.membership_policy AS x_membership_policy,
  ex.subspace_invites AS x_subspace_invites,ex.guidelines AS x_guidelines,ex.application_form AS x_application_form,
  ud.fields AS x_undeclared_fields,fp.id AS x_phase_owner,fp.sidebar AS x_sidebar
  FROM faces h LEFT JOIN extra ex ON ex.id=h.id
  -- an actor type's unreadable bound fields, and a shown subspace's first phase (held only where settings are asked), by key
  LEFT JOIN (SELECT DISTINCT u.entity_type,u.fields FROM undeclared_by_type u) ud ON ud.entity_type=h.entity_type
  LEFT JOIN (SELECT DISTINCT f.id,f.sidebar FROM first_phase f) fp ON fp.id=h.id OFFSET 0) h
 CROSS JOIN input i CROSS JOIN want w
 LEFT JOIN (SELECT a.id,ans.home_id,ans.masked_leaves FROM actor_set a LEFT JOIN answer ans ON ans.owner=a.id
  WHERE (SELECT cardinality(i.actor_fields)>0 FROM input i) OFFSET 0) requested_actor ON requested_actor.id=h.id AND h.ref='actor'
 LEFT JOIN LATERAL (SELECT sr.id,sr.pinned,sr.sort_order,sr.settings FROM space sr
  WHERE sr.id=CASE WHEN h.entity_type='space' AND NOT h.sp_c THEN h.id END OFFSET 0) sr ON true
 CROSS JOIN LATERAL (SELECT (CASE WHEN h.sp_c THEN h.id ELSE sr.id END)::uuid AS id,(CASE WHEN h.sp_c THEN h.pinned ELSE sr.pinned END)::boolean AS pinned,
  (CASE WHEN h.sp_c THEN h.sort_order ELSE sr.sort_order END)::integer AS sort_order,
  (CASE WHEN h.sp_c THEN h.settings ELSE sr.settings END)::jsonb AS settings) s
 LEFT JOIN root_status rs ON rs.root=h.root
 CROSS JOIN LATERAL (SELECT CASE WHEN h.ref='actor' THEN i.actor_fields ELSE i.fields END AS asked) q
 LEFT JOIN tier a ON a.lead=(h.ref='actor') AND a.entity_type=h.entity_type AND a.privileges=h.privileges
 LEFT JOIN LATERAL (SELECT v.value FROM entity_attribute v
  WHERE v.entity_id=h.id AND v.attribute_type_id=a.settings_attribute AND h.ref='actor' OFFSET 0) actor_settings ON true
 LEFT JOIN LATERAL (SELECT f.value FROM entity_fact f WHERE f.entity_id=s.id AND f.fact_id='parent_rights_policy'
  AND (('isContentPublic'=ANY(q.asked) AND (h.ref IS DISTINCT FROM 'page' OR i.list_public IS NULL))
   OR 'audience'=ANY(a.allowed_fields)) OFFSET 0) parent_rights_policy ON true
 LEFT JOIN promote_default pd ON pd.entity_type=h.entity_type
 LEFT JOIN LATERAL (SELECT f.value FROM entity_fact f WHERE f.entity_id=h.id AND f.fact_id='promote'
  AND 'promote'=ANY(a.allowed_fields) OFFSET 0) promoted ON true
 LEFT JOIN parent_type up ON up.id=h.parent
 LEFT JOIN route_rule rr ON rr.parent_type=up.entity_type AND rr.child_type=h.entity_type AND rr.depth=COALESCE(h.depth,0)
  AND entity_route_kind_matches(rr.child_kind,CASE WHEN rr.child_kind IS NOT NULL THEN public.authz_kind(h.id)::text END)
 -- a user face's names, email and phone in one keyed read, only when one of them is allowed
 LEFT JOIN LATERAL (SELECT u.first_name,u.last_name,u.email,u.phone FROM "user" u
  WHERE u.id=h.id AND h.ref='actor' AND a.allowed_fields&&'{firstName,lastName,email,phone}' OFFSET 0) un ON true
), face_output AS (
 SELECT c.rank,c.id,c.link,c.held,c.ref,c.entity_type,c.handle,c.created_at,c.privileges,
  c.allowed_fields,c.can_known,c.can_true,
  c.status,c.depth,c.is_content_public,c.pinned,c.sort_order,c.member_count,c.own_roles,c.lead_ids,c.url_parts,c.url_root,c.settings,c.host_id,
  c.undeclared_fields,c.masked_leaves,c.handle_policy,c.template_ready,c.home_id,
  c.first_name,c.last_name,c.email,c.phone,
  c.template_kind,c.body_id,c.provider_id,c.content_kind,c.stage_id,c.stage_name,
  c.activity_score,c.entitlements,c.video_call_room,c.video_call_base,
  c.allow_callouts,c.allow_guests,c.allow_platform_support_as_admin,c.allow_subspaces,c.inherit_membership,c.membership_policy,
  c.subspace_invites,c.guidelines,c.application_form,c.parent_rights_policy,c.promote,
  c.subspace_sidebar_phase,c.subspace_sidebar
 FROM card c
 UNION ALL
 -- a reference its reader may not face, and a listed row of a type without a page card: identity only
 SELECT h.rank,h.id,h.link,h.held,NULL::text,h.entity_type,NULL::text,NULL::timestamptz,NULL::public.authz_privilege[],NULL::text[],NULL::text[],NULL::text[],
  NULL::text,NULL::integer,NULL::boolean,NULL::boolean,NULL::integer,NULL::bigint,NULL::text[],NULL::uuid[],NULL::text[],NULL::boolean,NULL::jsonb,NULL::uuid,
  NULL::text[],NULL::text[],NULL::text,NULL::boolean,NULL::uuid,
  NULL::text,NULL::text,NULL::text,NULL::text,
  NULL::text,NULL::uuid,NULL::uuid,NULL::text,NULL::uuid,NULL::text,
  NULL::bigint,NULL::text[],NULL::text,NULL::text,
  NULL::boolean,NULL::boolean,NULL::boolean,NULL::boolean,NULL::boolean,NULL::text,NULL::boolean,NULL::jsonb,NULL::jsonb,
  NULL::text,NULL::boolean,NULL::boolean,NULL::jsonb
 FROM node h WHERE NOT EXISTS(SELECT FROM faces f WHERE f.id=h.id)
 UNION ALL
 SELECT l.rank,l.id,l.link,l.held::text[],NULL::text,e.entity_type,NULL::text,NULL::timestamptz,NULL::public.authz_privilege[],NULL::text[],NULL::text[],NULL::text[],
  NULL::text,NULL::integer,NULL::boolean,NULL::boolean,NULL::integer,NULL::bigint,NULL::text[],NULL::uuid[],NULL::text[],NULL::boolean,NULL::jsonb,NULL::uuid,
  NULL::text[],NULL::text[],NULL::text,NULL::boolean,NULL::uuid,
  NULL::text,NULL::text,NULL::text,NULL::text,
  NULL::text,NULL::uuid,NULL::uuid,NULL::text,NULL::uuid,NULL::text,
  NULL::bigint,NULL::text[],NULL::text,NULL::text,
  NULL::boolean,NULL::boolean,NULL::boolean,NULL::boolean,NULL::boolean,NULL::text,NULL::boolean,NULL::jsonb,NULL::jsonb,
  NULL::text,NULL::boolean,NULL::boolean,NULL::jsonb
 -- each key's type as page_carrier read it, joined once per key: a key without an entity row has none
 FROM listed l JOIN (SELECT DISTINCT c.id,c.entity_type FROM page_carrier c WHERE c.entity_type IS NOT NULL) e ON e.id=l.id
 WHERE NOT (SELECT i.list FROM input i) AND l.id<>ALL((SELECT k.ids FROM base_keys k)::uuid[])
), catalogue_face AS MATERIALIZED (
 -- the page's packs and hubs whose face admits a catalogue field, after the tier
 SELECT f.id,f.entity_type,f.link,f.allowed_fields FROM face_output f
 WHERE f.entity_type IN ('innovation_pack','innovation_hub') AND f.allowed_fields&&'{host,listed,searchVisibility,subdomain,templateCount}'
), catalogue_key AS MATERIALIZED (
 -- each carrier's selected keys, by type and admitted field, once: a carrier with no key is never executed
 SELECT ARRAY(SELECT l.id FROM catalogue_face l WHERE l.entity_type='innovation_pack' AND 'templateCount'=ANY(l.allowed_fields)) AS counted,
  ARRAY(SELECT l.link FROM catalogue_face l WHERE 'host'=ANY(l.allowed_fields)) AS accounts,
  ARRAY(SELECT l.id FROM catalogue_face l WHERE l.entity_type='innovation_pack' AND l.allowed_fields&&'{listed,searchVisibility}') AS packs,
  ARRAY(SELECT l.id FROM catalogue_face l WHERE l.entity_type='innovation_hub' AND l.allowed_fields&&'{listed,searchVisibility,subdomain}') AS hubs
), catalogue_template AS MATERIALIZED (
 -- the templates of the packs whose templateCount the tier admits, read once by their parent keys: a pack whose
 -- templateCount is masked reads no template and asks nothing
 SELECT t.parent_id AS pack,t.id FROM entity t WHERE cardinality((SELECT k.counted FROM catalogue_key k))>0
  AND t.entity_type='template' AND t.parent_id=ANY((SELECT k.counted FROM catalogue_key k)::uuid[])
), catalogue_value AS (
 -- the catalogue facts travel as carriers beside the meta values, each one keyed read of one relation over its selected
 -- keys: the hosting account's owner keyed by the account, the discovery pair and the hub's subdomain
 SELECT a.id,'catalogue_host'::text AS carrier,''::text AS key,a.parent_id AS item,NULL::integer AS item_order,NULL::jsonb AS value,
  NULL::text AS text_value,NULL::text AS detail,NULL::text AS uri,NULL::uuid AS file_id,NULL::text AS file_mime,NULL::bigint AS file_size,
  NULL::boolean[] AS flags
 FROM entity a WHERE cardinality((SELECT k.accounts FROM catalogue_key k))>0
  AND a.entity_type='account' AND a.id=ANY((SELECT k.accounts FROM catalogue_key k)::uuid[])
 UNION ALL
 SELECT k.id,'catalogue','',NULL,NULL,NULL,k.discovery_scope::text,NULL,NULL,NULL,NULL,NULL,ARRAY[k.listed] FROM innovation_pack k
 WHERE cardinality((SELECT c.packs FROM catalogue_key c))>0 AND k.id=ANY((SELECT c.packs FROM catalogue_key c)::uuid[])
 UNION ALL
 SELECT k.id,'catalogue','',NULL,NULL,NULL,k.discovery_scope::text,k.subdomain,NULL,NULL,NULL,NULL,ARRAY[k.listed] FROM innovation_hub k
 WHERE cardinality((SELECT c.hubs FROM catalogue_key c))>0 AND k.id=ANY((SELECT c.hubs FROM catalogue_key c)::uuid[])
 UNION ALL
 -- each pack's templates the caller may READ, asked in one evaluator call and held as one hashed set;
 -- a pack without a readable template has no row
 SELECT t.pack,'catalogue_templates','',NULL,count(*) FILTER (WHERE (t.id IN (SELECT r.target FROM (SELECT ARRAY(SELECT ROW(x.id,'READ')::public.authz_demand
   FROM catalogue_template x) AS list) d,public.authz_evaluate(d.list,false) r(target,privilege,allowed,proofs)
   WHERE cardinality(d.list)>0 AND r.allowed)) IS TRUE)::integer,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL
 FROM catalogue_template t WHERE cardinality((SELECT k.counted FROM catalogue_key k))>0 GROUP BY t.pack
), output AS (
 -- A carrier owns its ID independently of the face next to it. Pair raw rows once for transport.
 SELECT f.*,m.id AS meta_owner,m.carrier AS meta_carrier,m.key AS meta_key,m.item AS meta_item,m.item_order AS meta_order,
  m.value AS meta_value,m.text_value AS meta_text,m.detail AS meta_detail,m.uri AS meta_uri,m.flags AS meta_flags,
  m.file_id AS meta_file_id,m.file_mime AS meta_file_mime,m.file_size AS meta_file_size,
  pr.display_name,pr.tagline,pr.description AS profile_description,pr.location AS profile_location,
  pr.avatar_file_id,pr.avatar_alt,pr.banner_file_id,pr.banner_alt,pr.banner_wide_file_id,pr.banner_wide_alt,pr.card_file_id,pr.card_alt,
  a.id::uuid AS avatar_locator
 FROM (SELECT f.*,row_number() OVER () AS slot FROM face_output f) f
 FULL JOIN (SELECT m.*,row_number() OVER () AS slot FROM (SELECT * FROM meta_value UNION ALL SELECT * FROM catalogue_value) m) m USING (slot)
 LEFT JOIN profile_of pr ON pr.id=f.id AND f.ref IS NOT NULL
 -- Probe the selected actor's own avatar key and resolve the protocol role once.
 LEFT JOIN LATERAL (SELECT l.id FROM link l WHERE f.ref='actor' AND 'avatar'=ANY(f.allowed_fields)
  AND l.owner_entity_id=f.id AND l.file_id=pr.avatar_file_id
  AND l.role=(SELECT public.link_protocol_role('mxc_avatar')) OFFSET 0) a ON true
)
SELECT i.filters_valid,s.cursor_valid,COALESCE(cardinality(s.root_privileges)>0,false)::boolean AS root_visible,s.ended,COALESCE(s.order_name,'preorder')::text AS order_name,
 l.rank,l.id,l.link,l.held,l.entity_type,l.ref,l.handle,l.created_at,
 l.display_name,l.tagline,l.profile_description,l.profile_location,
 l.avatar_file_id,l.avatar_alt,l.banner_file_id,l.banner_alt,l.banner_wide_file_id,l.banner_wide_alt,l.card_file_id,l.card_alt,
 bm.content_metadata::jsonb AS banner_metadata,
 l.privileges::text[] AS privileges,l.allowed_fields::text[] AS allowed_fields,l.can_known::text[] AS can_known,l.can_true::text[] AS can_true,
 l.status,l.depth,l.is_content_public,l.pinned,l.sort_order,l.member_count,
 l.own_roles::text[] AS own_roles,l.lead_ids::uuid[] AS lead_ids,
 l.url_parts::text[] AS url_parts,l.url_root,COALESCE((SELECT r.depth FROM route r),0)::integer AS locator_depth,
 l.settings::jsonb AS settings,l.host_id,t.total,
 l.undeclared_fields::text[] AS undeclared_fields,l.masked_leaves::text[] AS masked_leaves,
 l.handle_policy,l.template_ready,l.meta_flags,l.home_id,l.avatar_locator,
 l.first_name,l.last_name,l.email,l.phone,
 -- An unlimited limit sorts above any depth. A missing limit row yields false.
 COALESCE((false,l.depth)<(SELECT t.max_depth IS NULL,t.max_depth FROM entity_type_allowed_hierarchy t
  WHERE t.parent_type='space' AND t.child_type='space'
   AND (SELECT 'createSubspace'=ANY(i.can) FROM input i)),false)::boolean AS child_admitted,
 l.template_kind,l.body_id,l.provider_id,l.content_kind,l.stage_id,l.stage_name,
 l.activity_score,l.entitlements::text[] AS entitlements,l.video_call_room,l.video_call_base,
 l.allow_callouts,l.allow_guests,l.allow_platform_support_as_admin,l.allow_subspaces,l.inherit_membership,l.membership_policy,
 l.subspace_invites,l.guidelines::jsonb AS guidelines,l.application_form::jsonb AS application_form,
 l.parent_rights_policy,pa.last AS last_participated_at,
 l.meta_owner,COALESCE(l.meta_carrier,'')::text AS meta_carrier,l.meta_key,
 l.meta_item,l.meta_order,l.meta_value,l.meta_text,l.meta_detail,l.meta_uri,
 l.meta_file_id,l.meta_file_mime,l.meta_file_size,COALESCE(r.kind::text,'')::text AS room_kind,
 COALESCE(r.message_count,0)::integer AS room_message_count,r.last_message_at AS room_last_message_at,l.promote,labels.tags,labels.profile_names,labels.profile_values,
 (ar.id IS NOT NULL)::boolean AS archived,l.subspace_sidebar_phase,l.subspace_sidebar
FROM input i LEFT JOIN status s ON true LEFT JOIN total t ON true LEFT JOIN output l ON true LEFT JOIN archived_of ar ON ar.id=l.id
 LEFT JOIN face_labels labels ON labels.entity_id=l.id
 LEFT JOIN participation pa ON pa.id=l.id AND l.ref='page'
 LEFT JOIN banner_metadata bm ON bm.id=l.banner_file_id
 LEFT JOIN LATERAL (SELECT r.kind,r.message_count,r.last_message_at FROM room r
  WHERE r.id=l.id AND l.entity_type='room' AND i.read_privilege=ANY(l.privileges)
   AND sqlc.arg(room_summary)::boolean AND l.allowed_fields&&'{kind,messageCount,lastMessageAt}' OFFSET 0) r ON true

ORDER BY l.rank NULLS LAST,l.id;


-- name: ReadPollPage :many
-- A page explicitly selecting named poll voters adds them to its ordinary actor batch.
WITH RECURSIVE route AS MATERIALIZED (
 SELECT p.id,p.depth FROM public.entity_by_path(sqlc.narg(handles)::text[]) p(id,entity_type,handle,depth) ORDER BY p.depth DESC LIMIT 1
), input AS MATERIALIZED (
 SELECT COALESCE(sqlc.narg(root)::uuid,(SELECT r.id FROM route r)) AS root,sqlc.arg(require_root)::boolean AS require_root,
  -- a node document's lists walk, to their own bound, below a root of the type declaring them (010 R42, R45), never another
  GREATEST(sqlc.arg(max_depth)::integer,v.list_depth) AS max_depth,
  sqlc.arg(include_root)::boolean AS include_root,v.valid AS filters_valid,
  -- An empty global kinds list selects no faces. A scoped empty list excludes only its scoped types.
  CASE WHEN v.valid AND cardinality(sqlc.narg(kinds)::text[])=0 AND sqlc.narg(kind_types)::text[] IS NULL THEN '{}'
   WHEN v.valid THEN sqlc.narg(types)::text[]::public.authz_entity_type[] END AS types,
  CASE WHEN v.valid THEN sqlc.narg(kinds)::text[]::public.authz_entity_kind[] END AS kinds,sqlc.narg(after)::uuid AS after,
  CASE WHEN v.list_depth IS NULL THEN sqlc.arg(first)::bigint ELSE sqlc.arg(list_first)::bigint END AS first,
  -- stop descent at these types below the root, listing their faces only if selected
  CASE WHEN v.valid THEN COALESCE(sqlc.narg(stop_at)::text[],'{}')::public.authz_entity_type[] END AS stop_at,
  CASE WHEN v.valid THEN sqlc.narg(kind_types)::text[]::public.authz_entity_type[] END AS kind_types,sqlc.arg(welcome_only)::boolean AS welcome_only,
  sqlc.arg(fields)::text[]::public.authz_read_field[] AS fields,sqlc.arg(can)::text[] AS can,
  sqlc.narg(actor_fields)::text[]::public.authz_read_field[] AS actor_fields,sqlc.arg(parents)::boolean AS parents,sqlc.arg(list)::boolean AS list,sqlc.narg(statuses)::text[] AS statuses,
  sqlc.arg(leads)::boolean AS leads,sqlc.narg(actors)::uuid[] AS actors,sqlc.narg(ids)::uuid[] AS ids,
  sqlc.arg(filter_keys)::text[] AS filter_keys,sqlc.narg(order_name)::text AS order_name,sqlc.arg(host)::boolean AS host,sqlc.arg(total)::boolean AS total,sqlc.arg(membership)::boolean AS membership,sqlc.narg(most_active_days)::bigint AS most_active_days,
  sqlc.arg(recent)::boolean AS recent,sqlc.arg(newest)::boolean AS newest,sqlc.narg(list_public)::boolean AS list_public,sqlc.arg(include_children)::boolean AS include_children,
  sqlc.narg(list_account)::uuid AS list_account,sqlc.narg(list_account_of)::uuid AS account_of,sqlc.narg(host_rule)::public.authz_privilege AS host_rule,
  sqlc.arg(parent_membership_status)::boolean AS parent_membership_status,
  sqlc.arg(spaces_content)::boolean AS spaces_content,
  sqlc.narg(reference_paths)::text[] AS reference_paths,
  sqlc.arg(meta_only)::boolean AS meta_only,sqlc.narg(meta_tiers)::jsonb AS meta_tiers,
  sqlc.narg(meta_choice_types)::jsonb AS meta_choice_types,sqlc.narg(meta_link_tiers)::jsonb AS meta_link_tiers,
  'READ'::public.authz_privilege AS read_privilege,bound_actor() AS actor,platform_id() AS platform
 -- an absent filter is valid without reading its enum's labels from the catalog
 FROM (SELECT (sqlc.narg(types)::text[] IS NULL OR sqlc.narg(types)::text[] <@ enum_range(NULL::public.authz_entity_type)::text[])
  AND (sqlc.narg(kinds)::text[] IS NULL OR sqlc.narg(kinds)::text[] <@ enum_range(NULL::public.authz_entity_kind)::text[])
  AND (sqlc.narg(kind_types)::text[] IS NULL OR sqlc.narg(kind_types)::text[] <@ enum_range(NULL::public.authz_entity_type)::text[])
  AND (sqlc.narg(stop_at)::text[] IS NULL OR sqlc.narg(stop_at)::text[] <@ enum_range(NULL::public.authz_entity_type)::text[]) AS valid,
  (SELECT (sqlc.narg(depths)::integer[])[array_position(sqlc.narg(depth_types)::text[],e.entity_type::text)]
   FROM entity e WHERE e.id=sqlc.narg(root)::uuid) AS list_depth) v
), walk AS MATERIALIZED (
 SELECT b.rank::bigint AS rank,b.id::uuid AS id,b.parent_id::uuid AS link,b.privileges::public.authz_privilege[] AS held,
  b.cursor_valid::boolean AS cursor_valid,b.ended::boolean AS ended,
  count(*) FILTER (WHERE b.rank>0) OVER () AS found
 FROM (SELECT * FROM input WHERE filters_valid AND NOT list AND root IS NOT NULL OFFSET 0) i
 CROSS JOIN LATERAL public.authz_subtree_batch(i.root,i.require_root,i.max_depth,i.include_root,i.types,
  '{READ,READ_META}'::public.authz_privilege[],i.after,false,(i.first+1)::integer,i.stop_at,i.kinds,i.kind_types,i.welcome_only) b(rank,id,depth,parent_id,privileges,cursor_valid,visited,resume_after,ended)
), member_anchors AS MATERIALIZED (
 -- One active entry-credential set, including anchors at every depth.
 SELECT e.id,e.parent_id,e.entity_type,e.handle,e.created_at,s.pinned,s.sort_order,s.settings
 FROM input i JOIN entity_type_config cfg ON cfg.entity_type='space' JOIN credential c ON c.actor_id=i.actor
  AND c.role::public.authz_relation=cfg.membership_entry_role AND (c.expires_at IS NULL OR c.expires_at>now())
 CROSS JOIN LATERAL (SELECT e.* FROM entity e WHERE e.id=c.resource_id AND e.entity_type=cfg.entity_type OFFSET 0) e
 CROSS JOIN LATERAL (SELECT s.* FROM space s WHERE s.id=e.id OFFSET 0) s
 WHERE (SELECT x.list AND x.membership AND x.root IS NULL FROM input x)
  AND e.authoring_scope_id IS NULL AND (i.statuses IS NULL OR
  (SELECT (f.value).string_value FROM entity_fact f
   WHERE f.entity_id=CASE WHEN e.parent_id=i.platform THEN e.id ELSE e.parent_id END AND f.fact_id='visibility')=ANY(i.statuses))
), parent_targets AS MATERIALIZED (
 SELECT p.id,p.settings,NULL::timestamptz AS anchor_created,i.host_rule AS privilege
 FROM input i CROSS JOIN LATERAL (SELECT s.id,s.settings FROM space s
  WHERE i.list AND (i.account_of IS NULL OR i.host_rule IS NOT NULL) AND s.id=COALESCE(i.root,i.account_of) OFFSET 0) p
 UNION ALL
 SELECT a.id,a.settings,a.created_at,NULL FROM input i,member_anchors a WHERE i.include_children
), parent_verdicts AS MATERIALIZED (
 -- The direct parent, membership scopes and editor host use the same admission batch.
 SELECT p.id,p.settings,p.anchor_created,v.allowed
 FROM (SELECT array_agg(ROW(id,COALESCE(privilege,(SELECT read_privilege FROM input)))::public.authz_demand) AS asks
  FROM parent_targets HAVING count(*)>0) d
 CROSS JOIN LATERAL public.authz_evaluate(d.asks,false) v(target,privilege,allowed,proofs)
 JOIN parent_targets p ON p.id=v.target AND (p.privilege IS NULL OR p.privilege=v.privilege)
), list_order AS MATERIALIZED (
 -- a spaces list: the top level promoted first, then by creation, or newest first with no promoted group (the admin
 -- lists, legacy 77fb57b60 platform.admin.service.ts:49-62), or a space's children in its sort_mode,
 -- the parent admitted alone first by F1 (a face-only, hidden or unknown parent lists nothing);
 -- a face-only row is listed only when every filter used is a declared read_meta_filter
 SELECT CASE WHEN i.recent THEN 'recent' WHEN i.most_active_days IS NOT NULL THEN 'most_active' WHEN i.root IS NULL AND i.newest THEN 'newest' WHEN i.root IS NULL THEN 'created' WHEN p.settings->>'sort_mode'='custom' THEN 'CUSTOM' ELSE 'ALPHABETICAL' END AS name,
  CASE WHEN i.account_of IS NOT NULL THEN p.allowed IS TRUE ELSE i.root IS NULL OR p.allowed END AS open,
  NOT i.recent AND i.filter_keys<@ARRAY(SELECT jsonb_array_elements_text(cfg.options->'read_meta_filters')) AS meta_ok,
  -- a PLATFORM_LIST_SPACES holder gets the exact total of the filtered, admitted set; it never selects rows
  CASE WHEN i.root IS NULL AND i.account_of IS NULL AND i.total THEN EXISTS(SELECT FROM public.authz_evaluate(
   ARRAY[ROW(i.platform,'PLATFORM_LIST_SPACES')::public.authz_demand],false) v WHERE v.allowed) ELSE false END AS holder
 FROM input i JOIN entity_type_config cfg ON cfg.entity_type='space' LEFT JOIN parent_verdicts p ON p.id=COALESCE(i.root,i.account_of)
 WHERE i.list AND (i.root IS NULL OR p.id IS NOT NULL)
), participation AS MATERIALIZED (
 -- Gate the scan itself: an unrequested recent list reads no activity entry.
 SELECT a.scope_id AS id,max(a.created_at)::timestamptz AS last FROM input i JOIN activity a ON a.actor_id=i.actor
  AND a.created_at>=CASE WHEN sqlc.arg(recent)::boolean THEN '-infinity'::timestamptz END
 WHERE sqlc.arg(recent)::boolean
 GROUP BY a.scope_id
), child_scopes AS MATERIALIZED (
 -- Direct children share one candidate path, including the admitted anchor scopes.
 SELECT COALESCE(i.root,i.platform) AS parent,NULL::timestamptz AS anchor_created,NULL::uuid AS anchor_id,o.name,
  i.root IS NULL AS top_level
 FROM input i JOIN list_order o ON o.open
 WHERE NOT i.membership AND NOT i.recent AND i.most_active_days IS NULL AND i.list_account IS NULL AND i.account_of IS NULL
 UNION ALL
 SELECT a.id,a.anchor_created,a.id,CASE WHEN a.settings->>'sort_mode'='custom' THEN 'CUSTOM' ELSE 'ALPHABETICAL' END,false
 FROM parent_verdicts a WHERE a.allowed AND a.anchor_created IS NOT NULL
), host_chain AS (
 SELECT h.id,h.parent_id,0 AS depth FROM input i JOIN list_order o ON o.open
 CROSS JOIN LATERAL (SELECT e.id,e.parent_id FROM entity e WHERE e.id=i.account_of OFFSET 0) h
 WHERE i.account_of IS NOT NULL
 UNION ALL
 SELECT p.id,p.parent_id,h.depth+1 FROM host_chain h
 CROSS JOIN LATERAL (SELECT e.id,e.parent_id FROM entity e WHERE e.id=h.parent_id OFFSET 0) p
 WHERE h.parent_id<>h.id
), account_spaces AS (
 -- An account's indexed roots and their descendants. Only the cursor keys are needed before READ.
 SELECT e.*::entity AS stored
 FROM (SELECT i.list_account,i.account_of FROM input i JOIN list_order o ON o.open
  WHERE i.list_account IS NOT NULL OR i.account_of IS NOT NULL OFFSET 0) i
 CROSS JOIN LATERAL (SELECT s.id FROM space s WHERE s.account_id=COALESCE(i.list_account,(
  SELECT root.account_id FROM host_chain h
  CROSS JOIN LATERAL (SELECT s.account_id FROM space s WHERE s.id=h.id AND s.account_id IS NOT NULL OFFSET 0) root
  ORDER BY h.depth DESC LIMIT 1
 )) OFFSET 0) s
 CROSS JOIN LATERAL (SELECT e.* FROM entity e WHERE e.id=s.id AND e.authoring_scope_id IS NULL OFFSET 0) e
 UNION ALL
 SELECT e.* FROM account_spaces a
 CROSS JOIN LATERAL (SELECT e.*::entity AS stored FROM entity e
  WHERE e.parent_id=(a.stored).id AND e.entity_type=(a.stored).entity_type AND e.id<>e.parent_id AND e.authoring_scope_id IS NULL OFFSET 0) e
), child_entities AS MATERIALIZED (
 SELECT e.id,e.parent_id,e.entity_type,e.handle,e.created_at,g.name,g.top_level,g.anchor_created,g.anchor_id
 FROM input i,child_scopes g
 CROSS JOIN LATERAL (SELECT e.id,e.parent_id,e.entity_type,e.handle,e.created_at,e.authoring_scope_id FROM entity e
  WHERE e.parent_id=g.parent AND e.entity_type='space' AND e.id<>e.parent_id OFFSET 0) e
 WHERE (NOT g.top_level OR e.authoring_scope_id IS NULL)
 AND (NOT i.include_children OR NOT EXISTS(SELECT FROM member_anchors a WHERE a.id=e.id))
), child_spaces AS MATERIALIZED (
 SELECT s.id,s.pinned,s.sort_order,s.settings FROM space s
 WHERE s.id=ANY(ARRAY(SELECT e.id FROM child_entities e))
), top_level_facts AS MATERIALIZED (
 -- Only top-level ordering needs these facts, keyed together and carried through to the admitted cards.
 SELECT f.entity_id,max((f.value).string_value) AS vis,bool_or((f.value).boolean_value) AS promote FROM entity_fact f
 WHERE f.entity_id=ANY(ARRAY(SELECT e.id FROM child_entities e WHERE e.top_level))
  AND f.fact_id IN ('visibility','promote') GROUP BY f.entity_id
), space_candidates AS (
 SELECT e.id,e.parent_id AS link,s.pinned,s.sort_order,s.settings,e.name='ALPHABETICAL' AS pr_c,pr.*::profile AS stored_profile,
  e.entity_type AS etype,e.handle,e.created_at,v.vis,e.anchor_created,e.anchor_id,e.name,true AS child,e.name='created' AND v.promote IS NOT TRUE AS unpromoted
 FROM input i,child_entities e JOIN child_spaces s USING(id)
 -- an alphabetical list reads every candidate's profile to order it: read it once here and carry it to the card (a NULL key
 -- reads nothing for the other orders)
 LEFT JOIN LATERAL (SELECT p.* FROM profile p WHERE p.entity_id=CASE WHEN e.name='ALPHABETICAL' THEN e.id END OFFSET 0) pr ON true
 LEFT JOIN top_level_facts v ON e.top_level AND v.entity_id=e.id
 WHERE NOT e.top_level OR v.vis=ANY(i.statuses)
 UNION ALL
 SELECT a.id,a.parent_id,a.pinned,a.sort_order,a.settings,false,NULL::profile,a.entity_type,a.handle,a.created_at,NULL,
  a.created_at,a.id,'created',false,true FROM member_anchors a
 UNION ALL
 SELECT a.id,a.parent_id,NULL,NULL,NULL,false,NULL::profile,a.entity_type,a.handle,a.created_at,NULL,
  NULL,NULL,'created',false,true
 -- Keep the recursive estimate out of the shared prepared plan.
 FROM unnest(ARRAY(SELECT a.stored FROM account_spaces a)) a
), candidate AS MATERIALIZED (
 -- Anchor groups keep created_at,id. Independent child lists are also ordered: CUSTOM by sort_order,
 -- otherwise pinned by sort_order followed by unpinned in Unicode root order. UUID breaks every tie.
 SELECT row_number() OVER (ORDER BY c.anchor_created,c.anchor_id,c.child,c.unpromoted,
   CASE WHEN c.name='created' THEN c.created_at END,CASE WHEN c.name='newest' THEN c.created_at END DESC,
   CASE WHEN c.name='newest' THEN c.id END DESC,CASE WHEN c.name='ALPHABETICAL' THEN NOT c.pinned END,
   CASE WHEN c.name='CUSTOM' OR c.name='ALPHABETICAL' AND c.pinned THEN c.sort_order END,
   CASE WHEN c.name='ALPHABETICAL' AND NOT c.pinned THEN (c.stored_profile).display_name END COLLATE "und-x-icu",c.id) AS pos,
  c.id,c.link,c.pinned,c.sort_order,c.settings,c.pr_c,c.stored_profile,c.etype,c.handle,c.created_at,c.vis
 FROM input i,space_candidates c
 WHERE i.list_public IS NULL OR COALESCE((SELECT (f.value).string_value='inherit' FROM entity_fact f
   WHERE f.entity_id=c.id AND f.fact_id='parent_rights_policy'),false)=i.list_public
 UNION ALL
 -- the most active: levels 0 and 1 ranked by each space's own visible events in the window, less the
 -- platform policy's excluded types (an absent policy refuses), legacy space.service.ts:880-913; a subspace takes its
 -- top-level parent's visibility. The window comes from the parameter itself, so an unrequested list reads no activity
 -- entry
 SELECT row_number() OVER (ORDER BY m.score DESC,CASE WHEN o.name='created' THEN e.created_at END,CASE WHEN o.name='ALPHABETICAL' THEN NOT s.pinned END,
   CASE WHEN o.name='CUSTOM' OR o.name='ALPHABETICAL' AND s.pinned THEN s.sort_order END,
   CASE WHEN o.name='ALPHABETICAL' AND NOT s.pinned THEN pr.display_name END COLLATE "und-x-icu",e.id),
  e.id,e.parent_id,s.pinned,s.sort_order,s.settings,o.name='ALPHABETICAL',pr.*::profile,
  e.entity_type,e.handle,e.created_at,NULL
 FROM input i JOIN list_order o ON o.open JOIN (SELECT a.scope_id,count(*) AS score FROM entity_type_config cfg
   CROSS JOIN LATERAL public.space_activity_policy(cfg.options) p
   JOIN activity a ON a.created_at>=now()-sqlc.narg(most_active_days)::bigint*interval '1 day' AND a.visibility AND a.type<>ALL(p.excluded)
   WHERE (SELECT x.list AND x.most_active_days IS NOT NULL FROM input x)
    AND cfg.entity_type='platform' GROUP BY a.scope_id) m ON true
  CROSS JOIN LATERAL (SELECT e.* FROM entity e WHERE e.id=m.scope_id AND e.entity_type='space' OFFSET 0) e
  CROSS JOIN LATERAL (SELECT s.* FROM space s WHERE s.id=e.id OFFSET 0) s
 LEFT JOIN LATERAL (SELECT p.* FROM profile p WHERE p.entity_id=CASE WHEN o.name='ALPHABETICAL' THEN e.id END OFFSET 0) pr ON true
 WHERE NOT i.membership AND NOT i.recent AND i.most_active_days IS NOT NULL AND (i.root IS NOT NULL OR e.authoring_scope_id IS NULL
  AND (e.parent_id=i.platform OR (SELECT x.parent_id FROM entity x WHERE x.id=e.parent_id)=i.platform) AND (SELECT (f.value).string_value FROM entity_fact f
   WHERE f.entity_id=CASE WHEN e.parent_id=i.platform THEN e.id ELSE e.parent_id END AND f.fact_id='visibility')=ANY(i.statuses))
 UNION ALL
 -- recent participation (legacy me.service.ts:366-405): the spaces at any depth the actor holds the space type's
 -- declared entry role on directly (the membership arm's rule), by its own latest activity there, latest first; the chunks
 -- READ-filter them before the limit
 SELECT row_number() OVER (ORDER BY r.last DESC,e.id),e.id,e.parent_id,s.pinned,s.sort_order,s.settings,false,NULL::profile,
  e.entity_type,e.handle,e.created_at,NULL
 FROM input i JOIN list_order o ON o.open JOIN participation r ON true
  CROSS JOIN LATERAL (SELECT e.* FROM entity e WHERE e.id=r.id AND e.entity_type='space' OFFSET 0) e
  CROSS JOIN LATERAL (SELECT s.* FROM space s WHERE s.id=e.id OFFSET 0) s
 WHERE i.recent AND EXISTS(SELECT FROM entity_type_config cfg JOIN credential c ON c.actor_id=i.actor AND c.resource_id=e.id
   AND c.role::public.authz_relation=cfg.membership_entry_role AND (c.expires_at IS NULL OR c.expires_at>now())
  WHERE cfg.entity_type='space')
), chunk(k,id,pos,held,listed,hi,found,cursor_ok) AS (
 -- F1 in chunks of first+1, each twice the last, after the cursor row, until first+1 rows are listed or no candidate
 -- lies beyond; the order match and the cursor row's candidacy are checked before the first, whose one call also decides
 -- the cursor row: its verdict gates the rest.
 -- Keep only paging keys and verdicts in the recursive rows. Card values are joined after the page is cut.
 SELECT 0,NULL::uuid,NULL::bigint,NULL::public.authz_privilege[],false,COALESCE(c.pos,0),0::bigint,
  i.after IS NULL OR i.order_name=o.name AND c.pos IS NOT NULL
 FROM input i JOIN list_order o ON o.open LEFT JOIN candidate c ON c.id=i.after
 UNION ALL
 SELECT w.k+1,d.id,d.pos,d.held,d.listed,w.hi+((i.first+1)<<w.k),w.found+count(*) FILTER (WHERE d.listed AND d.pos>w.hi) OVER (),
  CASE WHEN w.k=0 AND i.after IS NOT NULL THEN bool_or(d.listed AND d.id=i.after) OVER () ELSE w.cursor_ok END
 FROM chunk w CROSS JOIN input i CROSS JOIN list_order o CROSS JOIN LATERAL (
  SELECT NULL::uuid AS id,NULL::bigint AS pos,NULL::public.authz_privilege[] AS held,false AS listed
  UNION ALL
  SELECT c.id,c.pos,a.held,a.listed
  FROM (SELECT v.target,array_agg(v.privilege ORDER BY v.privilege) FILTER (WHERE v.allowed) AS held,
    coalesce(bool_or(v.allowed AND (v.privilege='READ' OR o.meta_ok)),false) AS listed
   FROM public.authz_evaluate(ARRAY(SELECT ROW(c.id,p.privilege)::public.authz_demand
    FROM candidate c CROSS JOIN (VALUES ('READ'::public.authz_privilege),('READ_META')) p(privilege)
    WHERE c.pos>w.hi AND c.pos<=w.hi+((i.first+1)<<w.k) OR w.k=0 AND c.id=i.after),false) v(target,privilege,allowed,proofs)
   GROUP BY v.target) a JOIN candidate c ON c.id=a.target) d
 WHERE w.id IS NULL AND w.cursor_ok AND w.found<=i.first AND EXISTS(SELECT FROM candidate c WHERE c.pos>w.hi)
), status AS MATERIALIZED (
 SELECT w.cursor_valid,w.held::text[] AS root_privileges,w.ended,w.found,NULL::text AS order_name FROM walk w WHERE w.rank=0
 UNION ALL SELECT true,NULL,true,0,NULL FROM input i WHERE i.root IS NULL AND NOT i.list
 UNION ALL
 -- the list's status: the last step's cursor answer, ended when no candidate lies beyond the last decided position
 SELECT l.cursor_ok,CASE WHEN o.open THEN '{READ}'::text[] ELSE '{}' END,NOT EXISTS(SELECT FROM candidate c WHERE c.pos>l.hi),l.found,o.name
 FROM list_order o LEFT JOIN LATERAL (SELECT * FROM chunk w WHERE w.id IS NULL ORDER BY w.k DESC LIMIT 1) l ON true
 UNION ALL SELECT true,'{}',true,0,NULL FROM input i WHERE i.list AND NOT EXISTS(SELECT FROM list_order)
), total AS MATERIALIZED (
 -- the holder's total: every candidate's listing verdict by the same rule as the chunks, in one call made only for a holder
 SELECT CASE WHEN o.holder THEN (SELECT count(DISTINCT v.target) FROM public.authz_evaluate(ARRAY(SELECT ROW(c.id,p.privilege)::public.authz_demand
   FROM candidate c CROSS JOIN (VALUES ('READ'::public.authz_privilege),('READ_META')) p(privilege)),false) v(target,privilege,allowed,proofs)
  WHERE v.allowed AND (v.privilege='READ' OR o.meta_ok)) END::bigint AS total
 FROM list_order o
), listed AS MATERIALIZED (
 SELECT l.rank,l.id,l.link,l.held,l.pinned,l.sort_order,l.settings,l.pr_c,l.stored_profile,l.etype,l.handle,
  l.created_at,l.vis FROM (
  SELECT w.rank,w.id,w.link,w.held,NULL::boolean AS pinned,NULL::integer AS sort_order,
   NULL::jsonb AS settings,NULL::boolean AS pr_c,NULL::profile AS stored_profile,
   NULL::public.authz_entity_type AS etype,NULL::text AS handle,NULL::timestamptz AS created_at,NULL::text AS vis
  FROM walk w WHERE w.rank>0
  UNION ALL
  SELECT p.rank,c.id,c.link,p.held,c.pinned,c.sort_order,c.settings,c.pr_c,c.stored_profile,
   c.etype,c.handle,c.created_at,c.vis
  FROM (SELECT row_number() OVER (ORDER BY c.pos) AS rank,c.id,c.pos,c.held FROM chunk c,input i,status s
   WHERE c.listed AND c.id IS DISTINCT FROM i.after AND s.cursor_valid AND s.order_name IS NOT NULL
   ORDER BY c.pos LIMIT (SELECT i.first+1 FROM input i)) p JOIN candidate c ON c.id=p.id AND c.pos=p.pos
  UNION ALL
  -- rows read by id (the template reads' page): their own verdicts decide their fields, never a walk's
  SELECT x.n,x.id,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL FROM input i,unnest(i.ids) WITH ORDINALITY x(id,n)) l,input i
 WHERE l.rank<=i.first+1
 UNION ALL
 -- a walked spaces post the reader may READ admits its selected spaces with the page rows, unranked, before
 -- the one face pass: AUTO the live host's direct children, CUSTOM its item references to live spaces (ReadPostFace keeps
 -- order, account and READ). Each distinct host or post is read by key once; a space the walk holds is not added again.
 SELECT DISTINCT ON (t.id) NULL::bigint,t.id,t.parent_id,NULL::public.authz_privilege[],NULL::boolean,NULL::integer,NULL::jsonb,
  NULL::boolean,NULL::profile,t.entity_type,t.handle,t.created_at,NULL::text
 FROM (SELECT DISTINCT w.link AS host,CASE WHEN p.mode='custom' THEN w.id END AS post FROM walk w
  CROSS JOIN LATERAL (SELECT COALESCE(p.settings#>>'{selection,mode}','auto') AS mode FROM post p
   WHERE p.id=w.id AND p.content_kind='spaces' OFFSET 0) p
  WHERE (SELECT i.spaces_content FROM input i) AND w.rank>0 AND 'READ'=ANY(w.held)) s
 CROSS JOIN LATERAL (SELECT FROM entity h WHERE h.id=s.host AND h.entity_type='space' AND h.authoring_scope_id IS NULL OFFSET 0) h
 CROSS JOIN LATERAL (SELECT c.id,c.parent_id,c.entity_type,c.handle,c.created_at FROM entity c
   WHERE s.post IS NULL AND c.parent_id=s.host AND c.entity_type='space' AND c.id<>c.parent_id
  UNION ALL
  SELECT c.id,c.parent_id,c.entity_type,c.handle,c.created_at FROM entity_reference x
   CROSS JOIN LATERAL (SELECT c.* FROM entity c WHERE c.id=x.target_entity_id AND c.entity_type='space'
    AND c.authoring_scope_id IS NULL OFFSET 0) c
   WHERE x.owner_entity_id=s.post AND x.role='item') t
 WHERE t.id<>ALL(ARRAY(SELECT w.id FROM walk w WHERE w.rank>0))
), page_carrier AS MATERIALIZED (
 -- List rows already carry the columns, and the walk and id arms read only their own entity keys.
 SELECT l.rank AS o,l.id,CASE WHEN l.etype IS NULL THEN e.parent_id ELSE l.link END AS link,COALESCE(l.link,e.parent_id) AS out_link,l.held,
  COALESCE(l.etype,e.entity_type) AS entity_type,COALESCE(l.handle,e.handle) AS handle,COALESCE(l.created_at,e.created_at) AS created_at,
  l.pinned IS NOT NULL AS sp_c,l.pinned,l.sort_order,l.settings,COALESCE(l.pr_c,false) AS pr_c,l.stored_profile,l.vis,e.created_by
 FROM listed l LEFT JOIN LATERAL (SELECT e.parent_id,e.entity_type,e.handle,e.created_at,e.created_by FROM entity e WHERE l.etype IS NULL AND e.id=l.id OFFSET 0) e ON true
), page_declaration AS MATERIALIZED (
 -- Read each present type by key. Face rules downstream reuse these same declarations.
 SELECT cfg.* FROM (SELECT DISTINCT p.entity_type FROM page_carrier p) t
 CROSS JOIN LATERAL (-- Seek the requested type once. An equality scan can otherwise re-read the tiny registry for every distinct type. A face
-- read's declaration rows carry only the columns it reads (declaration_columns).
SELECT c.* FROM (SELECT c.entity_type,c.is_actor,c.options,c.requires_profile,c.read_meta_fields,c.read_projection,c.read_can_rules,
 c.read_field_privileges,c.platform_read_fields,c.read_reference_privileges
 FROM entity_type_config c WHERE c.entity_type>=t.entity_type
 ORDER BY c.entity_type LIMIT 1) c WHERE c.entity_type=t.entity_type
) cfg
), base AS MATERIALIZED (
 SELECT p.* FROM page_carrier p JOIN page_declaration cfg ON cfg.entity_type=p.entity_type
 WHERE cfg.read_meta_fields IS NOT NULL OR (SELECT meta_only FROM input) AND NOT cfg.is_actor
  -- The selected GenericNode.privileges face adds only the addressed non-actor root or its direct knowledge-base child.
  OR NOT cfg.is_actor AND (
    p.id=sqlc.narg(root)::uuid OR (p.entity_type='knowledge_base' AND p.link=sqlc.narg(root)::uuid))
    AND 'privileges'=ANY(sqlc.arg(fields)::text[]) AND 'can.privileges'=ANY(sqlc.arg(can)::text[])
), lead AS MATERIALIZED (
 -- the page spaces' live lead credentials, read once for the lead references and each card's lead ids
 SELECT c.resource_id,c.actor_id FROM (SELECT c.resource_id,c.actor_id FROM credential c
   WHERE c.resource_id=ANY(ARRAY(SELECT p.id FROM base p)) AND c.role::public.authz_relation='lead'
    AND (c.expires_at IS NULL OR c.expires_at>now()) OFFSET 0) c
 -- each selection gate is decided once for the statement (a one-time filter), never joined per row
 WHERE (SELECT x.leads FROM input x)
), base_keys AS MATERIALIZED (
 -- the page rows' keys as one array for the statement
 SELECT ARRAY(SELECT b.id FROM base b) AS ids
), reference_roles AS MATERIALIZED (
 -- Keep the requested role keys and policy together for all owners: one row per role.
 SELECT r.name,r.allowed_entity_types AS allowed,r.options->'selected_reference' AS projection,
  ARRAY(SELECT jsonb_array_elements_text(r.options->'target_types')) AS targets
 FROM input i CROSS JOIN LATERAL (
  SELECT r.name,r.allowed_entity_types,r.options FROM attribute_type r
  WHERE r.namespace='entity_reference.role' AND r.name=ANY(i.fields::text[]) OFFSET 0
 ) r
), stored_edges AS MATERIALIZED (
 SELECT p.id,r.role,r.target_entity_id,d.projection,d.targets
 FROM base p CROSS JOIN LATERAL (SELECT r.role,r.target_entity_id FROM entity_reference r
  WHERE r.owner_entity_id=p.id AND r.role=ANY(ARRAY(SELECT d.name FROM reference_roles d)) OFFSET 0) r
 JOIN (SELECT DISTINCT d.name,d.allowed,d.projection,d.targets FROM reference_roles d) d ON d.name=r.role
 WHERE cardinality(d.allowed)=0 OR p.entity_type=ANY(d.allowed)
), stored_targets AS MATERIALIZED (
 -- Multiple owners can refer to the same target, such as a hosted space's account.
 SELECT t.id,t.parent_id,t.entity_type
 FROM (SELECT DISTINCT r.target_entity_id FROM stored_edges r) r
 CROSS JOIN LATERAL (SELECT t.id,t.parent_id,t.entity_type FROM entity t WHERE t.id=r.target_entity_id OFFSET 0) t
), stored_references AS MATERIALIZED (
 SELECT r.id,r.role,r.target_entity_id AS target,t.parent_id AS target_parent,t.entity_type AS target_type,r.projection
 FROM stored_edges r JOIN (SELECT DISTINCT t.id,t.parent_id,t.entity_type FROM stored_targets t) t ON t.id=r.target_entity_id
 WHERE cardinality(r.targets)=0 OR t.entity_type::text=ANY(r.targets)
), host_of AS MATERIALIZED (
 -- Space.host is the owner of the hosting account.
 SELECT r.id,r.target_parent AS host FROM stored_references r WHERE r.role='host'
), collection_parent AS MATERIALIZED (
 -- the page's boards, by key; the request's read privilege is read once for them all, never once per page row
 SELECT p.id,p.entity_type,p.content_kind,p.sort_order,p.stage_id,p.published_by
 FROM base h
 CROSS JOIN LATERAL (SELECT p.id,p.entity_type,p.content_kind,p.sort_order,p.stage_id,p.published_by
  FROM post p WHERE h.entity_type=p.entity_type AND p.id=h.id
   AND p.content_kind::text=ANY(sqlc.narg(child_owner_kinds)::text[]) OFFSET 0) p
 WHERE cardinality(sqlc.narg(child_owner_kinds)::text[])>0 AND (h.held IS NULL OR (SELECT i.read_privilege FROM input i)=ANY(h.held))
), collection_child AS MATERIALIZED (
 -- Selected board roots are page rows. Their direct child posts have no outer page cursor.
 SELECT o.id AS owner,e.id,e.entity_type,e.parent_id,e.handle,e.created_at,e.created_by
 FROM collection_parent o CROSS JOIN LATERAL (
  SELECT e.id,e.entity_type,e.parent_id,e.handle,e.created_at,e.created_by
  FROM entity e WHERE e.entity_type=o.entity_type AND e.parent_id=o.id OFFSET 0
 ) e
), curated_ref AS MATERIALIZED (
 -- a page space's curated references: its entity_reference rows of every role a caller may write,
 -- read once when curated is selected; each target is answered by its own verdict (refs)
 SELECT r.owner_entity_id AS id,r.target_entity_id AS target,r.role,r.sort_order
 FROM input i,base p JOIN entity_reference r ON r.owner_entity_id=p.id
  JOIN attribute_type t ON t.namespace=r.role_namespace AND t.name=r.role
 WHERE 'curated'=ANY(i.fields) AND p.entity_type='space' AND COALESCE(t.options#>>'{privileges,write}','')<>'internal'
), template_page AS MATERIALIZED (
 -- the page's templates with their kinds, one set
 SELECT p.id,t.kind FROM base p CROSS JOIN input i
 CROSS JOIN LATERAL (SELECT t.kind FROM template t WHERE t.id=p.id OFFSET 0) t
 WHERE i.fields&&'{body,kind}'::public.authz_read_field[] AND p.entity_type='template'
), template_root AS MATERIALIZED (
 -- the declared body root types of the page's template kinds, read by key once and reused for every template
 SELECT array_agg(k.kind) AS kinds,array_agg(k.body_root_type) AS roots FROM template_kind k
 WHERE k.kind=ANY(ARRAY(SELECT r.kind FROM template_page r)) AND (SELECT 'body'=ANY(x.fields) FROM input x)
), template_child AS MATERIALIZED (
 -- A selected body is the catalogue node's containment child of the declared root type.
 SELECT r.id AS owner,r.kind,c.id,c.entity_type,c.parent_id,c.handle,c.created_at,c.created_by
 FROM template_page r
 LEFT JOIN LATERAL (SELECT c.id,c.entity_type,c.parent_id,c.handle,c.created_at,c.created_by FROM entity c
  WHERE c.entity_type=((SELECT x.roots FROM template_root x))[array_position((SELECT x.kinds FROM template_root x),r.kind)]
  AND c.parent_id=r.id AND c.id<>r.id ORDER BY c.id LIMIT 1) c ON true
), structural_targets AS MATERIALIZED (
 SELECT e.id,e.entity_type,e.parent_id,e.handle,e.created_at,e.created_by,r.curated
 FROM (SELECT p.link AS id,false AS curated FROM base p,input i WHERE p.entity_type='template' AND 'scope'=ANY(i.fields)
  UNION SELECT c.target,true FROM curated_ref c) r
 CROSS JOIN LATERAL (SELECT e.id,e.entity_type,e.parent_id,e.handle,e.created_at,e.created_by
  FROM entity e WHERE e.id=r.id OFFSET 0) e
), structural_declaration AS MATERIALIZED (
 SELECT c.* FROM page_declaration c
 UNION ALL
 SELECT cfg.* FROM (SELECT DISTINCT r.entity_type FROM structural_targets r WHERE r.curated) k
 CROSS JOIN LATERAL (-- Seek the requested type once. An equality scan can otherwise re-read the tiny registry for every distinct type. A face
-- read's declaration rows carry only the columns it reads (declaration_columns).
SELECT c.* FROM (SELECT c.entity_type,c.is_actor,c.options,c.requires_profile,c.read_meta_fields,c.read_projection,c.read_can_rules,
 c.read_field_privileges,c.platform_read_fields,c.read_reference_privileges
 FROM entity_type_config c WHERE c.entity_type>=k.entity_type
 ORDER BY c.entity_type LIMIT 1) c WHERE c.entity_type=k.entity_type
) cfg
 WHERE NOT EXISTS(SELECT FROM page_declaration d WHERE d.entity_type=k.entity_type)
), structural_refs AS MATERIALIZED (
 SELECT c.id,c.ref,c.entity_type,c.parent_id AS link,c.handle,c.created_at,c.created_by
 FROM (
  SELECT c.id,'ref'::text AS ref,c.entity_type,c.parent_id,c.handle,c.created_at,c.created_by
  FROM template_child c WHERE c.id IS NOT NULL
  UNION ALL
  SELECT c.id,'child',c.entity_type,c.parent_id,c.handle,c.created_at,c.created_by
  FROM collection_child c WHERE sqlc.arg(child_faces)::boolean
 ) c WHERE c.id<>ALL((SELECT k.ids FROM base_keys k)::uuid[])
 UNION ALL
 SELECT e.id,CASE WHEN cfg.is_actor THEN 'actor' ELSE 'ref' END,
  e.entity_type,e.parent_id,e.handle,e.created_at,e.created_by
 FROM structural_targets e LEFT JOIN structural_declaration cfg ON e.curated AND cfg.entity_type=e.entity_type
), reference_owners AS MATERIALIZED (
 -- The page roots and its selected structural faces share the same stored-reference carriers.
 SELECT p.id,p.entity_type,p.created_by FROM base p
 UNION ALL
 SELECT r.id,r.entity_type,r.created_by FROM structural_refs r
 WHERE r.ref<>'actor'
), reference_declaration AS MATERIALIZED (
 SELECT c.* FROM structural_declaration c
 UNION ALL
 SELECT c.* FROM (SELECT o.entity_type FROM reference_owners o
  UNION SELECT r.target_type FROM stored_references r) k
 CROSS JOIN LATERAL (-- Seek the requested type once. An equality scan can otherwise re-read the tiny registry for every distinct type. A face
-- read's declaration rows carry only the columns it reads (declaration_columns).
SELECT c.* FROM (SELECT c.entity_type,c.is_actor,c.options,c.requires_profile,c.read_meta_fields,c.read_projection,c.read_can_rules,
 c.read_field_privileges,c.platform_read_fields,c.read_reference_privileges
 FROM entity_type_config c WHERE c.entity_type>=k.entity_type
 ORDER BY c.entity_type LIMIT 1) c WHERE c.entity_type=k.entity_type
) c
 WHERE NOT EXISTS(SELECT FROM structural_declaration p WHERE p.entity_type=k.entity_type)
), reference_slots AS MATERIALIZED (
 SELECT b.entity_type,b.field,b.table_name,b.column_name
 FROM ROWS FROM (unnest(sqlc.narg(ref_owner_types)::text[]::public.authz_entity_type[]),
  unnest(sqlc.narg(ref_fields)::text[]::public.authz_read_field[]),unnest(sqlc.narg(ref_tables)::text[]),
  unnest(sqlc.narg(ref_columns)::text[])) b(entity_type,field,table_name,column_name)
), reference_privileges AS MATERIALIZED (
 -- Expand the selected owners' live tiers once per type, then match the requested physical slots.
 SELECT c.entity_type,unnest(c.read_reference_privileges) AS rule FROM reference_declaration c
 WHERE c.entity_type=ANY(ARRAY(SELECT DISTINCT b.entity_type FROM reference_slots b))
), self_reference_bindings AS MATERIALIZED (
 SELECT b.entity_type,b.field,b.table_name,b.column_name,(p.rule).privilege AS privilege
 FROM reference_slots b JOIN reference_privileges p ON p.entity_type=b.entity_type AND (p.rule).field=b.field
 WHERE (p.rule).privilege IS NOT NULL
), stored_posts AS MATERIALIZED (
 -- The same keyed post row supplies both the FK slot and selected page fields.
 SELECT po.id,po.content_kind::text AS content_kind,po.sort_order,po.stage_id,po.published_by,ch.value AS stage_name
 FROM (
  SELECT id,content_kind,sort_order,stage_id,published_by FROM collection_parent
  UNION ALL
  SELECT po.id,po.content_kind,po.sort_order,po.stage_id,po.published_by FROM (
   -- the request's want and the post bindings are read once, and the collection parents are one hashed set
   SELECT p.id FROM reference_owners p WHERE p.entity_type='post'
    AND ((SELECT w.post FROM want w) OR EXISTS(SELECT FROM self_reference_bindings b WHERE b.entity_type='post' AND b.table_name='post'))
   UNION SELECT c.id FROM collection_child c
  ) k CROSS JOIN LATERAL (
   SELECT po.id,po.content_kind,po.sort_order,po.stage_id,po.published_by FROM post po
   WHERE po.id=k.id OFFSET 0
  ) po WHERE k.id NOT IN (SELECT p.id FROM collection_parent p)
 ) po LEFT JOIN LATERAL (SELECT c.value FROM choice c WHERE c.id=po.stage_id
  AND (SELECT 'stage'=ANY(i.fields) FROM input i) OFFSET 0) ch ON true
), target_field_rules AS MATERIALIZED (
 SELECT t.entity_type,unnest(t.read_field_privileges) AS rule FROM reference_declaration t
 WHERE t.entity_type IN (SELECT r.target_type FROM stored_references r)
), reference_keys(owner,field,target,privilege,is_actor) AS (
 SELECT CASE r.projection->>'owner' WHEN 'target_parent' THEN r.target_parent WHEN 'source' THEN r.id END,
  r.projection->>'field',r.target,(gate.rule).privilege,cfg.is_actor
 FROM input i,stored_references r
 JOIN reference_declaration cfg ON cfg.entity_type=r.target_type
 LEFT JOIN target_field_rules gate ON gate.entity_type=r.target_type AND (gate.rule).field::text=r.projection->>'target_field'
 WHERE r.projection->>'path'=ANY(COALESCE(i.reference_paths,'{}')||i.fields::text[]||COALESCE(i.actor_fields::text[],'{}'))
 UNION ALL
 SELECT p.id,b.field::text,
  CASE WHEN (b.table_name,b.column_name)=('entity','created_by') THEN COALESCE(p.created_by,e.created_by)
   WHEN (b.table_name,b.column_name)=('post','published_by')
    THEN pp.published_by END,b.privilege,true
 FROM self_reference_bindings b JOIN reference_owners p ON p.entity_type=b.entity_type
 -- a post owner's publisher from the stored posts already read, joined by key
 LEFT JOIN (SELECT DISTINCT s.id,s.published_by FROM stored_posts s) pp ON pp.id=p.id AND (b.table_name,b.column_name)=('post','published_by')
 LEFT JOIN LATERAL (SELECT e.created_by FROM entity e
  WHERE e.id=p.id AND p.created_by IS NULL AND (b.table_name,b.column_name)=('entity','created_by') OFFSET 0) e ON true
 UNION ALL
 -- one keyed comments target for Post.room and the declared can.comment operand on any owner type.
 SELECT p.id,'room',r.id,CASE WHEN sqlc.arg(comment_rooms)::boolean THEN i.read_privilege END,false
 FROM input i,reference_owners p CROSS JOIN LATERAL (
  SELECT e.id FROM entity e CROSS JOIN LATERAL (
   SELECT r.id FROM room r WHERE r.id=e.id AND r.kind='comments' OFFSET 0
  ) r WHERE e.parent_id=p.id ORDER BY e.id LIMIT 1
 ) r
 WHERE sqlc.arg(comment_rooms)::boolean OR 'comment'=ANY(i.can)
), selected_reference AS MATERIALIZED (
 SELECT DISTINCT k.owner,k.field,k.target,k.privilege,k.is_actor FROM reference_keys k WHERE k.owner IS NOT NULL
), poll_target AS MATERIALIZED (
 -- Walked posts already carry their verdict. Read their selected poll metadata
 -- and ballots before collecting actor keys, using the same rows for the tally.
 -- The page's polls are one hashed set read once (IS TRUE keeps it a hashed subplan: a bare IN becomes a semi-join
 -- that can rescan the set for each walked post).
 SELECT b.id FROM base b
 JOIN reference_declaration d ON d.entity_type=b.entity_type
 WHERE (b.id IN (SELECT p.id FROM stored_posts p WHERE p.content_kind='poll')) IS TRUE AND 'READ'=ANY(b.held)
  AND NOT EXISTS(SELECT FROM unnest(d.read_field_privileges) f
   WHERE f.field='content' AND NOT f.privilege=ANY(b.held))
), poll_set AS MATERIALIZED (
 SELECT p.id AS owner,s.id AS set_id,s.attribute_type_id,s.settings,s.name
 FROM (SELECT id FROM attribute_type WHERE namespace='core' AND name='poll_option'
  AND EXISTS(SELECT FROM poll_target) OFFSET 0) t
 CROSS JOIN poll_target p
 CROSS JOIN LATERAL (SELECT s.id,s.attribute_type_id,s.settings,s.name FROM choice_set s
  WHERE s.attribute_type_id=t.id AND COALESCE(s.owner_entity_id,'00000000-0000-0000-0000-000000000000'::uuid)=p.id OFFSET 0) s
), poll_choice AS MATERIALIZED (
 SELECT s.owner,s.set_id,c.id,c.sort_order,c.settings,c.value,c.description,s.name='default' AS ballots_loaded
 FROM poll_set s CROSS JOIN LATERAL (SELECT c.id,c.sort_order,c.settings,c.value,c.description
  FROM choice c WHERE c.choice_set_id=s.set_id OFFSET 0) c
), poll_option AS MATERIALIZED (
 SELECT c.owner,c.id,c.set_id FROM poll_choice c WHERE c.ballots_loaded
), poll_ballot AS MATERIALIZED (
 -- each poll's labels are read once by its post, and each label finds its option by key in the poll's default set
 SELECT p.owner,c.id AS option,l.actor_id,l.sort_order,p.set_id
 FROM poll_set p
 JOIN label l ON l.entity_id=p.owner
 JOIN choice c ON c.id=l.value_id AND c.choice_set_id=p.set_id
 WHERE p.name='default'
), poll_read_users AS MATERIALIZED (
 SELECT v.allowed FROM (SELECT platform FROM input WHERE EXISTS(SELECT FROM poll_option) OFFSET 0) i
 CROSS JOIN LATERAL public.authz_evaluate(
  ARRAY[ROW(i.platform,'READ_USERS')::public.authz_demand],false) v(target,privilege,allowed,proofs)
), poll_actor AS MATERIALIZED (
 -- the polls whose voters are shown, one hashed set read once for the page's ballots (IS TRUE keeps it a hashed
 -- lookup: a bare IN becomes a nested-loop semi-join that rescans the CTE for each ballot)
 SELECT DISTINCT b.actor_id AS id FROM poll_ballot b
 WHERE (SELECT allowed FROM poll_read_users) AND b.actor_id IS NOT NULL
  AND (b.owner IN (SELECT s.owner FROM poll_set s WHERE s.name='default'
   AND COALESCE(s.settings->>'results_detail','full')='full'
   AND (COALESCE(s.settings->>'results_visibility','visible')='visible'
    OR s.settings->>'results_visibility' IN ('hidden','total-only')
     AND s.owner IN (SELECT m.owner FROM poll_ballot m WHERE m.actor_id=(SELECT actor FROM input))))) IS TRUE
), ordinary_actor_key AS MATERIALIZED (
 -- the actor faces: the page's leads and hosts, a listed actor and an explicit id (the viewer, the Matrix profiles)
 SELECT x.id FROM input i
 CROSS JOIN LATERAL (SELECT l.actor_id AS id FROM lead l UNION SELECT h.host FROM host_of h
   UNION SELECT l.id FROM listed l WHERE l.id<>ALL((SELECT k.ids FROM base_keys k)::uuid[]) UNION SELECT unnest(i.actors)
   UNION SELECT r.target FROM selected_reference r WHERE r.is_actor
   -- a pack template's provider: the owner of the account hosting its pack (the library card's provider)
   UNION SELECT a.parent_id FROM base p
    CROSS JOIN LATERAL (SELECT pk.parent_id FROM entity pk WHERE pk.id=p.link AND pk.entity_type='innovation_pack' OFFSET 0) pk
    CROSS JOIN LATERAL (SELECT a.parent_id FROM entity a WHERE a.id=pk.parent_id AND a.entity_type='account' OFFSET 0) a
    WHERE p.entity_type='template' AND 'provider'=ANY(i.fields)) x(id)
 WHERE (SELECT x.actor_fields IS NOT NULL FROM input x)
), poll_only_actor AS MATERIALIZED (
 SELECT a.id FROM poll_actor a WHERE NOT EXISTS(SELECT FROM ordinary_actor_key k WHERE k.id=a.id)
), actor_row AS MATERIALIZED (
 SELECT x.id,e.entity_type,e.parent_id AS link,e.handle,e.created_at
 FROM (SELECT id FROM ordinary_actor_key UNION ALL SELECT id FROM poll_only_actor) x
 CROSS JOIN LATERAL (SELECT e.entity_type,e.parent_id,e.handle,e.created_at FROM entity e WHERE e.id=x.id OFFSET 0) e
), actor_types AS MATERIALIZED (
 SELECT DISTINCT a.entity_type FROM actor_row a
), actor_declaration AS MATERIALIZED (
 SELECT c.* FROM reference_declaration c WHERE c.is_actor AND c.entity_type=ANY(ARRAY(SELECT k.entity_type FROM actor_types k))
 UNION ALL
 SELECT c.* FROM actor_types k CROSS JOIN LATERAL (-- Seek the requested type once. An equality scan can otherwise re-read the tiny registry for every distinct type. A face
-- read's declaration rows carry only the columns it reads (declaration_columns).
SELECT c.* FROM (SELECT c.entity_type,c.is_actor,c.options,c.requires_profile,c.read_meta_fields,c.read_projection,c.read_can_rules,
 c.read_field_privileges,c.platform_read_fields,c.read_reference_privileges
 FROM entity_type_config c WHERE c.entity_type>=k.entity_type
 ORDER BY c.entity_type LIMIT 1) c WHERE c.entity_type=k.entity_type
) c
 WHERE c.is_actor AND NOT EXISTS(SELECT FROM reference_declaration r WHERE r.entity_type=k.entity_type)
), actor_set AS MATERIALIZED (
 SELECT a.* FROM actor_row a JOIN actor_declaration c USING (entity_type)
), actor_attribute_bindings AS MATERIALIZED (
 SELECT cfg.entity_type,unnest((cfg.read_projection).entity_attribute_bindings) AS binding
 FROM actor_declaration cfg
 WHERE cfg.entity_type IN (SELECT a.entity_type FROM actor_set a)
), bound_field AS MATERIALIZED (
 -- Attribute bindings and privileges are shared by all selected actors of the same type. Only the bindings the requested
 -- fields match read their attribute type: the fenced match keeps that order whatever the statistics (#62).
 SELECT b.entity_type,b.field,t.read_privilege,cardinality(t.allowed_entity_types)=0 OR b.entity_type=ANY(t.allowed_entity_types) AS allowed_type
 FROM (SELECT b.entity_type,b.binding,f.field FROM actor_attribute_bindings b
  JOIN (SELECT unnest(i.actor_fields) AS field FROM input i) f
   ON f.field::text=array_to_string((b.binding).field_path,'.') OR f.field::text LIKE array_to_string((b.binding).field_path,'.')||'.%'
  OFFSET 0) b
 CROSS JOIN LATERAL (SELECT t.read_privilege,t.allowed_entity_types FROM attribute_type t WHERE t.id=(b.binding).attribute_type_id OFFSET 0) t
), home_reference_rules AS MATERIALIZED (
 -- Expand the declared reference slots and privileges once per type.
 SELECT cfg.entity_type,unnest((cfg.read_projection).reference_bindings) AS ref
 FROM actor_declaration cfg
 WHERE cfg.entity_type IN (SELECT a.entity_type FROM actor_set a)
), home_reference_privileges AS MATERIALIZED (
 SELECT cfg.entity_type,unnest(cfg.read_reference_privileges) AS rule
 FROM actor_declaration cfg WHERE cfg.entity_type=ANY(ARRAY(SELECT r.entity_type FROM home_reference_rules r))
), home_binding AS MATERIALIZED (
 -- A reference inside an attribute (settings.home_space.id) carries its declared target privilege.
 SELECT ref.entity_type,(ref.ref).field AS field,(ref.ref).field_path AS field_path,
  (b.binding).field_path AS binding_path,(b.binding).attribute_type_id AS attribute_type_id,
  (rp.rule).control::text AS control,(rp.rule).privilege AS privilege
 FROM input i,home_reference_rules ref
 JOIN actor_attribute_bindings b ON b.entity_type=ref.entity_type
  AND (ref.ref).field_path[1:cardinality((b.binding).field_path)]=(b.binding).field_path
  AND cardinality((ref.ref).field_path)>cardinality((b.binding).field_path)
 LEFT JOIN home_reference_privileges rp ON rp.entity_type=ref.entity_type AND (rp.rule).field=(ref.ref).field
 WHERE ((ref.ref).field=ANY(i.actor_fields) OR array_to_string((b.binding).field_path,'.')=ANY(i.actor_fields::text[]))
  AND (SELECT EXISTS(SELECT FROM bound_field WHERE read_privilege IS NOT NULL AND allowed_type))
), home AS MATERIALIZED (
 -- each actor's selected references: its leaf, target and declared target privilege; a leaf whose target the requester may
 -- not read is never answered (masked_leaves)
 SELECT a.id AS owner,hb.field,array_to_string(hb.field_path[cardinality(hb.binding_path)+1:],'.') AS leaf,
  (v.value#>>hb.field_path[cardinality(hb.binding_path)+1:]::text[])::uuid AS id,hb.control,hb.privilege
 FROM actor_set a JOIN home_binding hb ON hb.entity_type=a.entity_type
  JOIN entity_attribute v ON v.entity_id=a.id AND v.attribute_type_id=hb.attribute_type_id
 WHERE (SELECT EXISTS(SELECT FROM home_binding))
), up(id,link,space,entity_type) AS (
 -- every distinct entity above the page's spaces, read once however many rows and parents share it
 SELECT e.id,e.parent_id,e.entity_type='space',e.entity_type FROM (SELECT b.link AS id FROM base b
  UNION SELECT h.id FROM home h WHERE h.id IS NOT NULL) x CROSS JOIN LATERAL (SELECT e.* FROM entity e WHERE e.id=x.id OFFSET 0) e
 UNION
 SELECT e.id,e.parent_id,e.entity_type='space',e.entity_type FROM up u CROSS JOIN LATERAL (SELECT e.* FROM entity e WHERE e.id=u.link OFFSET 0) e
 WHERE u.link<>u.id
), chain(id,space,root,spaces,nearest) AS (
 -- carried down from the top (parent_id = id), never climbed per row: each entity's topmost space and its count of spaces
 SELECT u.id,u.space,CASE WHEN u.space THEN u.id END,u.space::integer,CASE WHEN u.space THEN u.id END
 FROM up u WHERE u.link=u.id
 UNION ALL
 SELECT u.id,u.space,COALESCE(c.root,CASE WHEN u.space THEN u.id END),c.spaces+u.space::integer,
  CASE WHEN u.space THEN u.id ELSE c.nearest END
 -- each recursive step joins only its own children among the already selected edges
 FROM chain c JOIN (SELECT DISTINCT u.id,u.link,u.space FROM up u WHERE u.id<>u.link) u ON u.link=c.id
), shown AS MATERIALIZED (
 -- a row's root is the topmost space above it (itself without one), its depth the spaces above it
 SELECT b.o,b.id,b.link,b.out_link,b.held,COALESCE(c.root,b.id) AS root,COALESCE(c.spaces,0) AS depth,b.entity_type,b.handle,b.created_at,
  b.sp_c,b.pinned,b.sort_order,b.settings,b.pr_c,b.stored_profile,CASE WHEN c.root IS NULL THEN b.vis END AS vis
 FROM base b LEFT JOIN chain c ON c.id=b.link
), refs AS MATERIALIZED (
 -- An actor or ancestor uses its own verdict, alongside the already gathered structural faces.
 SELECT a.id,'actor'::text AS ref,a.entity_type,a.link,a.handle,a.created_at FROM actor_set a
 UNION
 SELECT r.id,r.ref,e.entity_type,e.parent_id AS link,e.handle,e.created_at FROM (
  -- Selected object targets are unranked faces. Reuse a target already on the page.
  SELECT x.target AS id,'room_ref'::text AS ref FROM selected_reference x
  WHERE x.field='room' AND x.privilege IS NOT NULL AND x.target<>ALL(ARRAY(SELECT f.id FROM shown f))
  UNION
  -- A selected home or ancestor already listed uses its page rank and face: selected parents are every entity of the
  -- chain below the self-parented platform, whatever its type; a url composes over its spaces.
  SELECT c.id,'parent' FROM input i,chain c
  WHERE (i.parents AND c.id<>i.platform OR c.space AND 'url'=ANY(i.fields) OR c.id IN (SELECT h.id FROM home h))
   AND NOT EXISTS(SELECT FROM shown x WHERE x.id=c.id)) r
 CROSS JOIN LATERAL (SELECT e.id,e.entity_type,e.parent_id,e.handle,e.created_at FROM entity e WHERE e.id=r.id OFFSET 0) e
 UNION
 SELECT r.id,r.ref,r.entity_type,r.link,r.handle,r.created_at FROM structural_refs r
), face_types AS MATERIALIZED (
 -- Share the distinct type/face keys between the selected leaf and metadata demands.
 SELECT k.entity_type,k.actor,bool_or(k.page) AS page,bool_or(NOT k.page) AS reference
 FROM (SELECT p.entity_type,false AS actor,true AS page FROM shown p
       UNION ALL SELECT r.entity_type,r.ref='actor',false FROM refs r) k
 GROUP BY k.entity_type,k.actor
), face_declaration AS MATERIALIZED (
 SELECT c.* FROM reference_declaration c
 UNION ALL
 SELECT c.* FROM actor_declaration c WHERE NOT EXISTS(SELECT FROM reference_declaration r WHERE r.entity_type=c.entity_type)
 UNION ALL
 SELECT cfg.* FROM (SELECT DISTINCT k.entity_type FROM face_types k
  WHERE NOT EXISTS(SELECT FROM reference_declaration c WHERE c.entity_type=k.entity_type)
   AND NOT EXISTS(SELECT FROM actor_declaration a WHERE a.entity_type=k.entity_type)) t
 CROSS JOIN LATERAL (-- Seek the requested type once. An equality scan can otherwise re-read the tiny registry for every distinct type. A face
-- read's declaration rows carry only the columns it reads (declaration_columns).
SELECT c.* FROM (SELECT c.entity_type,c.is_actor,c.options,c.requires_profile,c.read_meta_fields,c.read_projection,c.read_can_rules,
 c.read_field_privileges,c.platform_read_fields,c.read_reference_privileges
 FROM entity_type_config c WHERE c.entity_type>=t.entity_type
 ORDER BY c.entity_type LIMIT 1) c WHERE c.entity_type=t.entity_type
) cfg
), selected_can_rules AS MATERIALIZED (
 -- Match only requested rules before expanding their operands.
 SELECT c.entity_type,c.rule,
  'Node'=ANY((c.rule).contexts) AND (c.rule).name::text=ANY(i.can) AS node_selected,
  'Actor'=ANY((c.rule).contexts) AND (c.rule).name::text=ANY(i.actor_fields::text[]) AS actor_selected
 FROM input i,(SELECT d.entity_type,unnest(d.read_can_rules) AS rule FROM face_declaration d) c
 WHERE c.entity_type IN (SELECT k.entity_type FROM face_types k WHERE NOT k.actor OR i.actor_fields IS NOT NULL)
  AND (('Node'=ANY((c.rule).contexts) AND (c.rule).name::text=ANY(i.can))
   OR ('Actor'=ANY((c.rule).contexts) AND (c.rule).name::text=ANY(i.actor_fields::text[])))
), type_rule AS MATERIALIZED (
 SELECT m.entity_type,(m.rule).name AS name,COALESCE((m.required).resource,'self') AS resource,
  COALESCE((m.required).privilege,m.optional) AS privilege,(m.required).privilege IS NULL AS any_of,m.node_selected,m.actor_selected
 FROM (SELECT r.*,unnest(CASE WHEN (r.required).resource IS NULL AND cardinality((r.rule).any_of)>0
  THEN (r.rule).any_of ELSE ARRAY[NULL::public.authz_privilege] END) AS optional
 FROM (SELECT r.*,unnest(CASE WHEN cardinality((r.rule).all_of)>0 THEN (r.rule).all_of
  ELSE ARRAY[NULL::public.authz_read_can_operand] END) AS required FROM selected_can_rules r) r) m
), read_field_type AS MATERIALIZED (
 -- Expand each type's declarations before joining them to its node and actor faces.
 SELECT k.entity_type,k.actor,(f.rule).field AS field,(f.rule).privilege AS privilege,(f.rule).field=ANY(f.platform_read_fields) AS platform_scoped,
  k.page AND (f.rule).privilege NOT IN ('READ','READ_META') AND (f.rule).field=ANY(i.fields) AS page,
  k.reference AND ((f.rule).field=ANY(CASE WHEN k.actor THEN i.actor_fields ELSE i.fields END)
   OR split_part((f.rule).field::text,'.',1)=ANY((CASE WHEN k.actor THEN i.actor_fields ELSE i.fields END)::text[])) AS reference
 FROM input i,face_types k JOIN (
  SELECT cfg.entity_type,cfg.platform_read_fields,unnest(cfg.read_field_privileges) AS rule
  FROM face_declaration cfg
 ) f ON f.entity_type=k.entity_type
), meta_field AS MATERIALIZED (
 SELECT false AS actor,f.field::text FROM input i CROSS JOIN unnest(i.fields) f(field)
 WHERE f.field='links' OR 'about'=ANY(i.fields)
 UNION
 SELECT true,f.field::text FROM input i CROSS JOIN unnest(i.actor_fields) f(field)
 WHERE f.field='links' OR 'about'=ANY(i.actor_fields)
), meta_tier AS MATERIALIZED (
 SELECT DISTINCT k.entity_type,k.actor,t.privilege::public.authz_privilege AS privilege
 FROM (SELECT DISTINCT x.entity_type,x.actor FROM face_types x) k JOIN meta_field f USING (actor)
 CROSS JOIN input i CROSS JOIN JSON_TABLE(i.meta_tiers->k.entity_type::text->f.field,
  '$[*]' COLUMNS(privilege text PATH '$')) t
 WHERE f.field<>'links' OR i.meta_link_tiers ? k.entity_type::text
), operand AS MATERIALIZED (
 SELECT p.id,r.name,r.resource,r.privilege,
  -- the read resources as db/seed/types/vocab-authz_read_resource.tsv defines them: source is the owner and destination the
  -- furthest space. The containing space and the comments room are optional; responses are decided on the post itself.
  CASE r.resource WHEN 'self' THEN p.id WHEN 'source' THEN p.id WHEN 'root' THEN p.root WHEN 'destination' THEN p.root
   WHEN 'space' THEN public.entity_space(p.id) WHEN 'responses' THEN p.id WHEN 'platform' THEN i.platform
   WHEN 'comments' THEN cr.targets[array_position(cr.owners,p.id)]
  END AS target,r.any_of
 FROM input i,(SELECT s.id,s.root,s.entity_type,false AS actor FROM shown s
  UNION ALL SELECT f.id,COALESCE(c.root,parent.root),f.entity_type,f.ref='actor' FROM refs f LEFT JOIN chain c ON c.id=f.id
  LEFT JOIN shown parent ON f.ref='child' AND parent.id=f.link
  WHERE NOT EXISTS(SELECT FROM shown s WHERE s.id=f.id)) p JOIN type_rule r ON r.entity_type=p.entity_type
  AND CASE WHEN p.actor THEN r.actor_selected ELSE r.node_selected END
 -- the comments rooms, read once per statement as owner and target arrays, never scanned per operand row
 CROSS JOIN (SELECT array_agg(x.owner) AS owners,array_agg(x.target) AS targets FROM selected_reference x WHERE x.field='room') cr
), demand AS (
 SELECT o.target,o.privilege FROM operand o WHERE o.target IS NOT NULL AND o.privilege IS NOT NULL
  AND NOT (o.target=o.id AND o.privilege IN ('READ','READ_META'))
 UNION SELECT CASE WHEN f.platform_scoped THEN i.platform ELSE p.id END,f.privilege
 FROM shown p JOIN read_field_type f ON f.entity_type=p.entity_type AND f.page CROSS JOIN input i
 UNION SELECT r.id,unnest(CASE WHEN r.ref='actor' AND 'privileges'=ANY(sqlc.narg(actor_fields)::text[])
  OR r.entity_type='post' AND 'post.can.privileges'=ANY(sqlc.arg(can)::text[])
  THEN enum_range(NULL::public.authz_privilege)
  WHEN r.ref='actor' AND r.id IN (SELECT id FROM poll_only_actor)
   AND r.entity_type<>ALL(ARRAY(SELECT d.entity_type FROM face_declaration d WHERE d.read_meta_fields IS NOT NULL))
  THEN '{READ_META}'::public.authz_privilege[] ELSE '{READ,READ_META}'::public.authz_privilege[] END)
 FROM refs r WHERE r.ref NOT IN ('child','room_ref')
  OR r.entity_type='post' AND 'post.can.privileges'=ANY(sqlc.arg(can)::text[])

 UNION SELECT c.id,i.read_privilege FROM collection_child c CROSS JOIN input i
 -- a row read by id holds no walk's privileges: its own READ and READ_META are decided here
 -- Each concrete can selection asks for the privilege sets of its own type.
 UNION SELECT p.id,unnest(CASE WHEN requested.full_set THEN (SELECT enum_range(NULL::public.authz_privilege))
  ELSE '{READ,READ_META}'::public.authz_privilege[] END)
 FROM shown p CROSS JOIN LATERAL (SELECT 'can.privileges'=ANY(sqlc.arg(can)::text[]) OR
  ('forum.can.privileges'=ANY(sqlc.arg(can)::text[]) AND p.entity_type IN ('forum','forum_category')) OR
  ('post.can.privileges'=ANY(sqlc.arg(can)::text[]) AND p.entity_type='post') AS full_set) requested
 WHERE p.held IS NULL OR requested.full_set
 UNION SELECT CASE WHEN f.platform_scoped THEN i.platform ELSE r.id END,f.privilege
 FROM refs r JOIN read_field_type f ON f.entity_type=r.entity_type AND f.actor=(r.ref='actor') AND f.reference CROSS JOIN input i
 UNION SELECT p.id,t.privilege FROM shown p JOIN meta_tier t ON t.entity_type=p.entity_type AND NOT t.actor
 UNION SELECT r.id,t.privilege FROM refs r JOIN meta_tier t ON t.entity_type=r.entity_type AND t.actor=(r.ref='actor')
 UNION SELECT a.id,b.read_privilege FROM actor_set a JOIN bound_field b USING (entity_type) WHERE b.read_privilege IS NOT NULL
 UNION SELECT h.id,h.privilege FROM home h WHERE h.id IS NOT NULL AND h.privilege IS NOT NULL
 UNION SELECT r.target,r.privilege FROM selected_reference r WHERE r.privilege IS NOT NULL AND r.target IS NOT NULL
  AND (NOT r.is_actor OR EXISTS(SELECT FROM actor_set a WHERE a.id=r.target))
), demands AS MATERIALIZED (
 SELECT ARRAY(SELECT ROW(d.target,d.privilege)::public.authz_demand FROM demand d) AS list
), verdict AS MATERIALIZED (
 SELECT v.target,v.privilege FROM demands d,public.authz_evaluate(d.list,false) v(target,privilege,allowed,proofs)
 WHERE cardinality(d.list)>0 AND v.allowed
), answered_leaves AS (
 -- a reference inside a settings value is answered only on an affirmative verdict: its target's READ or READ_META and the
 -- declared reference privilege; a reference without a declaration answers nothing (fail closed, never a NULL verdict)
 SELECT x.owner,x.field,x.leaf,x.id,(x.id IN (SELECT y.target FROM verdict y WHERE y.privilege IN ('READ','READ_META'))) IS TRUE
  AND (x.control='no_requirement' OR (x.id,x.privilege) IN (SELECT y.target,y.privilege FROM verdict y)) IS TRUE AS answered
 FROM home x
), answer AS MATERIALIZED (
 SELECT x.owner,((array_agg(x.id) FILTER (WHERE x.field='settings.home_space.id' AND x.answered))[1])::uuid AS home_id,
  array_agg(x.leaf) FILTER (WHERE NOT x.answered)::text[] AS masked_leaves
 FROM answered_leaves x GROUP BY x.owner
), shown_privileges AS MATERIALIZED (
 SELECT p.id,unnest(p.held) AS privilege FROM shown p
), can AS MATERIALIZED (
 -- match all operands against one set of affirmative answers, including the page's listing privileges
 SELECT o.id,o.name,bool_or(v.id IS NOT NULL) FILTER (WHERE o.any_of) IS NOT FALSE
  AND bool_and(v.id IS NOT NULL) FILTER (WHERE NOT o.any_of) IS NOT FALSE AS ok
 FROM operand o LEFT JOIN (
  SELECT v.target AS id,v.privilege FROM verdict v
  UNION SELECT p.id,p.privilege FROM shown_privileges p
 ) v ON v.id=o.target AND v.privilege=o.privilege
 GROUP BY o.id,o.name HAVING bool_and(o.target IS NOT NULL OR o.resource IN ('comments','space'))
), node AS MATERIALIZED (
 -- one row per page space and reference with its listing privileges, decided privileges and can flags, grouped from one
 -- stream: rows are never looked up one by one, so a low row estimate cannot make this quadratic. An id reached as several
 -- references is never answered by an arbitrary one of them: its node face takes the page row's role, else a child's, else a
 -- parent's, else the first other reference's, and an actor reference adds its actor face (face_row); root and depth come
 -- from a reference that carries them (a parent's chain), in that same order
 SELECT u.id,(CASE WHEN bool_or(u.ref='page') THEN 'page' WHEN bool_or(u.ref='child') THEN 'child' WHEN bool_or(u.ref='parent') THEN 'parent'
   ELSE min(u.ref) FILTER (WHERE u.ref<>'actor') END)::text AS ref,COALESCE(bool_or(u.ref='actor'),false) AS actor_face,
  array_agg(DISTINCT u.ref ORDER BY u.ref) FILTER (WHERE u.ref IS NOT NULL) AS roles,
  ((array_agg(u.root ORDER BY u.root IS NULL,CASE u.ref WHEN 'page' THEN 0 WHEN 'child' THEN 1 WHEN 'parent' THEN 2 WHEN 'actor' THEN 4 ELSE 3 END,u.ref)
   FILTER (WHERE u.ref IS NOT NULL))[1])::uuid AS root,
  ((array_agg(u.depth ORDER BY u.root IS NULL,CASE u.ref WHEN 'page' THEN 0 WHEN 'child' THEN 1 WHEN 'parent' THEN 2 WHEN 'actor' THEN 4 ELSE 3 END,u.ref)
   FILTER (WHERE u.ref IS NOT NULL))[1])::bigint AS depth,max(u.rank) AS rank,
  -- the page row's link, else a reference's: every reference carries the entity's parent
  COALESCE((array_agg(u.link) FILTER (WHERE u.ref='page'))[1],(array_agg(u.link) FILTER (WHERE u.ref IS NOT NULL))[1])::uuid AS link,
  max(u.own_roles) AS own_roles,
  max(u.lead_ids) AS lead_ids,
  -- These columns come from the same entity row for every face of an id.
  any_value(u.entity_type)::public.authz_entity_type AS entity_type,
  any_value(u.parent)::uuid AS parent,any_value(u.handle)::text AS handle,
  any_value(u.created_at)::timestamptz AS created_at,
  COALESCE(bool_or(u.sp_c),false) AS sp_c,bool_or(u.pinned) AS pinned,max(u.sort_order) AS sort_order,
  (any_value(u.settings) FILTER (WHERE u.sp_c))::jsonb AS settings,COALESCE(bool_or(u.pr_c),false) AS pr_c,
  any_value(u.stored_profile) AS stored_profile,
  (array_agg(u.held ORDER BY u.held) FILTER (WHERE u.held IS NOT NULL))::text[] AS held,
  COALESCE(array_agg(DISTINCT u.privilege ORDER BY u.privilege) FILTER (WHERE u.privilege IS NOT NULL),'{}') AS privileges,
  array_agg(DISTINCT u.can ORDER BY u.can) FILTER (WHERE u.can IS NOT NULL) AS can_known,
  array_agg(DISTINCT u.can ORDER BY u.can) FILTER (WHERE u.can_ok) AS can_true
 FROM (SELECT p.id,'page'::text AS ref,p.root,p.depth,p.o AS rank,p.out_link AS link,NULL::text AS held,NULL::public.authz_privilege AS privilege,
   NULL::text AS can,NULL::boolean AS can_ok,p.entity_type,p.link AS parent,p.handle,p.created_at,
   p.sp_c,p.pinned,p.sort_order,p.settings,p.pr_c,p.stored_profile,NULL::text[] AS own_roles,NULL::uuid[] AS lead_ids FROM shown p
  UNION ALL SELECT p.id,NULL,NULL,NULL,NULL,NULL,p.privilege::text,p.privilege,NULL,NULL,NULL,NULL,NULL,NULL,
   NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL FROM shown_privileges p
  -- a parent's root and depth (the spaces above it) from the carried chain
  UNION ALL SELECT r.id,r.ref,COALESCE(c.root,parent.root),COALESCE(c.spaces-1,parent.depth,-1),NULL,r.link,NULL,NULL,NULL,NULL,r.entity_type,r.link,r.handle,r.created_at,
   NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL FROM refs r
   LEFT JOIN chain c ON c.id=r.id AND r.ref='parent'
   LEFT JOIN shown parent ON r.ref='child' AND parent.id=r.link
  UNION ALL SELECT v.target,NULL,NULL,NULL,NULL,NULL,NULL,v.privilege,NULL,NULL,NULL,NULL,NULL,NULL,
   NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL FROM verdict v
  UNION ALL SELECT c.id,NULL,NULL,NULL,NULL,NULL,NULL,NULL,c.name::text,c.ok,NULL,NULL,NULL,NULL,
   NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL FROM can c
  UNION ALL SELECT o.id,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,o.roles,NULL FROM own_role o
  UNION ALL SELECT lo.id,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,lo.ids FROM lead_of lo) u
 GROUP BY u.id HAVING bool_or(u.ref IS NOT NULL)
), face_row AS MATERIALIZED (
 -- every face an id answers: its node face for the fields the page row and its other references ask, and its actor face
 -- for those its actor references ask, each under its own tier; an id reached both ways answers both
 SELECT n.id,n.ref,n.root,n.depth,n.rank,n.link,n.own_roles,n.lead_ids,n.entity_type,n.parent,n.handle,n.created_at,n.sp_c,n.pinned,
  n.sort_order,n.settings,n.pr_c,n.stored_profile,n.held,n.privileges,n.can_known,n.can_true,n.roles FROM node n WHERE n.ref IS NOT NULL
 UNION ALL
 SELECT n.id,'actor',n.root,n.depth,NULL::bigint,n.parent,n.own_roles,n.lead_ids,n.entity_type,n.parent,n.handle,n.created_at,n.sp_c,n.pinned,
  n.sort_order,n.settings,n.pr_c,n.stored_profile,n.held,n.privileges,n.can_known,n.can_true,n.roles FROM node n WHERE n.actor_face
), faces AS MATERIALIZED (
 -- Reuse the disclosed set for every face carrier. Undisclosed references keep their identity only. A child reference
 -- discloses only on READ; a node face that another reference also reached discloses on READ_META as that one does
 SELECT n.* FROM face_row n WHERE n.ref='page' OR 'READ'=ANY(n.privileges)
  OR (n.ref='actor' OR NOT n.roles<@'{child,actor}'::text[]) AND 'READ_META'=ANY(n.privileges)
), tier_group AS MATERIALIZED (
 -- each reference kind, entity type and privilege set the page's rows share, with its type's declared fields, those its
 -- privileges allow (a platform-scoped field by the platform's verdicts) and an actor type's bound fields they do not
 -- reach: the declarations and the bindings are each read once for the page, never per group and field
 SELECT t.lead,t.entity_type,t.privileges,array_agg(f.field) AS declared,
  array_agg(f.field) FILTER (WHERE CASE WHEN f.platform_scoped THEN f.privilege=ANY(pv.held) ELSE f.privilege=ANY(t.privileges) END) AS passed,
  COALESCE(array_agg(b.field) FILTER (WHERE b.field IS NOT NULL AND NOT COALESCE(b.read_privilege=ANY(t.privileges),false)),'{}') AS denied
 FROM (SELECT DISTINCT h.ref='actor' AS lead,h.entity_type,h.privileges FROM face_row h) t
 -- the platform's allowed privileges, read from the verdicts once per statement, never per type
 CROSS JOIN (SELECT ARRAY(SELECT v.privilege FROM verdict v,input x WHERE v.target=x.platform) AS held) pv
 LEFT JOIN read_field_type f ON f.entity_type=t.entity_type AND f.actor=t.lead
 LEFT JOIN bound_field b ON t.lead AND b.entity_type=t.entity_type
 GROUP BY t.lead,t.entity_type,t.privileges
), selected_fields AS MATERIALIZED (
 SELECT false AS lead,f AS field FROM input i CROSS JOIN unnest(i.fields) f
 UNION SELECT true,f FROM input i CROSS JOIN unnest(i.actor_fields) f
), tier_input AS MATERIALIZED (
 SELECT t.*,cfg.options->>'handle' AS handle_policy,cfg.read_meta_fields,i.meta_only,cfg.requires_profile,
  CASE WHEN t.lead AND i.actor_fields&&'{settings,apply}' THEN (SELECT b.attribute_type_id FROM unnest((cfg.read_projection).entity_attribute_bindings)
   b(attribute_type_id,field_path,output_path,expected_kind) WHERE b.field_path='{settings}') END AS settings_attribute
 FROM tier_group t CROSS JOIN input i JOIN face_declaration cfg ON cfg.entity_type=t.entity_type
), tier AS MATERIALIZED (
 -- Match shared tier groups to the selected fields, expanded once for the statement.
 SELECT t.lead,t.entity_type,t.privileges,t.handle_policy,t.settings_attribute,
  COALESCE(array_agg(f.field::text ORDER BY f.field) FILTER (WHERE f.field IS NOT NULL
   AND CASE WHEN f.field=ANY(t.declared) THEN f.field=ANY(t.passed)
    WHEN 'READ'=ANY(t.privileges) THEN t.read_meta_fields IS NOT NULL
      -- PRINCIPLES #6 protects the obligatory About core of a type with a profile.
      OR t.meta_only AND t.requires_profile AND f.field IN ('displayName','tagline')
    ELSE f.field=ANY(t.read_meta_fields) AND 'READ_META'=ANY(t.privileges) END
   AND NOT f.field=ANY(t.denied)),'{}')::text[] AS allowed_fields
 FROM tier_input t LEFT JOIN selected_fields f ON f.lead=t.lead
 GROUP BY t.lead,t.entity_type,t.privileges,t.handle_policy,t.settings_attribute
), tag_face AS MATERIALIZED (
 -- Only disclosed faces with a selected label field supply owner keys for the label read. The tiers that allow one are
 -- read once for the statement, and each face joins its tier.
 SELECT h.id AS entity_id,a.allowed_fields,h.ref='actor' AS profile
 FROM (SELECT DISTINCT h.id,h.ref,h.entity_type,h.privileges FROM faces h) h
 JOIN (SELECT DISTINCT a.lead,a.entity_type,a.privileges,a.allowed_fields FROM tier a WHERE a.privileges IS NOT NULL
    AND ('tags'=ANY(a.allowed_fields) OR a.lead AND a.allowed_fields&&sqlc.narg(profile_label_names)::text[])) a
  ON a.lead=(h.ref='actor') AND a.entity_type=h.entity_type AND a.privileges=h.privileges
 WHERE (SELECT 'tags'=ANY(i.fields) OR 'tags'=ANY(i.actor_fields) OR sqlc.narg(profile_label_names)::text[] IS NOT NULL FROM input i)
), tag_label AS MATERIALIZED (
 -- each owner's labels are read once by its key, whichever of its faces allow them, and each face keeps its own fields:
 -- an owner's node and actor faces carry their fields on its one row, so no label is matched by joining the faces again
 SELECT k.entity_id,l.value_id,l.sort_order,l.actor_id,
  (CASE WHEN p.profile THEN k.actor_fields ELSE k.node_fields END)::text[] AS allowed_fields,p.profile
 FROM (SELECT f.entity_id,min(f.allowed_fields) FILTER (WHERE NOT f.profile) AS node_fields,
   min(f.allowed_fields) FILTER (WHERE f.profile) AS actor_fields FROM tag_face f GROUP BY f.entity_id) k
 CROSS JOIN LATERAL (SELECT l.value_id,l.sort_order,l.actor_id FROM label l WHERE l.entity_id=k.entity_id OFFSET 0) l
 CROSS JOIN (SELECT false AS profile UNION ALL SELECT true) p
 WHERE CASE WHEN p.profile THEN k.actor_fields ELSE k.node_fields END IS NOT NULL
), tag_value AS MATERIALIZED (
 SELECT v.id,v.value,v.choice_set_id FROM choice v
 WHERE v.id=ANY(ARRAY(SELECT DISTINCT l.value_id FROM tag_label l))
), tag_set AS MATERIALIZED (
 -- One set of declarations classifies referenced choice sets, with the profile names supplied by Go.
 SELECT s.id,t.name FROM choice_set s CROSS JOIN LATERAL (SELECT name FROM attribute_type
  WHERE id=s.attribute_type_id AND namespace='core' AND name=ANY(ARRAY['tags']||sqlc.narg(profile_label_names)::text[])
  AND (name='tags' OR kind='choice_set') OFFSET 0) t
 WHERE s.id=ANY(ARRAY(SELECT DISTINCT v.choice_set_id FROM tag_value v))
), face_labels AS MATERIALIZED (
 -- Tags and actor-owned profile labels travel in stored order on the selected face.
 SELECT l.entity_id,array_agg(l.value ORDER BY l.sort_order,l.id) FILTER (WHERE l.name='tags')::text[] AS tags,
  array_agg(l.name ORDER BY l.sort_order,l.id) FILTER (WHERE l.name<>'tags')::text[] AS profile_names,
  array_agg(l.value ORDER BY l.sort_order,l.id) FILTER (WHERE l.name<>'tags')::text[] AS profile_values
 -- an id's node and actor faces read its labels once: a label both faces allow is one value
 FROM (SELECT DISTINCT l.entity_id,l.value_id,l.sort_order,l.actor_id,v.id,v.value,s.name FROM tag_label l JOIN tag_value v ON v.id=l.value_id
  JOIN tag_set s ON s.id=v.choice_set_id
  WHERE s.name=ANY(l.allowed_fields) AND (s.name='tags' OR l.profile AND l.actor_id IS NULL)) l
 GROUP BY l.entity_id
), root_status AS MATERIALIZED (
 -- Only a selected status needs the root visibility. A top-level list can reuse the value it read for eligibility.
 SELECT r.root,(CASE WHEN 'status'=ANY(sqlc.arg(fields)::text[]||sqlc.narg(actor_fields)::text[]) THEN
  COALESCE(max(r.vis),(SELECT (f.value).string_value FROM entity_fact f WHERE f.entity_id=r.root AND f.fact_id='visibility'))
 END)::text AS status
 FROM (SELECT s.root,s.vis FROM shown s UNION ALL SELECT h.root,NULL FROM node h WHERE h.root IS NOT NULL) r GROUP BY r.root
), own_role AS MATERIALIZED (
 -- the viewer's own live roles on the page spaces, one read of the viewer's credentials
 SELECT c.resource_id AS id,array_agg(c.role::text ORDER BY c.role::text) AS roles
 FROM input i JOIN credential c ON c.actor_id=i.actor AND (c.expires_at IS NULL OR c.expires_at>now())
 -- one index scan over the viewer's entries with the page ids as array keys
 WHERE 'membership'=ANY(i.fields) AND c.resource_id=ANY(ARRAY(SELECT p.id FROM shown p)||
  CASE WHEN i.parent_membership_status THEN ARRAY(SELECT DISTINCT p.link FROM shown p) ELSE '{}'::uuid[] END)
 GROUP BY c.resource_id
), lead_of AS MATERIALIZED (
 SELECT l.resource_id AS id,array_agg(l.actor_id ORDER BY l.actor_id) AS ids FROM lead l GROUP BY l.resource_id
), parent_type AS MATERIALIZED (
 -- each row's parent's type and whether it is the self-parented root, once per distinct parent: from the climb above the
 -- page, else read once (a lead's account)
 SELECT x.parent AS id,COALESCE(u.entity_type,e.entity_type) AS entity_type,COALESCE(u.link=u.id,e.parent_id=e.id) AS root
 FROM (SELECT DISTINCT h.parent FROM node h) x LEFT JOIN up u ON u.id=x.parent
  LEFT JOIN LATERAL (SELECT e.entity_type,e.parent_id,e.id FROM entity e WHERE u.id IS NULL AND e.id=x.parent OFFSET 0) e ON true
), route_rule AS MATERIALIZED (
 -- the canonical route declaration of each parent type, child type, space level and kind condition among the rows (one per
 -- condition by construction; each row takes the one its own kind matches: a whiteboard's /whiteboards, an event's
 -- /calendar). A declaration through an intermediate type (via_type: a discussion on the forum through its category)
 -- matches the row's actual parent as that type, never also directly, and projects its declaring parent's fixed
 -- segment as the URL root (global_handle)
 SELECT k.parent_type,k.child_type,k.depth,r.child_kind,r.via_type,
  CASE WHEN r.via_type IS NULL THEN r.prefix ELSE (SELECT f.prefix||f.fixed_handle FROM entity_route_declarations f
   WHERE f.child_type=ANY(r.parent_types) AND f.fixed_handle IS NOT NULL AND 'platform'=ANY(f.parent_types))||r.prefix END AS prefix,
  r.global_handle OR r.via_type IS NOT NULL AS global_handle,r.fixed_handle
 FROM (SELECT DISTINCT p.entity_type AS parent_type,h.entity_type AS child_type,COALESCE(h.depth,0)::integer AS depth
  FROM node h JOIN parent_type p ON p.id=h.parent) k
 JOIN entity_route_declarations r ON r.child_type=k.child_type
  AND CASE WHEN r.via_type IS NULL THEN k.parent_type=ANY(r.parent_types) AND k.depth>=COALESCE(r.min_level,k.depth)
   AND k.depth<=COALESCE(r.max_level,k.depth) ELSE r.via_type=k.parent_type END
), undeclared_by_type AS MATERIALIZED (
 -- one row per actor type: the bound fields it cannot read
 SELECT b.entity_type,array_agg(b.field::text) AS fields FROM bound_field b
 WHERE b.read_privilege IS NULL OR NOT b.allowed_type GROUP BY b.entity_type
), want AS MATERIALIZED (
 -- which card extras the request selected, decided once: an unselected extra reads nothing
 SELECT ARRAY['activityScore']&&f AS activity,ARRAY['entitlements']&&f AS entitlements,
  ARRAY['kind','body','provider']&&f AS template,ARRAY['contentKind','stage','sortOrder']&&f AS post,
  x.host OR ARRAY['activityScore','entitlements','kind','body','provider','contentKind','stage','sortOrder',
   'settings','guidelines','applicationForm','curated']&&f AS any,
  ARRAY['videoCallUrl']&&f AS video,x.save_template,
  ARRAY['settings']&&f AS facts,ARRAY['guidelines','applicationForm']&&f AS attributes
 FROM (SELECT COALESCE(i.fields::text[],'{}')||COALESCE(i.actor_fields::text[],'{}') AS f,i.host,
  COALESCE('saveAsTemplate'=ANY(i.can),false) AS save_template FROM input i) x
), activity_of AS MATERIALIZED (
 -- a page space's activity score: its own visible events over the platform policy's window less its excluded
 -- types, counted once for the page's spaces by the scope index; the window is the one policy row's value carried into
 -- a fenced probe, so only the window's activity entries are read
 SELECT x.scope_id AS id,count(*) AS score
 FROM entity_type_config pc CROSS JOIN LATERAL public.space_activity_policy(pc.options) p
 CROSS JOIN LATERAL (SELECT x.scope_id FROM activity x WHERE x.scope_id=ANY(ARRAY(SELECT h.id FROM node h WHERE h.entity_type='space'))
  AND x.created_at>=now()-p."window" AND x.visibility AND x.type<>ALL(p.excluded)
  -- a bound from the parameters alone (NULL unless activityScore is requested), so an unrequested score reads no
  -- activity entry; when requested it bounds nothing and the policy window applies
  AND x.created_at>=CASE WHEN 'activityScore'=ANY(sqlc.arg(fields)::text[]) OR 'activityScore'=ANY(sqlc.narg(actor_fields)::text[])
   THEN '-infinity'::timestamptz END OFFSET 0) x
 WHERE (SELECT w.activity FROM want w) AND pc.entity_type='platform'
 GROUP BY x.scope_id
), template_source AS MATERIALIZED (
 -- saveAsTemplate's facts beside its one gate for every shown row whose type declares the rule
 -- (space and post): a live (non-authoring) source and its containing space
 SELECT h.id,h.root,e.entity_type,e.parent_id,e.authoring_scope_id IS NULL AS live FROM faces h
 CROSS JOIN LATERAL (SELECT e.entity_type,e.parent_id,e.authoring_scope_id FROM entity e WHERE e.id=h.id OFFSET 0) e
 WHERE (SELECT w.save_template FROM want w)
  AND h.entity_type=ANY(ARRAY(SELECT DISTINCT r.entity_type FROM type_rule r WHERE r.name::text='saveAsTemplate'))
), template_parent AS MATERIALIZED (
 -- Page parents already carry their nearest space. Supplemental references can have a parent outside the page's chains.
 SELECT p.id,CASE WHEN c.id IS NULL THEN entity_space(p.id) ELSE c.nearest END AS space
 FROM (SELECT DISTINCT t.parent_id AS id FROM template_source t WHERE t.entity_type<>'space') p
 LEFT JOIN chain c ON c.id=p.id
), template_row AS MATERIALIZED (
 -- a row's containing space and its root: the root's entitlements are the space's (AKS01: only a root carries account_id)
 SELECT t.id,CASE WHEN t.entity_type='space' THEN t.id ELSE p.space END AS space,
  COALESCE(t.root,CASE WHEN t.entity_type='space' THEN t.id ELSE p.space END) AS root,t.live
 FROM template_source t LEFT JOIN template_parent p ON p.id=t.parent_id
), root_entitlement AS MATERIALIZED (
 -- each root's active plan entitlements, one space_entitlements call per root for the whole statement: the page spaces'
 -- entitlements and the save-as-template entitlement both read it
 SELECT k.root,ARRAY(SELECT e.entitlement FROM public.space_entitlements(k.root) e ORDER BY e.entitlement) AS entitlements
 FROM (SELECT COALESCE(h.root,h.id) AS root FROM node h WHERE (SELECT w.entitlements FROM want w) AND h.entity_type='space'
  UNION SELECT t.root FROM template_row t WHERE t.root IS NOT NULL) k
), entitlement_of AS MATERIALIZED (
 -- a page space's root's active plan entitlements (space_entitlements), read once per root
 SELECT h.id,r.entitlements FROM node h JOIN root_entitlement r ON r.root=COALESCE(h.root,h.id)
 WHERE (SELECT w.entitlements FROM want w) AND h.entity_type='space'
), page_template AS MATERIALIZED (
 SELECT h.id,h.parent FROM node h WHERE (SELECT w.template FROM want w) AND h.entity_type='template'
), template_pack AS MATERIALIZED (
 SELECT pk.id,pk.parent_id FROM (SELECT DISTINCT h.parent FROM page_template h) scope
 CROSS JOIN LATERAL (SELECT pk.id,pk.parent_id FROM entity pk
  WHERE pk.id=scope.parent AND pk.entity_type='innovation_pack' OFFSET 0) pk
 WHERE (SELECT 'provider'=ANY(i.fields) FROM input i)
), template_account AS MATERIALIZED (
 SELECT ac.id,ac.parent_id FROM (SELECT DISTINCT p.parent_id FROM template_pack p) pk
 CROSS JOIN LATERAL (SELECT ac.id,ac.parent_id FROM entity ac
  WHERE ac.id=pk.parent_id AND ac.entity_type='account' OFFSET 0) ac
), template_of AS MATERIALIZED (
 -- Read each hosting pack and account once, even when the page contains many of their templates.
 SELECT h.id,c.kind::text AS kind,c.id AS body_id,ac.parent_id AS provider_id
 FROM page_template h LEFT JOIN template_child c ON c.owner=h.id
 LEFT JOIN template_pack pk ON pk.id=h.parent LEFT JOIN template_account ac ON ac.id=pk.parent_id
), space_fact_type AS MATERIALIZED (
 -- The settings projection uses these same defaults for each page space and ancestor.
 SELECT t.fact_id,t.default_value FROM fact_type t
 WHERE (SELECT w.facts FROM want w) AND EXISTS(SELECT FROM node h WHERE h.entity_type='space')
  AND t.entity_type='space' AND t.fact_id IN
   ('allow_callouts','allow_guests','allow_platform_support_as_admin','allow_subspaces','inherit_membership','membership_policy','subspace_invites')
), setting_spaces AS MATERIALIZED (
 SELECT DISTINCT h.id FROM node h WHERE (SELECT w.facts FROM want w) AND h.entity_type='space'
), stored_space_settings AS MATERIALIZED (
 SELECT f.entity_id,f.fact_id,f.value FROM entity_fact f
 WHERE f.entity_id=ANY(ARRAY(SELECT s.id FROM setting_spaces s))
  AND f.fact_id=ANY(ARRAY(SELECT t.fact_id FROM space_fact_type t))
), fact_of AS MATERIALIZED (
 -- a space's settings facts as the evaluator reads them (its row, else the type default), typed, once for the page's
 -- spaces; the adapter merges them into Space.settings as flat fact-id keys
 SELECT h.id,
  bool_or((COALESCE(f.value,t.default_value)).boolean_value) FILTER (WHERE t.fact_id='allow_callouts') AS allow_callouts,
  bool_or((COALESCE(f.value,t.default_value)).boolean_value) FILTER (WHERE t.fact_id='allow_guests') AS allow_guests,
  bool_or((COALESCE(f.value,t.default_value)).boolean_value) FILTER (WHERE t.fact_id='allow_platform_support_as_admin') AS allow_platform_support_as_admin,
  bool_or((COALESCE(f.value,t.default_value)).boolean_value) FILTER (WHERE t.fact_id='allow_subspaces') AS allow_subspaces,
  bool_or((COALESCE(f.value,t.default_value)).boolean_value) FILTER (WHERE t.fact_id='inherit_membership') AS inherit_membership,
  max((COALESCE(f.value,t.default_value)).string_value) FILTER (WHERE t.fact_id='membership_policy') AS membership_policy,
  bool_or((COALESCE(f.value,t.default_value)).boolean_value) FILTER (WHERE t.fact_id='subspace_invites') AS subspace_invites
 FROM setting_spaces h CROSS JOIN space_fact_type t LEFT JOIN stored_space_settings f ON f.entity_id=h.id AND f.fact_id=t.fact_id
 GROUP BY h.id
), attribute_of AS MATERIALIZED (
 -- selected stored application forms and guidelines, keyed by the disclosed page faces.
 SELECT v.entity_id AS id,(array_agg(v.value) FILTER (WHERE t.name='guidelines'))[1] AS guidelines,
  (array_agg(v.value) FILTER (WHERE t.name='application_form'))[1] AS application_form
 FROM attribute_type t JOIN entity_attribute v ON v.attribute_type_id=t.id
  AND v.entity_id=ANY(ARRAY(SELECT h.id FROM faces h
   WHERE h.ref<>'actor' OR 'applicationForm'=ANY(sqlc.narg(actor_fields)::text[])))
 WHERE (SELECT w.attributes FROM want w) AND t.namespace='core' AND t.name IN ('guidelines','application_form')
 GROUP BY v.entity_id
), archived_of AS MATERIALIZED (
 -- the faces whose archived fact is true, read once by the keys of the faces of the types that declare it
 SELECT f.entity_id AS id FROM entity_fact f
 WHERE f.fact_id='archived' AND (f.value).boolean_value AND f.entity_id=ANY(ARRAY(SELECT h.id FROM faces h
  WHERE h.entity_type=ANY(ARRAY(SELECT t.entity_type FROM fact_type t WHERE t.fact_id='archived'
   AND t.entity_type=ANY(ARRAY(SELECT DISTINCT x.entity_type FROM faces x))))))
), meta_selection AS (
 SELECT false AS actor,i.fields AS asked,i.meta_link_tiers,sqlc.arg(banner_meta)::boolean AS banner,
  sqlc.narg(meta_sections)::uuid[] AS sections,sqlc.narg(meta_choices)::uuid[] AS choices,sqlc.narg(meta_links)::uuid[] AS links FROM input i
 UNION ALL SELECT true,i.actor_fields,i.meta_link_tiers,sqlc.arg(actor_banner_meta)::boolean,
  sqlc.narg(actor_meta_sections)::uuid[],sqlc.narg(actor_meta_choices)::uuid[],sqlc.narg(actor_meta_links)::uuid[] FROM input i
), meta_face AS MATERIALIZED (
 -- Profile columns already travel on the face. Only separately stored carriers need targets.
 SELECT h.id,h.entity_type,q.actor,q.asked,lt.allowed AS typed_links,q.banner,q.sections,q.choices,q.links
 FROM meta_selection q
 CROSS JOIN LATERAL (SELECT 'about'=ANY(q.asked) AND
  (q.banner OR cardinality(q.sections||q.choices||q.links)>0) AS extensions) w
 CROSS JOIN LATERAL (SELECT h.id,h.entity_type,h.privileges FROM faces h
  WHERE (h.ref='actor')=q.actor AND (w.extensions OR 'links'=ANY(q.asked)) OFFSET 0) h
 CROSS JOIN LATERAL (SELECT 'links'=ANY(q.asked) AND
  (q.meta_link_tiers->>h.entity_type::text)::public.authz_privilege=ANY(h.privileges) AS allowed) lt
 WHERE w.extensions OR lt.allowed
), meta_target AS MATERIALIZED (
 -- an id answered by its node and its actor face reads its carriers once, for what either face asked: each face keeps only
 -- its own when it is decoded
 SELECT m.id,any_value(m.entity_type) AS entity_type,
  COALESCE(min(m.asked) FILTER (WHERE NOT m.actor),'{}')||COALESCE(min(m.asked) FILTER (WHERE m.actor),'{}') AS asked,
  bool_or(m.typed_links) AS typed_links,bool_or(m.banner) AS banner,
  COALESCE(min(m.sections) FILTER (WHERE NOT m.actor),'{}')||COALESCE(min(m.sections) FILTER (WHERE m.actor),'{}') AS sections,
  COALESCE(min(m.choices) FILTER (WHERE NOT m.actor),'{}')||COALESCE(min(m.choices) FILTER (WHERE m.actor),'{}') AS choices,
  COALESCE(min(m.links) FILTER (WHERE NOT m.actor),'{}')||COALESCE(min(m.links) FILTER (WHERE m.actor),'{}') AS links
 FROM meta_face m GROUP BY m.id
), facet_target AS MATERIALIZED (
 SELECT h.id,h.entity_type,h.sections,h.choices FROM meta_target h
 WHERE cardinality(h.sections)>0 OR cardinality(h.choices)>0
), facet_set AS MATERIALIZED (
 -- The owners' sets are read once by the owners' keys.
 SELECT s.owner_entity_id AS owner,s.id AS set_id,s.attribute_type_id,s.settings,s.name FROM choice_set s
 WHERE s.owner_entity_id=ANY(ARRAY(SELECT h.id FROM facet_target h WHERE cardinality(h.choices)>0))
), meta_set AS MATERIALIZED (
 -- A set is kept for a selected choice attribute its owner's type declares; each owner's type and selected attributes
 -- are joined to the sets once for the statement, and the bound declarations read once.
 SELECT s.owner,s.set_id,s.attribute_type_id,s.settings,s.name,false AS poll_loaded
 FROM (SELECT DISTINCT s.owner,s.set_id,s.attribute_type_id,s.settings,s.name FROM facet_set s) s
 JOIN (SELECT DISTINCT h.id,h.entity_type,h.choices FROM facet_target h WHERE cardinality(h.choices)>0) h ON h.id=s.owner
 WHERE s.attribute_type_id=ANY(h.choices)
  AND ((SELECT i.meta_choice_types FROM input i)->(h.entity_type::text))?s.attribute_type_id::text
  AND (s.owner,s.attribute_type_id) NOT IN (SELECT p.owner,p.attribute_type_id FROM poll_set p)
 UNION ALL SELECT p.*,true FROM poll_set p
), meta_choice AS MATERIALIZED (
 SELECT s.owner,s.set_id,c.id,c.sort_order,c.settings,c.value,c.description,false AS ballots_loaded
 FROM meta_set s CROSS JOIN LATERAL (SELECT c.id,c.sort_order,c.settings,c.value,c.description
  FROM choice c WHERE NOT s.poll_loaded AND c.choice_set_id=s.set_id OFFSET 0) c
 UNION ALL SELECT c.* FROM poll_choice c
), profile_of AS MATERIALIZED (
 -- The alphabetic list carries its stored profile. Seek the remaining distinct face keys.
 SELECT k.id,p.* FROM (SELECT DISTINCT h.id FROM faces h WHERE NOT h.pr_c) k
 CROSS JOIN LATERAL (SELECT p.* FROM profile p WHERE p.entity_id=k.id OFFSET 0) p
 UNION ALL
 SELECT h.id,(h.stored_profile).* FROM faces h
 WHERE h.pr_c AND h.ref='page'
), banner_metadata AS MATERIALIZED (
 -- Banner is the only variable-ratio image. One set read for the distinct selected files in this snapshot. IS TRUE keeps
 -- the banner targets a hashed lookup: a bare IN can become a nested-loop semi-join that rescans the CTE for each profile.
 SELECT f.id,f.content_metadata FROM file f
 WHERE f.id=ANY(ARRAY(SELECT p.banner_file_id FROM profile_of p
  WHERE (p.id IN (SELECT m.id FROM meta_target m WHERE m.banner)) IS TRUE AND p.banner_file_id IS NOT NULL
   AND (sqlc.arg(banner_meta)::boolean OR sqlc.arg(actor_banner_meta)::boolean)))
), meta_link AS MATERIALIZED (
 SELECT h.id,l.id AS link_id,l.role,l.sort_order,l.title,l.description,l.uri,
  -- a selected role's link file is read unless no selected field shows one (meta_link_files false: content links without a file)
  CASE WHEN 'links.file'=ANY(h.asked) OR l.role=ANY(h.links) AND sqlc.narg(meta_link_files)::boolean IS NOT FALSE THEN l.file_id END AS file_id
 FROM meta_target h JOIN link l ON l.owner_entity_id=h.id AND (h.typed_links OR l.role=ANY(h.links))
 WHERE h.typed_links OR cardinality(h.links)>0
), meta_link_file AS MATERIALIZED (
 SELECT f.id,f.mime,f.size FROM (SELECT ARRAY(SELECT DISTINCT l.file_id FROM meta_link l WHERE l.file_id IS NOT NULL) AS ids) x
 CROSS JOIN LATERAL public.file_read_set(bound_actor(),x.ids) AS a(id,can_read)
 CROSS JOIN LATERAL (SELECT f.id,f.mime,f.size FROM file f WHERE f.id=a.id OFFSET 0) f
 WHERE cardinality(x.ids)>0 AND a.can_read
), preference_actors AS MATERIALIZED (
 SELECT h.id FROM faces h
 WHERE (SELECT 'notificationPrefs'=ANY(i.actor_fields) FROM input i) AND h.ref='actor'
  AND ((h.entity_type,h.privileges) IN (SELECT f.entity_type,f.privileges FROM tier f
   WHERE f.lead AND 'notificationPrefs'=ANY(f.allowed_fields))) IS TRUE
), preference_values AS MATERIALIZED (
 SELECT p.user_id,p.purpose_id,p.in_app,p.email,p.push FROM notification_preference p
 WHERE p.user_id=ANY(ARRAY(SELECT h.id FROM preference_actors h))
), meta_value AS (
 -- Extension values remain stored rows. Profile and image values travel on the face itself.
 SELECT h.id,'section'::text AS carrier,v.attribute_type_id::text AS key,NULL::uuid AS item,NULL::integer AS item_order,
  v.value,NULL::text AS text_value,NULL::text AS detail,NULL::text AS uri,
  NULL::uuid AS file_id,NULL::text AS file_mime,NULL::bigint AS file_size,NULL::boolean[] AS flags
 FROM facet_target h CROSS JOIN LATERAL (SELECT v.attribute_type_id,v.value FROM entity_attribute v
  WHERE v.entity_id=h.id AND v.attribute_type_id=ANY(h.sections) OFFSET 0) v
 WHERE cardinality(h.sections)>0
 UNION ALL SELECT s.owner,'choice_set',s.attribute_type_id::text,s.set_id,NULL,s.settings,s.name,NULL,NULL,NULL,NULL,NULL,
  CASE WHEN s.poll_loaded AND s.name='default'
   THEN ARRAY[COALESCE((SELECT allowed FROM poll_read_users),false),(SELECT allowed FROM poll_read_users) IS NOT NULL] END FROM meta_set s
 UNION ALL SELECT c.owner,'choice',c.set_id::text,c.id,c.sort_order,c.settings,c.value,c.description,NULL,NULL,NULL,NULL,NULL
 FROM meta_choice c
 UNION ALL SELECT c.owner,'label',c.set_id::text,c.id,b.sort_order,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL
 FROM meta_choice c CROSS JOIN LATERAL (SELECT b.sort_order FROM label b
  WHERE NOT c.ballots_loaded AND b.entity_id=c.owner AND b.value_id=c.id AND b.actor_id IS NULL OFFSET 0) b
 UNION ALL SELECT b.owner,'label',b.set_id::text,b.option,b.sort_order,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL
 FROM poll_ballot b WHERE b.actor_id IS NULL
 UNION ALL SELECT b.owner,'poll_ballot',b.option::text,b.actor_id,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,
  ARRAY[COALESCE(b.actor_id=(SELECT actor FROM input),false)] FROM poll_ballot b
 UNION ALL SELECT l.id,'link_role',l.role::text,l.link_id,l.sort_order,NULL,l.title,l.description,l.uri,f.id,f.mime,f.size,NULL
 FROM meta_link l LEFT JOIN meta_link_file f ON f.id=l.file_id
 UNION ALL SELECT c.id,'curated',c.role,c.target,c.sort_order,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL FROM curated_ref c
 UNION ALL SELECT c.owner,'collection_child','',c.id,p.sort_order,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL
 FROM collection_child c CROSS JOIN input i
 JOIN stored_posts p ON p.id=c.id
 JOIN node o ON o.id=c.owner AND i.read_privilege=ANY(o.privileges)
 JOIN verdict v ON v.target=c.id AND v.privilege=i.read_privilege
 UNION ALL SELECT r.owner,'selected_reference',r.field,
  CASE WHEN v.target IS NOT NULL AND (NOT r.is_actor OR a.id IS NOT NULL) THEN r.target END,
  NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL FROM selected_reference r
 LEFT JOIN verdict v ON v.target=r.target AND v.privilege=r.privilege
 LEFT JOIN actor_set a ON a.id=r.target AND r.is_actor
 WHERE r.field<>'room' OR r.privilege IS NOT NULL
 UNION ALL SELECT p.user_id,'notification_preference','',p.purpose_id,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,
  ARRAY[p.in_app,p.email,p.push] FROM preference_values p
), extra AS MATERIALIZED (
 -- the page rows' extras and hosts as one narrow row per row that has any, so the card joins them once
 SELECT h.id,ho.host,tp.kind,tp.body_id,tp.provider_id,po.content_kind,po.sort_order,po.stage_id,po.stage_name,ao.score,
  eo.entitlements,fo.allow_callouts,fo.allow_guests,fo.allow_platform_support_as_admin,fo.allow_subspaces,fo.inherit_membership,
  fo.membership_policy,fo.subspace_invites,ax.guidelines,ax.application_form
 FROM node h LEFT JOIN host_of ho ON h.ref='page' AND ho.id=h.id LEFT JOIN stored_posts po ON po.id=h.id LEFT JOIN template_of tp ON tp.id=h.id
  LEFT JOIN activity_of ao ON ao.id=h.id LEFT JOIN entitlement_of eo ON eo.id=h.id
  LEFT JOIN fact_of fo ON fo.id=h.id LEFT JOIN attribute_of ax ON ax.id=h.id
 WHERE (SELECT w.any FROM want w)
  AND NOT (ho.id IS NULL AND po.id IS NULL AND tp.id IS NULL AND ao.id IS NULL AND eo.id IS NULL
   AND fo.id IS NULL AND ax.id IS NULL)
), promote_default AS MATERIALIZED (
 -- the declared promote default of each type that may answer promote, read once per type, never per row
 SELECT t.entity_type,d.value FROM (SELECT DISTINCT a.entity_type FROM tier a WHERE 'promote'=ANY(a.allowed_fields)) t
 CROSS JOIN LATERAL (SELECT (d.default_value).boolean_value AS value FROM fact_type d
  WHERE d.fact_id='promote' AND d.entity_type=t.entity_type OFFSET 0) d
), phase_set AS MATERIALIZED (
 -- the default phase set of each shown subspace whose settings are asked: the spaces' sets are read once by the spaces'
 -- keys (the fence keeps the scan on those keys alone), then the stage set named default is kept
 SELECT s.id,s.owner FROM (SELECT s.id,s.owner_entity_id AS owner,s.attribute_type_id,s.name FROM choice_set s
  WHERE s.owner_entity_id=ANY(ARRAY(SELECT h.id FROM faces h
   WHERE h.entity_type='space' AND h.parent<>(SELECT i.platform FROM input i)
    AND 'settings'=ANY(CASE WHEN h.ref='actor' THEN (SELECT i.actor_fields FROM input i) ELSE (SELECT i.fields FROM input i) END)
    AND NOT EXISTS (SELECT FROM template tp WHERE tp.id=h.parent AND tp.settings->>'level'='0'))) OFFSET 0) s
 WHERE s.name='default' AND s.attribute_type_id=(SELECT st.id FROM attribute_type st WHERE st.namespace='core' AND st.name='stage')
), first_phase AS MATERIALIZED (
 -- each set's first phase, the sets' phases read once by the sets' keys
 SELECT DISTINCT ON (s.owner) s.owner AS id,c.settings->'sidebar' AS sidebar
 FROM choice c JOIN phase_set s ON s.id=c.choice_set_id
 WHERE c.choice_set_id=ANY(ARRAY(SELECT s.id FROM phase_set s))
 ORDER BY s.owner,c.sort_order,c.id
), card AS (
 -- the values of every page space and every reference its reader may face; the others keep their identity only
 SELECT h.rank,h.id,h.link,h.held,h.ref,h.entity_type,h.handle,h.created_at,
  h.privileges,
  -- a reference row answers only what its arm reads: host, memberCount, membership and leads are page-only columns below,
  -- so they are masked (null or UNAVAILABLE, never a manufactured empty value) until the reference read projects them
  CASE WHEN h.ref IN ('page','actor') THEN a.allowed_fields
   ELSE array_remove(array_remove(array_remove(array_remove(a.allowed_fields,'host'),'memberCount'),'membership'),'leads') END AS allowed_fields,
  h.can_known,h.can_true,
  -- a stored value exists only where its type declares the fact (entity_fact's key to fact_type)
  (CASE WHEN 'promote'=ANY(a.allowed_fields) THEN COALESCE((promoted.value).boolean_value,pd.value) END)::boolean AS promote,
  (CASE WHEN s.id IS NOT NULL THEN rs.status END)::text AS status,(CASE WHEN s.id IS NOT NULL THEN h.depth END)::integer AS depth,
  (CASE WHEN s.id IS NOT NULL THEN COALESCE(CASE WHEN h.ref='page' THEN i.list_public END,
   (parent_rights_policy.value).string_value='inherit') END)::boolean AS is_content_public,s.pinned,
  COALESCE(s.sort_order,CASE WHEN h.x_sort_order IS NOT NULL AND 'sortOrder'=ANY(a.allowed_fields) THEN h.x_sort_order END) AS sort_order,
  CASE WHEN s.id IS NOT NULL AND h.ref='page' AND 'memberCount'=ANY(i.fields) THEN (SELECT count(*) FROM credential c WHERE c.resource_id=h.id
   AND c.role::public.authz_relation='member' AND (c.expires_at IS NULL OR c.expires_at>now())) END::bigint AS member_count,
  -- an empty or unread list stays NULL off the page row: the row carries no value nobody reads (Go ranges over nil)
  CASE WHEN h.ref='page' OR h.ref<>'actor' AND 'parent'=ANY(h.roles) AND i.parent_membership_status THEN COALESCE(h.own_roles,'{}') END AS own_roles,
  CASE WHEN h.ref='page' THEN COALESCE(h.lead_ids,'{}') END AS lead_ids,
  h.x_host AS host_id,
  -- a fixed-handle declaration (the forum's /forum) projects its segment for the handle-less entity
  CASE WHEN COALESCE(rr.fixed_handle,h.handle) IS NOT NULL THEN rr.prefix||ARRAY[COALESCE(rr.fixed_handle,h.handle)] END AS url_parts,
  (COALESCE(CASE WHEN COALESCE(rr.fixed_handle,h.handle) IS NOT NULL AND rr.prefix IS NOT NULL THEN up.root OR rr.global_handle END,false))::boolean AS url_root,
  -- Space.settings, the core.space_settings value, for every listed or referenced space; an actor's
  -- settings are its bound attribute value, a space actor's its core.space_settings value; each row's own tier masks it
  CASE WHEN h.ref='actor' THEN COALESCE(actor_settings.value,CASE WHEN 'settings'=ANY(i.actor_fields) THEN s.settings END)
   WHEN 'settings'=ANY(i.fields) THEN s.settings END AS settings,
  -- the actor-only values below are guarded outside their reads, so a space card runs none of them
  CASE WHEN requested_actor.id IS NOT NULL THEN
   h.x_undeclared_fields END::text[] AS undeclared_fields,
  requested_actor.home_id::uuid AS home_id,
  requested_actor.masked_leaves AS masked_leaves,
  (CASE WHEN h.ref='actor' AND 'url'=ANY(a.allowed_fields) THEN a.handle_policy END)::text AS handle_policy,
  -- a user face's names, email and phone, each under its declared field privilege
  (CASE WHEN 'firstName'=ANY(a.allowed_fields) THEN un.first_name END)::text AS first_name,
  (CASE WHEN 'lastName'=ANY(a.allowed_fields) THEN un.last_name END)::text AS last_name,
  (CASE WHEN 'email'=ANY(a.allowed_fields) THEN un.email END)::text AS email,
  (CASE WHEN 'phone'=ANY(a.allowed_fields) THEN un.phone END)::text AS phone,
  CASE WHEN w.save_template THEN h.id IN (
   SELECT t.id FROM template_row t WHERE t.live AND t.root=ANY(ARRAY(
    SELECT r.root FROM root_entitlement r WHERE 'space-flag-save-as-template'=ANY(r.entitlements)
   ))
  ) END::boolean AS template_ready,
  -- the page-read extras above, each only where the row's tier allows the field; an absent value or an unrequested
  -- extra is decided before the tier is looked at, so a card that requested none scans no field list
  (CASE WHEN h.x_kind IS NOT NULL AND a.allowed_fields&&ARRAY['kind','body'] THEN h.x_kind END)::text AS template_kind,
  (CASE WHEN h.x_body_id IS NOT NULL AND 'body'=ANY(a.allowed_fields) THEN h.x_body_id END)::uuid AS body_id,
  (CASE WHEN h.x_provider_id IS NOT NULL AND 'provider'=ANY(a.allowed_fields) THEN h.x_provider_id END)::uuid AS provider_id,
  (CASE WHEN h.x_content_kind IS NOT NULL AND 'contentKind'=ANY(a.allowed_fields) THEN h.x_content_kind END)::text AS content_kind,
  (CASE WHEN h.x_stage_id IS NOT NULL AND 'stage'=ANY(a.allowed_fields) THEN h.x_stage_id END)::uuid AS stage_id,
  (CASE WHEN h.x_stage_name IS NOT NULL AND 'stage'=ANY(a.allowed_fields) THEN h.x_stage_name END)::text AS stage_name,
  -- a space's video call room (the managed room id, else the space's id, with the platform's call base, read once)
  (CASE WHEN w.activity AND s.id IS NOT NULL AND 'activityScore'=ANY(a.allowed_fields) THEN COALESCE(h.x_score,0) END)::bigint AS activity_score,
  (CASE WHEN h.x_entitlements IS NOT NULL AND s.id IS NOT NULL AND 'entitlements'=ANY(a.allowed_fields) THEN h.x_entitlements END)::text[] AS entitlements,
  (CASE WHEN w.video AND s.id IS NOT NULL AND 'videoCallUrl'=ANY(a.allowed_fields) THEN COALESCE(s.settings->>'video_call_room_id',s.id::text) END)::text AS video_call_room,
  (CASE WHEN w.video AND s.id IS NOT NULL AND 'videoCallUrl'=ANY(a.allowed_fields) THEN sqlc.arg(video_call_base_url)::text END)::text AS video_call_base,
  -- the space's settings facts, typed; Space.guidelines/applicationForm; Space.audience (the
  -- parent rights policy fact, mapped by the adapter); each where the row's tier allows the field
  (CASE WHEN 'settings'=ANY(a.allowed_fields) THEN h.x_allow_callouts END)::boolean AS allow_callouts,
  (CASE WHEN 'settings'=ANY(a.allowed_fields) THEN h.x_allow_guests END)::boolean AS allow_guests,
  (CASE WHEN 'settings'=ANY(a.allowed_fields) THEN h.x_allow_platform_support_as_admin END)::boolean AS allow_platform_support_as_admin,
  (CASE WHEN 'settings'=ANY(a.allowed_fields) THEN h.x_allow_subspaces END)::boolean AS allow_subspaces,
  (CASE WHEN 'settings'=ANY(a.allowed_fields) THEN h.x_inherit_membership END)::boolean AS inherit_membership,
  (CASE WHEN 'settings'=ANY(a.allowed_fields) THEN h.x_membership_policy END)::text AS membership_policy,
  (CASE WHEN 'settings'=ANY(a.allowed_fields) THEN h.x_subspace_invites END)::boolean AS subspace_invites,
  (CASE WHEN h.x_guidelines IS NOT NULL AND 'guidelines'=ANY(a.allowed_fields) THEN h.x_guidelines END)::jsonb AS guidelines,
  (CASE WHEN h.x_application_form IS NOT NULL AND 'applicationForm'=ANY(a.allowed_fields) THEN h.x_application_form END)::jsonb AS application_form,
  (CASE WHEN s.id IS NOT NULL AND 'audience'=ANY(a.allowed_fields) THEN (parent_rights_policy.value).string_value END)::text AS parent_rights_policy,
  -- a subspace serves its first phase's sidebar as Space.settings.subspace_sidebar (the phase is the one place it is stored):
  -- Go sets it on the space row's settings, or drops the key when the first phase has none; first_phase holds only the
  -- shown subspaces whose settings are asked, and an actor's own settings value takes no sidebar
  (h.x_phase_owner IS NOT NULL AND (h.ref IS DISTINCT FROM 'actor' OR actor_settings.value IS NULL))::boolean AS subspace_sidebar_phase,
  (CASE WHEN jsonb_typeof(h.x_sidebar)='array' THEN h.x_sidebar END)::jsonb AS subspace_sidebar
 -- D5's join order first, and an actor's
 -- type config and home answer are read by actor rows only
 -- the extras ride on the narrow node row (a fenced subquery keeps the card's join list D5's)
 FROM (SELECT h.*,ex.host AS x_host,ex.kind AS x_kind,ex.body_id AS x_body_id,ex.provider_id AS x_provider_id,ex.content_kind AS x_content_kind,ex.sort_order AS x_sort_order,ex.stage_id AS x_stage_id,ex.stage_name AS x_stage_name,ex.score AS x_score,ex.entitlements AS x_entitlements,
  ex.allow_callouts AS x_allow_callouts,ex.allow_guests AS x_allow_guests,ex.allow_platform_support_as_admin AS x_allow_platform_support_as_admin,
  ex.allow_subspaces AS x_allow_subspaces,ex.inherit_membership AS x_inherit_membership,ex.membership_policy AS x_membership_policy,
  ex.subspace_invites AS x_subspace_invites,ex.guidelines AS x_guidelines,ex.application_form AS x_application_form,
  ud.fields AS x_undeclared_fields,fp.id AS x_phase_owner,fp.sidebar AS x_sidebar
  FROM faces h LEFT JOIN extra ex ON ex.id=h.id
  -- an actor type's unreadable bound fields, and a shown subspace's first phase (held only where settings are asked), by key
  LEFT JOIN (SELECT DISTINCT u.entity_type,u.fields FROM undeclared_by_type u) ud ON ud.entity_type=h.entity_type
  LEFT JOIN (SELECT DISTINCT f.id,f.sidebar FROM first_phase f) fp ON fp.id=h.id OFFSET 0) h
 CROSS JOIN input i CROSS JOIN want w
 LEFT JOIN (SELECT a.id,ans.home_id,ans.masked_leaves FROM actor_set a LEFT JOIN answer ans ON ans.owner=a.id
  WHERE (SELECT cardinality(i.actor_fields)>0 FROM input i) OFFSET 0) requested_actor ON requested_actor.id=h.id AND h.ref='actor'
 LEFT JOIN LATERAL (SELECT sr.id,sr.pinned,sr.sort_order,sr.settings FROM space sr
  WHERE sr.id=CASE WHEN h.entity_type='space' AND NOT h.sp_c THEN h.id END OFFSET 0) sr ON true
 CROSS JOIN LATERAL (SELECT (CASE WHEN h.sp_c THEN h.id ELSE sr.id END)::uuid AS id,(CASE WHEN h.sp_c THEN h.pinned ELSE sr.pinned END)::boolean AS pinned,
  (CASE WHEN h.sp_c THEN h.sort_order ELSE sr.sort_order END)::integer AS sort_order,
  (CASE WHEN h.sp_c THEN h.settings ELSE sr.settings END)::jsonb AS settings) s
 LEFT JOIN root_status rs ON rs.root=h.root
 CROSS JOIN LATERAL (SELECT CASE WHEN h.ref='actor' THEN i.actor_fields ELSE i.fields END AS asked) q
 LEFT JOIN tier a ON a.lead=(h.ref='actor') AND a.entity_type=h.entity_type AND a.privileges=h.privileges
 LEFT JOIN LATERAL (SELECT v.value FROM entity_attribute v
  WHERE v.entity_id=h.id AND v.attribute_type_id=a.settings_attribute AND h.ref='actor' OFFSET 0) actor_settings ON true
 LEFT JOIN LATERAL (SELECT f.value FROM entity_fact f WHERE f.entity_id=s.id AND f.fact_id='parent_rights_policy'
  AND (('isContentPublic'=ANY(q.asked) AND (h.ref IS DISTINCT FROM 'page' OR i.list_public IS NULL))
   OR 'audience'=ANY(a.allowed_fields)) OFFSET 0) parent_rights_policy ON true
 LEFT JOIN promote_default pd ON pd.entity_type=h.entity_type
 LEFT JOIN LATERAL (SELECT f.value FROM entity_fact f WHERE f.entity_id=h.id AND f.fact_id='promote'
  AND 'promote'=ANY(a.allowed_fields) OFFSET 0) promoted ON true
 LEFT JOIN parent_type up ON up.id=h.parent
 LEFT JOIN route_rule rr ON rr.parent_type=up.entity_type AND rr.child_type=h.entity_type AND rr.depth=COALESCE(h.depth,0)
  AND entity_route_kind_matches(rr.child_kind,CASE WHEN rr.child_kind IS NOT NULL THEN public.authz_kind(h.id)::text END)
 -- a user face's names, email and phone in one keyed read, only when one of them is allowed
 LEFT JOIN LATERAL (SELECT u.first_name,u.last_name,u.email,u.phone FROM "user" u
  WHERE u.id=h.id AND h.ref='actor' AND a.allowed_fields&&'{firstName,lastName,email,phone}' OFFSET 0) un ON true
), face_output AS (
 SELECT c.rank,c.id,c.link,c.held,c.ref,c.entity_type,c.handle,c.created_at,c.privileges,
  c.allowed_fields,c.can_known,c.can_true,
  c.status,c.depth,c.is_content_public,c.pinned,c.sort_order,c.member_count,c.own_roles,c.lead_ids,c.url_parts,c.url_root,c.settings,c.host_id,
  c.undeclared_fields,c.masked_leaves,c.handle_policy,c.template_ready,c.home_id,
  c.first_name,c.last_name,c.email,c.phone,
  c.template_kind,c.body_id,c.provider_id,c.content_kind,c.stage_id,c.stage_name,
  c.activity_score,c.entitlements,c.video_call_room,c.video_call_base,
  c.allow_callouts,c.allow_guests,c.allow_platform_support_as_admin,c.allow_subspaces,c.inherit_membership,c.membership_policy,
  c.subspace_invites,c.guidelines,c.application_form,c.parent_rights_policy,c.promote,
  c.subspace_sidebar_phase,c.subspace_sidebar
 FROM card c
 UNION ALL
 -- a reference its reader may not face, and a listed row of a type without a page card: identity only
 SELECT h.rank,h.id,h.link,h.held,NULL::text,h.entity_type,NULL::text,NULL::timestamptz,NULL::public.authz_privilege[],NULL::text[],NULL::text[],NULL::text[],
  NULL::text,NULL::integer,NULL::boolean,NULL::boolean,NULL::integer,NULL::bigint,NULL::text[],NULL::uuid[],NULL::text[],NULL::boolean,NULL::jsonb,NULL::uuid,
  NULL::text[],NULL::text[],NULL::text,NULL::boolean,NULL::uuid,
  NULL::text,NULL::text,NULL::text,NULL::text,
  NULL::text,NULL::uuid,NULL::uuid,NULL::text,NULL::uuid,NULL::text,
  NULL::bigint,NULL::text[],NULL::text,NULL::text,
  NULL::boolean,NULL::boolean,NULL::boolean,NULL::boolean,NULL::boolean,NULL::text,NULL::boolean,NULL::jsonb,NULL::jsonb,
  NULL::text,NULL::boolean,NULL::boolean,NULL::jsonb
 FROM node h WHERE NOT EXISTS(SELECT FROM faces f WHERE f.id=h.id)
 UNION ALL
 SELECT l.rank,l.id,l.link,l.held::text[],NULL::text,e.entity_type,NULL::text,NULL::timestamptz,NULL::public.authz_privilege[],NULL::text[],NULL::text[],NULL::text[],
  NULL::text,NULL::integer,NULL::boolean,NULL::boolean,NULL::integer,NULL::bigint,NULL::text[],NULL::uuid[],NULL::text[],NULL::boolean,NULL::jsonb,NULL::uuid,
  NULL::text[],NULL::text[],NULL::text,NULL::boolean,NULL::uuid,
  NULL::text,NULL::text,NULL::text,NULL::text,
  NULL::text,NULL::uuid,NULL::uuid,NULL::text,NULL::uuid,NULL::text,
  NULL::bigint,NULL::text[],NULL::text,NULL::text,
  NULL::boolean,NULL::boolean,NULL::boolean,NULL::boolean,NULL::boolean,NULL::text,NULL::boolean,NULL::jsonb,NULL::jsonb,
  NULL::text,NULL::boolean,NULL::boolean,NULL::jsonb
 -- each key's type as page_carrier read it, joined once per key: a key without an entity row has none
 FROM listed l JOIN (SELECT DISTINCT c.id,c.entity_type FROM page_carrier c WHERE c.entity_type IS NOT NULL) e ON e.id=l.id
 WHERE NOT (SELECT i.list FROM input i) AND l.id<>ALL((SELECT k.ids FROM base_keys k)::uuid[])
), catalogue_face AS MATERIALIZED (
 -- the page's packs and hubs whose face admits a catalogue field, after the tier
 SELECT f.id,f.entity_type,f.link,f.allowed_fields FROM face_output f
 WHERE f.entity_type IN ('innovation_pack','innovation_hub') AND f.allowed_fields&&'{host,listed,searchVisibility,subdomain,templateCount}'
), catalogue_key AS MATERIALIZED (
 -- each carrier's selected keys, by type and admitted field, once: a carrier with no key is never executed
 SELECT ARRAY(SELECT l.id FROM catalogue_face l WHERE l.entity_type='innovation_pack' AND 'templateCount'=ANY(l.allowed_fields)) AS counted,
  ARRAY(SELECT l.link FROM catalogue_face l WHERE 'host'=ANY(l.allowed_fields)) AS accounts,
  ARRAY(SELECT l.id FROM catalogue_face l WHERE l.entity_type='innovation_pack' AND l.allowed_fields&&'{listed,searchVisibility}') AS packs,
  ARRAY(SELECT l.id FROM catalogue_face l WHERE l.entity_type='innovation_hub' AND l.allowed_fields&&'{listed,searchVisibility,subdomain}') AS hubs
), catalogue_template AS MATERIALIZED (
 -- the templates of the packs whose templateCount the tier admits, read once by their parent keys: a pack whose
 -- templateCount is masked reads no template and asks nothing
 SELECT t.parent_id AS pack,t.id FROM entity t WHERE cardinality((SELECT k.counted FROM catalogue_key k))>0
  AND t.entity_type='template' AND t.parent_id=ANY((SELECT k.counted FROM catalogue_key k)::uuid[])
), catalogue_value AS (
 -- the catalogue facts travel as carriers beside the meta values, each one keyed read of one relation over its selected
 -- keys: the hosting account's owner keyed by the account, the discovery pair and the hub's subdomain
 SELECT a.id,'catalogue_host'::text AS carrier,''::text AS key,a.parent_id AS item,NULL::integer AS item_order,NULL::jsonb AS value,
  NULL::text AS text_value,NULL::text AS detail,NULL::text AS uri,NULL::uuid AS file_id,NULL::text AS file_mime,NULL::bigint AS file_size,
  NULL::boolean[] AS flags
 FROM entity a WHERE cardinality((SELECT k.accounts FROM catalogue_key k))>0
  AND a.entity_type='account' AND a.id=ANY((SELECT k.accounts FROM catalogue_key k)::uuid[])
 UNION ALL
 SELECT k.id,'catalogue','',NULL,NULL,NULL,k.discovery_scope::text,NULL,NULL,NULL,NULL,NULL,ARRAY[k.listed] FROM innovation_pack k
 WHERE cardinality((SELECT c.packs FROM catalogue_key c))>0 AND k.id=ANY((SELECT c.packs FROM catalogue_key c)::uuid[])
 UNION ALL
 SELECT k.id,'catalogue','',NULL,NULL,NULL,k.discovery_scope::text,k.subdomain,NULL,NULL,NULL,NULL,ARRAY[k.listed] FROM innovation_hub k
 WHERE cardinality((SELECT c.hubs FROM catalogue_key c))>0 AND k.id=ANY((SELECT c.hubs FROM catalogue_key c)::uuid[])
 UNION ALL
 -- each pack's templates the caller may READ, asked in one evaluator call and held as one hashed set;
 -- a pack without a readable template has no row
 SELECT t.pack,'catalogue_templates','',NULL,count(*) FILTER (WHERE (t.id IN (SELECT r.target FROM (SELECT ARRAY(SELECT ROW(x.id,'READ')::public.authz_demand
   FROM catalogue_template x) AS list) d,public.authz_evaluate(d.list,false) r(target,privilege,allowed,proofs)
   WHERE cardinality(d.list)>0 AND r.allowed)) IS TRUE)::integer,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL
 FROM catalogue_template t WHERE cardinality((SELECT k.counted FROM catalogue_key k))>0 GROUP BY t.pack
), output AS (
 -- A carrier owns its ID independently of the face next to it. Pair raw rows once for transport.
 SELECT f.*,m.id AS meta_owner,m.carrier AS meta_carrier,m.key AS meta_key,m.item AS meta_item,m.item_order AS meta_order,
  m.value AS meta_value,m.text_value AS meta_text,m.detail AS meta_detail,m.uri AS meta_uri,m.flags AS meta_flags,
  m.file_id AS meta_file_id,m.file_mime AS meta_file_mime,m.file_size AS meta_file_size,
  pr.display_name,pr.tagline,pr.description AS profile_description,pr.location AS profile_location,
  pr.avatar_file_id,pr.avatar_alt,pr.banner_file_id,pr.banner_alt,pr.banner_wide_file_id,pr.banner_wide_alt,pr.card_file_id,pr.card_alt,
  a.id::uuid AS avatar_locator
 FROM (SELECT f.*,row_number() OVER () AS slot FROM face_output f) f
 FULL JOIN (SELECT m.*,row_number() OVER () AS slot FROM (SELECT * FROM meta_value UNION ALL SELECT * FROM catalogue_value) m) m USING (slot)
 LEFT JOIN profile_of pr ON pr.id=f.id AND f.ref IS NOT NULL
 -- Probe the selected actor's own avatar key and resolve the protocol role once.
 LEFT JOIN LATERAL (SELECT l.id FROM link l WHERE f.ref='actor' AND 'avatar'=ANY(f.allowed_fields)
  AND l.owner_entity_id=f.id AND l.file_id=pr.avatar_file_id
  AND l.role=(SELECT public.link_protocol_role('mxc_avatar')) OFFSET 0) a ON true
)
SELECT i.filters_valid,s.cursor_valid,COALESCE(cardinality(s.root_privileges)>0,false)::boolean AS root_visible,s.ended,COALESCE(s.order_name,'preorder')::text AS order_name,
 l.rank,l.id,l.link,l.held,l.entity_type,l.ref,l.handle,l.created_at,
 l.display_name,l.tagline,l.profile_description,l.profile_location,
 l.avatar_file_id,l.avatar_alt,l.banner_file_id,l.banner_alt,l.banner_wide_file_id,l.banner_wide_alt,l.card_file_id,l.card_alt,
 bm.content_metadata::jsonb AS banner_metadata,
 l.privileges::text[] AS privileges,l.allowed_fields::text[] AS allowed_fields,l.can_known::text[] AS can_known,l.can_true::text[] AS can_true,
 l.status,l.depth,l.is_content_public,l.pinned,l.sort_order,l.member_count,
 l.own_roles::text[] AS own_roles,l.lead_ids::uuid[] AS lead_ids,
 l.url_parts::text[] AS url_parts,l.url_root,COALESCE((SELECT r.depth FROM route r),0)::integer AS locator_depth,
 l.settings::jsonb AS settings,l.host_id,t.total,
 l.undeclared_fields::text[] AS undeclared_fields,l.masked_leaves::text[] AS masked_leaves,
 l.handle_policy,l.template_ready,l.meta_flags,l.home_id,l.avatar_locator,
 l.first_name,l.last_name,l.email,l.phone,
 -- An unlimited limit sorts above any depth. A missing limit row yields false.
 COALESCE((false,l.depth)<(SELECT t.max_depth IS NULL,t.max_depth FROM entity_type_allowed_hierarchy t
  WHERE t.parent_type='space' AND t.child_type='space'
   AND (SELECT 'createSubspace'=ANY(i.can) FROM input i)),false)::boolean AS child_admitted,
 l.template_kind,l.body_id,l.provider_id,l.content_kind,l.stage_id,l.stage_name,
 l.activity_score,l.entitlements::text[] AS entitlements,l.video_call_room,l.video_call_base,
 l.allow_callouts,l.allow_guests,l.allow_platform_support_as_admin,l.allow_subspaces,l.inherit_membership,l.membership_policy,
 l.subspace_invites,l.guidelines::jsonb AS guidelines,l.application_form::jsonb AS application_form,
 l.parent_rights_policy,pa.last AS last_participated_at,
 l.meta_owner,COALESCE(l.meta_carrier,'')::text AS meta_carrier,l.meta_key,
 l.meta_item,l.meta_order,l.meta_value,l.meta_text,l.meta_detail,l.meta_uri,
 l.meta_file_id,l.meta_file_mime,l.meta_file_size,COALESCE(r.kind::text,'')::text AS room_kind,
 COALESCE(r.message_count,0)::integer AS room_message_count,r.last_message_at AS room_last_message_at,l.promote,labels.tags,labels.profile_names,labels.profile_values,
 (ar.id IS NOT NULL)::boolean AS archived,l.subspace_sidebar_phase,l.subspace_sidebar
FROM input i LEFT JOIN status s ON true LEFT JOIN total t ON true LEFT JOIN output l ON true LEFT JOIN archived_of ar ON ar.id=l.id
 LEFT JOIN face_labels labels ON labels.entity_id=l.id
 LEFT JOIN participation pa ON pa.id=l.id AND l.ref='page'
 LEFT JOIN banner_metadata bm ON bm.id=l.banner_file_id
 LEFT JOIN LATERAL (SELECT r.kind,r.message_count,r.last_message_at FROM room r
  WHERE r.id=l.id AND l.entity_type='room' AND i.read_privilege=ANY(l.privileges)
   AND sqlc.arg(room_summary)::boolean AND l.allowed_fields&&'{kind,messageCount,lastMessageAt}' OFFSET 0) r ON true

ORDER BY l.rank NULLS LAST,l.id;


-- name: HubHostID :one
-- The ordinary node read applies the hub's face verdict to this route identity.
SELECT h.id FROM innovation_hub h WHERE h.subdomain=sqlc.arg(host)::text;

-- name: ReadAgentListingFields :many
SELECT id,listed,discovery_scope FROM agent WHERE id=ANY(sqlc.arg(actors)::uuid[]);
