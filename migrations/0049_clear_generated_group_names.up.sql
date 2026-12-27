-- Clear the names the web client generated for new groups before client-web#10874 (issue #252). Its new-chat flow had
-- no name field and stored the picked people's display names joined by ", " (useNewChat.ts:66), which every viewer then
-- saw. Unnamed, a group shows the other members' names per viewer (FC-CONVERSATION-GROUP-NAME). A name is generated when
-- it has at least two parts and each part is the display name of a different member other than the creator: one holding
-- a credential on the room or named by one of its member events. Creation-time names and members are not stored, so
-- current ones decide; a group whose listed people left without a member event, as imported ones did, or renamed
-- themselves keeps its name. A deliberate name passing the test lists the room's own members and is shown the same way.
WITH named AS (
  SELECT r.id,e.created_by,p.display_name FROM public.room r
  JOIN public.entity e ON e.id=r.id JOIN public.profile p ON p.entity_id=r.id
  WHERE r.kind='group' AND p.display_name LIKE '%, %'
), parts AS (
  SELECT n.id,part,count(*) AS need FROM named n,unnest(string_to_array(n.display_name,', ')) part GROUP BY 1,2
), members AS (
  SELECT c.resource_id AS room,c.actor_id AS actor FROM public.credential c JOIN named n ON n.id=c.resource_id
  WHERE c.actor_id<>n.created_by
  UNION
  SELECT m.scope_id,m.state_key::uuid FROM public.message m JOIN named n ON n.id=m.scope_id
  JOIN public.attribute_type t ON t.id=m.kind_id AND t.namespace='native' AND t.name='member' AND t.kind='message'
  WHERE m.state_key<>n.created_by::text
), have AS (
  SELECT m.room,p.display_name AS part,count(*) AS have FROM members m JOIN public.profile p ON p.entity_id=m.actor GROUP BY 1,2
), generated AS (
  SELECT parts.id FROM parts LEFT JOIN have ON have.room=parts.id AND have.part=parts.part
  GROUP BY parts.id HAVING sum(parts.need)>=2 AND bool_and(coalesce(have.have,0)>=parts.need)
), cleared AS (
  UPDATE public.profile SET display_name=NULL,updated_at=now() WHERE entity_id IN (SELECT id FROM generated)
  RETURNING entity_id
)
UPDATE public.entity SET updated_at=now() WHERE id IN (SELECT entity_id FROM cleared);
