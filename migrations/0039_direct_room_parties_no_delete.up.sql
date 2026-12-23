-- A direct room's two parties hold the room's admin role. They keep reading, writing and removing their own messages,
-- but the room-wide DELETE (which also removes the other party's messages) now applies to group rooms only.
INSERT INTO public.condition_group (id) VALUES (103);
INSERT INTO public.predicate (id,group_id,node,edge,fact,"values") VALUES
 (239,103,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'group')::public.authz_scalar]);
UPDATE public.grant_rule SET condition=103 WHERE id=218;
