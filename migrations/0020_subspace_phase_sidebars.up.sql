-- Each existing subspace phase starts with the list the subspace page showed (#167).
UPDATE public.choice c SET settings=jsonb_set(c.settings,'{sidebar}',s.settings->'subspace_sidebar')
FROM public.choice_set cs JOIN public.attribute_type a ON a.id=cs.attribute_type_id
JOIN public.space s ON s.id=cs.owner_entity_id JOIN public.entity e ON e.id=s.id
LEFT JOIN public.template t ON t.id=e.parent_id
WHERE c.choice_set_id=cs.id AND cs.name='default' AND a.namespace='core' AND a.name='stage'
 AND e.parent_id<>public.platform_id() AND t.settings->>'level' IS DISTINCT FROM '0'
 AND jsonb_typeof(s.settings->'subspace_sidebar')='array';
