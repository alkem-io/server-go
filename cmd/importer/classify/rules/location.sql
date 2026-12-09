-- rule: location-profile-missing
-- class: orphaned
-- why: a location is owned one-to-one by a profile (profile.locationId); a location no admitted profile holds has no owner
-- cite: S:domain/common/profile/profile.entity.ts:61
SELECT l.id FROM location l
WHERE NOT EXISTS (SELECT 1 FROM admitted.profile p WHERE p."locationId" = l.id)
