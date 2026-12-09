-- rule: user-group-owner-missing
-- class: orphaned
-- why: closure only: a user group belongs to an organization or to a community (ManyToOne Organization and ManyToOne Community, both ON DELETE CASCADE; the table's FKs: these 2 owner columns + its own profileId and authorizationId; none into user_group); one with neither admitted has no owner
-- cite: S:domain/community/user-group/user-group.entity.ts:14-34
SELECT g.id FROM user_group g
WHERE NOT EXISTS (SELECT 1 FROM admitted.organization o WHERE o.id = g."organizationId")
  AND NOT EXISTS (SELECT 1 FROM admitted.community c WHERE c.id = g."communityId")
