WITH role_counts AS (
  SELECT "actorId", count(*) AS roles
  FROM admitted.credential
  WHERE "actorId" IS NOT NULL AND type NOT IN ('global-anonymous','global-registered')
    AND type NOT LIKE 'feature-%' AND type NOT LIKE 'space-feature-%'
    AND type NOT LIKE 'space-license-%' AND type NOT LIKE 'account-license-%'
  GROUP BY "actorId"
)
SELECT u.id, u."accountID", a."createdDate",
       u."firstName", u."lastName", lower(u.email), a."nameID", u.phone, u."authenticationID",
       jsonb_strip_nulls(jsonb_build_object(
         'dashboard',jsonb_build_object('activity_view',(s.dashboard->>'activityView')::boolean),
         'notification_sounds',jsonb_build_object('chat_message',(s.notification#>>'{sound,chatMessage}')::boolean,
           'in_app',(s.notification#>>'{sound,inAppNotification}')::boolean),
         'contribution_roles_publicly_visible',(s.privacy->>'contributionRolesPubliclyVisible')::boolean,
         'language',NULLIF(s.language,''),
         'language_offer_answered',CASE WHEN s."languageOfferAnswered" THEN true END,
         'home_space',CASE WHEN s."homeSpace"->>'spaceID' IS NOT NULL
           THEN jsonb_build_object('id',s."homeSpace"->'spaceID','auto_redirect',s."homeSpace"->'autoRedirect') END)),
       (s.communication->>'allowOtherUsersToSendMessages')::boolean,
       (s.communication->>'allowOtherUsersToContactViaEmail')::boolean,
       ARRAY(SELECT c->>'capability' FROM jsonb_array_elements(s.assistant->'enabledCapabilities') c WHERE (c->>'enabled')::boolean ORDER BY 1),
       s."designVersion" IS NOT NULL,
       aa."createdDate", u."serviceProfile", s.notification,
       p.id, aa."profileId", a."updatedDate", aa."updatedDate", COALESCE(c.roles,0)
FROM admitted."user" u
JOIN admitted.actor a ON a.id=u.id
JOIN admitted.account host ON host.id=u."accountID"
JOIN admitted.actor aa ON aa.id=host.id
JOIN admitted.profile p ON p.id=a."profileId"
LEFT JOIN admitted.user_settings s ON s.id=u."settingsId"
LEFT JOIN role_counts c ON c."actorId"=u.id
ORDER BY u.id;
