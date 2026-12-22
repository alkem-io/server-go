-- Each forum category carries its archived fact, default false, in place of 0034's archived_handles list on the
-- forum_category type. The seeded categories' facts are instance rows: the Go seed writes them at startup (bootstrap
-- step 12), the five 0034 archived as true (alkem-io/client-web#10932).
INSERT INTO public.fact_type (fact_id,entity_type,default_value,value_kind) VALUES
 ('archived','forum_category','(boolean,f,,)','boolean');
UPDATE public.entity_type_config SET options=options-'archived_handles' WHERE entity_type='forum_category';
