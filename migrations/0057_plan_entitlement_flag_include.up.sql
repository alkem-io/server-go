-- Plan entitlement reads by plan keep their plan-led primary key (server-go#62). The flag index led by entitlement also
-- carried plan_id as a key column, and PostgreSQL 18's skip scan could then use it for plan_id = $1: on the small table
-- the two indexes cost the same, so the analyzed plan flipped to probing every entitlement. The flag lookup
-- (space_creation_plans) reads plan_id from the index without filtering on it, so plan_id becomes an included column.
DROP INDEX public.idx_plan_entitlement_flag;
CREATE INDEX idx_plan_entitlement_flag ON public.plan_entitlement(entitlement) INCLUDE (plan_id);
