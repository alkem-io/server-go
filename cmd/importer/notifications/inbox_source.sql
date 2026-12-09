-- Original event time, state and typed source references.
SELECT COALESCE(jsonb_agg(to_jsonb(legacy) ORDER BY created_at,id),'[]') FROM (
 SELECT n.id,n.type,n.state,n."triggeredAt" AT TIME ZONE 'UTC' created_at,n."receiverID" recipient,
  n."messageID" message_event,
  (SELECT COALESCE(jsonb_agg(jsonb_build_object('kind',r.kind,'family',r.family,'id',r.id,
      'absent',r.kind='actors' AND NOT EXISTS(SELECT FROM public.actor a WHERE a.id=r.id))),'[]')
   FROM (VALUES ('actors','actor',n."triggeredByID"),('actors','actor',n."userID"),('actors','actor',n."contributorActorId"),
     ('spaces','space',n."spaceID"),('organizations','organization',n."organizationID"),
     ('requests','application',n."applicationID"),('requests','invitation',n."invitationID"),
     ('posts','callout',n."calloutID"),('posts','callout_contribution',n."contributionID"),
     ('posts','calendar_event',n."calendarEventID"),('rooms','room',n."roomID")) r(kind,family,id)
    WHERE r.id IS NOT NULL) refs
 FROM admitted.in_app_notification n
) legacy;
