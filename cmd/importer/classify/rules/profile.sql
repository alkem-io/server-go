-- rule: profile-unowned
-- class: orphaned
-- why: a profile exists only as the one-to-one `profile` of its owner (OneToOne JoinColumn held by the owner); a profile held by no admitted owner has none. Owner columns: the restore has 20 FKs into profile = 17 one-to-one owner columns (actor, calendar_event, callout_framing, collabora_document, community_guidelines, discussion, innovation_flow, innovation_hub, innovation_pack, knowledge_base, link, memo, post, space_about, template, user_group, whiteboard) + 3 child FKs (reference, tagset, visual ManyToOne to their profile, not owners); the 17 are exactly the legacy entities with a Profile OneToOne (NameableEntity: actor, post, memo, whiteboard, innovation_hub, innovation_pack, calendar_event, discussion, template; direct: callout_framing, collabora_document, innovation_flow, link, knowledge_base, community_guidelines, user_group, space_about) and all 17 are used here; the actor CTI parent counts only when its user/organization/virtual_contributor/virtual_assistant/account/space child is admitted
-- cite: S:domain/common/entity/nameable-entity/nameable.entity.ts:10; S:domain/collaboration/callout-framing/callout.framing.entity.ts:21; S:domain/space/space.about/space.about.entity.ts:16
WITH live_actor AS (
  SELECT id FROM admitted."user" UNION ALL SELECT id FROM admitted.organization
  UNION ALL SELECT id FROM admitted.virtual_contributor UNION ALL SELECT id FROM admitted.virtual_assistant
  UNION ALL SELECT id FROM admitted.account UNION ALL SELECT id FROM admitted.space),
owner_ref(pid) AS (
  SELECT a."profileId" FROM admitted.actor a JOIN live_actor l ON l.id = a.id UNION ALL
  SELECT o."profileId" FROM admitted.calendar_event o UNION ALL
  SELECT o."profileId" FROM admitted.callout_framing o UNION ALL
  SELECT o."profileId" FROM admitted.collabora_document o UNION ALL
  SELECT o."profileId" FROM admitted.community_guidelines o UNION ALL
  SELECT o."profileId" FROM admitted.discussion o UNION ALL
  SELECT o."profileId" FROM admitted.innovation_flow o UNION ALL
  SELECT o."profileId" FROM admitted.innovation_hub o UNION ALL
  SELECT o."profileId" FROM admitted.innovation_pack o UNION ALL
  SELECT o."profileId" FROM admitted.knowledge_base o UNION ALL
  SELECT o."profileId" FROM admitted.link o UNION ALL
  SELECT o."profileId" FROM admitted.memo o UNION ALL
  SELECT o."profileId" FROM admitted.post o UNION ALL
  SELECT o."profileId" FROM admitted.space_about o UNION ALL
  SELECT o."profileId" FROM admitted.template o UNION ALL
  SELECT o."profileId" FROM admitted.user_group o UNION ALL
  SELECT o."profileId" FROM admitted.whiteboard o)
SELECT p.id FROM profile p
WHERE NOT EXISTS (SELECT 1 FROM owner_ref r WHERE r.pid = p.id)
