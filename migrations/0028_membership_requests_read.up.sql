-- An organization's or a Space's membership requests are read as legacy listed them (role.set.resolver.fields.ts:476-540):
-- applications by GRANT, invitations by whoever may invite, and an organization's by platform support. UPDATE no longer
-- reads them (#209); it still reads platform and document requests.
INSERT INTO public.condition_group (id) VALUES (101);
INSERT INTO public.predicate (id,group_id,node,edge,fact,"values") VALUES
 (233,101,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar,
  ROW('string',NULL,NULL,'document')::public.authz_scalar]);
UPDATE public.implication SET condition=101 WHERE id IN (130,133);
-- A Space's INVITE reaches its invitations, and only them, and reads them; the inviter's own read rows go.
UPDATE public.grant_rule SET cascade=true WHERE id IN (261,264,267,270);
UPDATE public.inheritance SET excluded=excluded||'INVITE'::public.authz_privilege WHERE id IN (8,11,13,14,15,18,19,20,22,23);
DELETE FROM public.grant_rule WHERE id IN (374,375);
INSERT INTO public.implication (id,target_type,target_kind,target_id,source,output,condition) VALUES
 (152,'membership_request',DEFAULT,DEFAULT,'INVITE','READ',DEFAULT),
 (153,'membership_request',DEFAULT,DEFAULT,'INVITE','READ_META',DEFAULT);
