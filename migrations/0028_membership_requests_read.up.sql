-- An organization's or a space's membership requests are read as legacy listed them: applications by GRANT,
-- invitations by whoever may invite, and organization requests by platform support (role.set.resolver.fields.ts:476-540).
-- UPDATE, such as Content Full Access holds, no longer reads them (#209); it still reads platform and document requests.
INSERT INTO public.condition_group (id) VALUES (101);
INSERT INTO public.predicate (id,group_id,node,edge,fact,"values") VALUES
 (233,101,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar,
  ROW('string',NULL,NULL,'document')::public.authz_scalar]);
UPDATE public.implication SET condition=101 WHERE id IN (130,133);
