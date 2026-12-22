-- Whether a forum category is archived is a value of that category: its core.archived attribute, in place of the
-- archived_handles list 0034 put on the forum_category type. The same five categories stay archived
-- (alkem-io/client-web#10932).
INSERT INTO public.attribute_type (namespace,name,kind,allowed_entity_types,value_schema,governs,options,actor_only) VALUES
 ('core','archived','setting','{forum_category}','{"type":"boolean"}','value','{}','f');
INSERT INTO public.entity_attribute (entity_id,attribute_type_id,value,updated_by)
SELECT e.id,a.id,'true','00000000-0000-0000-0000-00000000000b' FROM public.entity e
 JOIN public.attribute_type a ON a.namespace='core' AND a.name='archived'
WHERE e.entity_type='forum_category'
 AND e.handle IN ('newsletter','platform-functionalities','community-building','challenge-centric','other');
UPDATE public.entity_type_config SET options=options-'archived_handles' WHERE entity_type='forum_category';
