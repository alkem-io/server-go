-- name: UpsertPromotion :execrows
-- Mutation and listings use the same declared boolean fact.
WITH changed AS (
 INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT e.id,e.entity_type,'promote',ROW('boolean',sqlc.arg(promote)::boolean,NULL,NULL)::public.authz_scalar
 FROM entity e JOIN fact_type f ON f.entity_type=e.entity_type AND f.fact_id='promote'
 WHERE e.id=sqlc.arg(id)::uuid
 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value
 RETURNING entity_id
)
UPDATE entity e SET updated_at=now() FROM changed c WHERE e.id=c.entity_id;
