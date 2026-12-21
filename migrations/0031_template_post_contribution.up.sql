-- A template's content is authored, not answered (template.service.authorization.ts:110-116 gives a template's callout
-- no community roles): CONTRIBUTE, which gates responding, reacting and voting, reaches live content only. Two kinds of
-- row gave it inside a template: CREATE implying it (group 46), and Platform Support, whose Space setting is read at the
-- top-level Space above the template (group 82 for callouts, new group 102 for Spaces and events). Every other row that
-- yields CONTRIBUTE admits its holders by credentials, which a template's content does not hold. Editors keep authoring
-- through UPDATE.
INSERT INTO public.condition_group (id) VALUES (102);
INSERT INTO public.predicate (id,group_id,node,edge,fact,"values") VALUES
 (236,102,'edge','root','allow_platform_support_as_admin',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (237,102,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]);
INSERT INTO public.predicate (id,group_id,node,edge,fact,"values")
SELECT id,group_id,'edge','space_terminal','entity_type',
 ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar]
FROM (VALUES (234,46),(235,82),(238,102)) v(id,group_id);
UPDATE public.grant_rule SET condition=102 WHERE id IN (147,149);
