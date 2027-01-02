-- name: ReadSpaceChildren :many
-- One round of the direct child spaces of the selected spaces, in legacy's order (subspace.ordering.ts:19-36 at 29f3090c8):
-- pinned first, then sort order, then display name ignoring case. Each parent reads its next span children after the
-- position it stands at (afters, aligned with parents; 0 at the first round), and each child is visible when the reader holds
-- READ or READ_META on it, the face predicate of Space.subspaces. The caller follows app.CollectPages: a hidden child never
-- takes a slot, so it reads another, larger span for a parent that has not found its visible children (alkem-io/server-go#237).
WITH requested AS MATERIALIZED (
 SELECT p.parent,COALESCE((sqlc.arg(afters)::bigint[])[p.ord],0) AS after_n
 FROM unnest(sqlc.arg(parents)::uuid[]) WITH ORDINALITY p(parent,ord)
), window_ AS MATERIALIZED (
 SELECT r.parent,c.child,c.n FROM requested r
 CROSS JOIN LATERAL (
  SELECT ranked.child,ranked.n FROM (
   SELECT e.id AS child,row_number() OVER (ORDER BY COALESCE(s.pinned,false) DESC,s.sort_order,lower(pr.display_name),e.id) AS n
   FROM entity e JOIN space s ON s.id=e.id LEFT JOIN profile pr ON pr.entity_id=e.id
   WHERE e.entity_type='space' AND e.parent_id=r.parent AND e.id<>e.parent_id) ranked
  WHERE ranked.n>r.after_n ORDER BY ranked.n LIMIT sqlc.arg(span)::bigint
 ) c
), shown AS MATERIALIZED (
 SELECT v.target FROM public.authz_evaluate(ARRAY(
  SELECT ROW(w.child,'READ')::public.authz_demand FROM window_ w
  UNION SELECT ROW(w.child,'READ_META')::public.authz_demand FROM window_ w
 ),false) v(target,privilege,allowed,proofs) WHERE v.allowed
)
SELECT w.parent::uuid AS parent,w.child,w.n,EXISTS(SELECT FROM shown v WHERE v.target=w.child)::boolean AS visible
FROM window_ w ORDER BY w.parent,w.n;
