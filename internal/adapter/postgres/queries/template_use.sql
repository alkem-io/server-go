-- name: TemplateUseState :one
WITH selected AS MATERIALIZED (
    SELECT t.* FROM template t WHERE t.id=sqlc.arg(id)::uuid
), authorization_demands AS MATERIALIZED (
    SELECT ARRAY(SELECT ROW(t.id,'READ'::public.authz_privilege)::public.authz_demand
                 FROM selected t) AS demands
), authorization_answers AS MATERIALIZED (
    SELECT answer.target,answer.privilege,answer.allowed,answer.proofs
    FROM authorization_demands d
    CROSS JOIN LATERAL public.authz_evaluate(d.demands,false)
      AS answer(target,privilege,allowed,proofs)
)
SELECT t.kind, t.captured_at, t.settings,
       EXISTS(SELECT 1 FROM authorization_answers a
              WHERE a.target=t.id AND a.privilege='READ'::public.authz_privilege AND a.allowed)::boolean AS readable,
       template_ready(t.id)::boolean AS ready
FROM selected t
OFFSET (SELECT count(*)*0 FROM authorization_answers);

-- name: ResolveTemplateUseDefault :one
WITH RECURSIVE slots AS (
  SELECT s.*,sqlc.arg(owner)::uuid AS owner_id,0 AS depth
  FROM template_slot s WHERE s.slot=sqlc.arg(slot)::text
  UNION ALL
  SELECT s.*,platform_id(),previous.depth+1
  FROM slots previous JOIN template_slot s ON s.slot=previous.inherit_slot
  WHERE NOT EXISTS(SELECT 1 FROM template_default d
    WHERE d.owner_entity_id=previous.owner_id AND d.slot=previous.slot)
), selected AS (
  -- a stage's default is its stage_template_default row; slots inherit as before.
  SELECT s.slot,d.template_id,s.depth
  FROM slots s JOIN template_default d ON d.owner_entity_id=s.owner_id AND d.slot=s.slot
  WHERE sqlc.narg(stage)::uuid IS NULL
  UNION ALL
  SELECT sqlc.arg(slot)::text,sd.template_id,0 FROM stage_template_default sd WHERE sd.stage_id=sqlc.narg(stage)::uuid
)
SELECT COALESCE(s.slot,sqlc.arg(slot)::text)::text AS slot, s.template_id
FROM (SELECT 1) one LEFT JOIN LATERAL
  (SELECT slot,template_id FROM selected ORDER BY depth LIMIT 1) s ON true
WHERE sqlc.narg(stage)::uuid IS NOT NULL OR EXISTS(SELECT 1 FROM template_slot seed WHERE seed.slot=sqlc.arg(slot)::text);
