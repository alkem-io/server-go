-- An organization is deleted by whoever may delete it: its admins and owners and Content Full Access (DELETE) and
-- platform support (DELETE_ORGANIZATION). The owners' own parking row is covered by the first implication.
DELETE FROM public.grant_rule WHERE id = 336;
INSERT INTO public.implication (id,target_type,target_kind,target_id,source,output,condition) VALUES
 (150,'organization',DEFAULT,DEFAULT,'DELETE','PARK_ACTOR_SCRUB',DEFAULT),
 (151,'organization',DEFAULT,DEFAULT,'DELETE_ORGANIZATION','PARK_ACTOR_SCRUB',DEFAULT);
