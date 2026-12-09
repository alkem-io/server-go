-- rule: authorization-policy-unowned
-- class: orphaned
-- why: a policy exists only as the one-to-one `authorization` of its entity (AuthorizableEntity OneToOne JoinColumn held by the owner); a policy held by no admitted owner has no entity. Owner columns: the restore has 58 FKs into authorization_policy = 57 authorizationId owner columns + the parentAuthorizationPolicyId self-pointer (ManyToOne, not an owner); the 57 are exactly the 57 legacy AuthorizableEntity/NameableEntity tables and all 57 are used here (actor, ai_persona, ai_server, application, calendar, calendar_event, callout, callout_contribution, callout_framing, callouts_set, classification, collabora_document, collaboration, communication, community, community_guidelines, conversation, discussion, file, forum, innovation_flow, innovation_flow_state, innovation_hub, innovation_pack, invitation, knowledge_base, library, license, license_policy, licensing_framework, link, media_gallery, memo, messaging, organization_verification, platform, platform_invitation, poll, post, profile, reference, role_set, room, space_about, storage_aggregator, storage_bucket, tagset, template, template_content_space, template_default, templates_manager, templates_set, timeline, user_group, user_settings, visual, whiteboard; the actor CTI parent counts only when its user/organization/virtual_contributor/virtual_assistant/account/space child is admitted). Not owners: the 6 FK-less authorizationId columns of the dropped-migration backups (_agent_table_backup, _auth_profile_backup_x5), no entity reads them and all 2,610 ids of theirs that resolve are also held by a live owner
-- cite: S:domain/common/entity/authorizable-entity/authorizable.entity.ts:10-16; S:domain/actor/actor/actor.entity.ts:33
WITH live_actor AS (
  SELECT id FROM admitted."user" UNION ALL SELECT id FROM admitted.organization
  UNION ALL SELECT id FROM admitted.virtual_contributor UNION ALL SELECT id FROM admitted.virtual_assistant
  UNION ALL SELECT id FROM admitted.account UNION ALL SELECT id FROM admitted.space),
owner_ref(aid) AS (
  SELECT a."authorizationId" FROM admitted.actor a JOIN live_actor l ON l.id = a.id UNION ALL
  SELECT o."authorizationId" FROM admitted."ai_persona" o UNION ALL
  SELECT o."authorizationId" FROM admitted."ai_server" o UNION ALL
  SELECT o."authorizationId" FROM admitted."application" o UNION ALL
  SELECT o."authorizationId" FROM admitted."calendar" o UNION ALL
  SELECT o."authorizationId" FROM admitted."calendar_event" o UNION ALL
  SELECT o."authorizationId" FROM admitted."callout" o UNION ALL
  SELECT o."authorizationId" FROM admitted."callout_contribution" o UNION ALL
  SELECT o."authorizationId" FROM admitted."callout_framing" o UNION ALL
  SELECT o."authorizationId" FROM admitted."callouts_set" o UNION ALL
  SELECT o."authorizationId" FROM admitted."classification" o UNION ALL
  SELECT o."authorizationId" FROM admitted."collabora_document" o UNION ALL
  SELECT o."authorizationId" FROM admitted."collaboration" o UNION ALL
  SELECT o."authorizationId" FROM admitted."communication" o UNION ALL
  SELECT o."authorizationId" FROM admitted."community" o UNION ALL
  SELECT o."authorizationId" FROM admitted."community_guidelines" o UNION ALL
  SELECT o."authorizationId" FROM admitted."conversation" o UNION ALL
  SELECT o."authorizationId" FROM admitted."discussion" o UNION ALL
  SELECT o."authorizationId" FROM admitted."file" o UNION ALL
  SELECT o."authorizationId" FROM admitted."forum" o UNION ALL
  SELECT o."authorizationId" FROM admitted."innovation_flow" o UNION ALL
  SELECT o."authorizationId" FROM admitted."innovation_flow_state" o UNION ALL
  SELECT o."authorizationId" FROM admitted."innovation_hub" o UNION ALL
  SELECT o."authorizationId" FROM admitted."innovation_pack" o UNION ALL
  SELECT o."authorizationId" FROM admitted."invitation" o UNION ALL
  SELECT o."authorizationId" FROM admitted."knowledge_base" o UNION ALL
  SELECT o."authorizationId" FROM admitted."library" o UNION ALL
  SELECT o."authorizationId" FROM admitted."license" o UNION ALL
  SELECT o."authorizationId" FROM admitted."license_policy" o UNION ALL
  SELECT o."authorizationId" FROM admitted."licensing_framework" o UNION ALL
  SELECT o."authorizationId" FROM admitted."link" o UNION ALL
  SELECT o."authorizationId" FROM admitted."media_gallery" o UNION ALL
  SELECT o."authorizationId" FROM admitted."memo" o UNION ALL
  SELECT o."authorizationId" FROM admitted."messaging" o UNION ALL
  SELECT o."authorizationId" FROM admitted."organization_verification" o UNION ALL
  SELECT o."authorizationId" FROM admitted."platform" o UNION ALL
  SELECT o."authorizationId" FROM admitted."platform_invitation" o UNION ALL
  SELECT o."authorizationId" FROM admitted."poll" o UNION ALL
  SELECT o."authorizationId" FROM admitted."post" o UNION ALL
  SELECT o."authorizationId" FROM admitted."profile" o UNION ALL
  SELECT o."authorizationId" FROM admitted."reference" o UNION ALL
  SELECT o."authorizationId" FROM admitted."role_set" o UNION ALL
  SELECT o."authorizationId" FROM admitted."room" o UNION ALL
  SELECT o."authorizationId" FROM admitted."space_about" o UNION ALL
  SELECT o."authorizationId" FROM admitted."storage_aggregator" o UNION ALL
  SELECT o."authorizationId" FROM admitted."storage_bucket" o UNION ALL
  SELECT o."authorizationId" FROM admitted."tagset" o UNION ALL
  SELECT o."authorizationId" FROM admitted."template" o UNION ALL
  SELECT o."authorizationId" FROM admitted."template_content_space" o UNION ALL
  SELECT o."authorizationId" FROM admitted."template_default" o UNION ALL
  SELECT o."authorizationId" FROM admitted."templates_manager" o UNION ALL
  SELECT o."authorizationId" FROM admitted."templates_set" o UNION ALL
  SELECT o."authorizationId" FROM admitted."timeline" o UNION ALL
  SELECT o."authorizationId" FROM admitted."user_group" o UNION ALL
  SELECT o."authorizationId" FROM admitted."user_settings" o UNION ALL
  SELECT o."authorizationId" FROM admitted."visual" o UNION ALL
  SELECT o."authorizationId" FROM admitted."whiteboard" o)
SELECT p.id FROM authorization_policy p
WHERE NOT EXISTS (SELECT 1 FROM owner_ref r WHERE r.aid = p.id)

-- rule: authorization-policy-non-enum-type
-- class: bug-heritage
-- why: `type` is typed AuthorizationPolicyType (64 values); a stored type outside the enum (ai-persona-service, template_default, space-defaults, templates_manager, templates_set, '', context) is a non-enum value
-- cite: S:common/enums/authorization.policy.type.ts:3-68; S:domain/common/authorization-policy/authorization.policy.entity.ts:24-25
SELECT p.id FROM authorization_policy p
WHERE p.type NOT IN (
  'actor', 'callout', 'callouts-set', 'callout-contribution', 'callout-framing', 'collaboration', 'communication-conversation', 'communication-messaging',
  'innovation-flow', 'innovation-flow-state', 'innovation-hub', 'innovation-pack', 'link', 'post', 'whiteboard', 'memo',
  'media-gallery', 'knowledge-base', 'profile', 'classification', 'reference', 'tagset', 'visual', 'communication',
  'room', 'ai-persona', 'ai-server', 'application', 'role-set', 'community', 'community-guidelines', 'invitation',
  'forum', 'platform', 'discussion', 'user', 'user-group', 'user-settings', 'organization', 'organization-verification',
  'virtual-contributor', 'virtual-assistant', 'space', 'space-about', 'account', 'document', 'storage-aggregator', 'storage-bucket',
  'template', 'template-content-space', 'templates-set', 'templates-manager', 'template-default', 'poll', 'calendar', 'calendar-event',
  'timeline', 'library', 'in-memory', 'licensing', 'license', 'license-policy', 'collabora-document', 'unknown')
