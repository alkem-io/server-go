-- Each forum category carries its archived fact, default false, like every fact with a type default: the five
-- categories 0034 archived (alkem-io/client-web#10932) are true, the others false. It replaces 0034's archived_handles
-- list on the forum_category type.
INSERT INTO public.fact_type (fact_id,entity_type,default_value,value_kind) VALUES
 ('archived','forum_category','(boolean,f,,)','boolean');
INSERT INTO public.entity_fact (entity_id,entity_type,fact_id,value)
SELECT e.id,e.entity_type,'archived',ROW('boolean',e.handle IN ('newsletter','platform-functionalities','community-building',
 'challenge-centric','other'),NULL,NULL)::public.authz_scalar
FROM public.entity e WHERE e.entity_type='forum_category';
UPDATE public.entity_type_config SET options=options-'archived_handles' WHERE entity_type='forum_category';
