-- An organization is deleted by whoever may delete it: its admins and owners and Content Full Access (DELETE) and
-- platform support (DELETE_ORGANIZATION). The owners' own parking row is covered by the first implication. The Platform
-- Users Admin has no organization delete path: its scrub row goes, and an organization is parked in scrub mode only.
DELETE FROM public.grant_rule WHERE id IN (336,339);
INSERT INTO public.implication (id,target_type,target_kind,target_id,source,output,condition) VALUES
 (150,'organization',DEFAULT,DEFAULT,'DELETE','PARK_ACTOR_SCRUB',DEFAULT),
 (151,'organization',DEFAULT,DEFAULT,'DELETE_ORGANIZATION','PARK_ACTOR_SCRUB',DEFAULT);
UPDATE public.entity_type_config SET options=jsonb_set(options,'{modes,organization}','["scrub"]')
WHERE entity_type='parked_actor';
