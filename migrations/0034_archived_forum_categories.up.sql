-- A forum category can be archived: the forum no longer lists it, while the category, its discussions and their links
-- stay. Archived here are the five categories the forum stopped showing before the move to this server
-- (alkem-io/client-web#10932): newsletter and the four retired by the forum reorganisation.
UPDATE public.entity_type_config SET options = jsonb_set(options, '{archived_handles}',
 '["newsletter","platform-functionalities","community-building","challenge-centric","other"]')
WHERE entity_type = 'forum_category';
