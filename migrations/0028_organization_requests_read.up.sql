-- An organization's membership requests are read by its admins (GRANT) and platform support only, as legacy
-- (role.set.resolver.fields.ts:516-540); an UPDATE on the organization, such as Content Full Access holds, no longer
-- reads them (user 2026-12-17, #209 part 3). UPDATE still reads platform, space and document requests.
INSERT INTO public.condition_group (id) VALUES (101);
INSERT INTO public.predicate (id,group_id,node,edge,fact,"values") VALUES
 (233,101,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar,
  ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar]);
UPDATE public.implication SET condition=101 WHERE id IN (130,133);
