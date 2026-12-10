-- Original event time, state and typed source references.
SELECT COALESCE(jsonb_agg(to_jsonb(legacy) ORDER BY created_at,id),'[]') FROM (
 SELECT n.id,n.type,n.state,n."triggeredAt" AT TIME ZONE 'UTC' created_at,n."receiverID" recipient,
  n."messageID" message_event,
  (SELECT COALESCE(jsonb_agg(jsonb_build_object('kind',r.kind,'family',r.family,'id',r.id,
      'absent',r.kind='actors' AND NOT EXISTS(SELECT FROM public.actor a WHERE a.id=r.id))
      ORDER BY r.actor_position),'[]')
   FROM (VALUES ('actors','actor',n."triggeredByID",1),('actors','actor',n."userID",2),('actors','actor',n."contributorActorId",3),
     ('spaces','space',n."spaceID",NULL),('organizations','organization',n."organizationID",NULL),
     ('requests','application',n."applicationID",NULL),('requests','invitation',n."invitationID",NULL),
     ('posts','callout',n."calloutID",NULL),('posts','callout_contribution',n."contributionID",NULL),
     ('posts','calendar_event',n."calendarEventID",NULL),('rooms','room',n."roomID",NULL)) r(kind,family,id,actor_position)
    WHERE r.id IS NOT NULL) refs
 FROM admitted.in_app_notification n
) legacy;
