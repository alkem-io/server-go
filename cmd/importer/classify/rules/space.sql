-- rule: space-parent-missing
-- class: orphaned
-- why: a subspace belongs to its parent space (ManyToOne parentSpace, FK without cascade); one whose parent is not admitted has no owner (zero on an FK-intact restore; closes census exclusions over their subspaces)
-- cite: S:domain/space/space/space.entity.ts:42-50
SELECT s.id FROM space s
WHERE s."parentSpaceId" IS NOT NULL AND NOT EXISTS (SELECT 1 FROM admitted.space p WHERE p.id = s."parentSpaceId")

-- rule: space-about-missing
-- class: orphaned
-- why: a space without its required About has no source name or profile to import
-- cite: S:domain/space/space/space.entity.ts:85
SELECT s.id FROM space s
WHERE NOT EXISTS (SELECT 1 FROM space_about a WHERE a.id=s."aboutId")

-- rule: space-hierarchy-disagreement
-- class: refused
-- why: legacy creates an L0 without a parent and a subspace one level below its parent with its parent's levelZeroSpaceID; source preparation repairs only the known shapes, so any space whose declared level or levelZeroSpaceID still disagrees with its parent chain (or that no root reaches) refuses
-- cite: S:domain/space/space/space.service.ts:1656; S:domain/space/space/space.service.ts:1669; S:domain/space/account/account.service.ts:111
WITH RECURSIVE chain (id, root, depth) AS (
  SELECT id, id, 0 FROM space WHERE "parentSpaceId" IS NULL
  UNION ALL SELECT s.id, c.root, c.depth + 1 FROM space s JOIN chain c ON c.id = s."parentSpaceId")
SELECT s.id FROM space s LEFT JOIN chain c ON c.id = s.id
WHERE c.id IS NULL OR s.level <> c.depth OR (s.level > 0 AND s."levelZeroSpaceID" IS DISTINCT FROM c.root)

-- rule: space-role-definition-scope
-- class: refused
-- why: legacy scopes a space's role definitions to that space; an uncorrected mismatch after the shape repair refuses the space
-- cite: S:domain/space/space/space.service.ts:350; S:domain/access/role-set/role.set.service.ts:375-381
SELECT DISTINCT s.id FROM space s JOIN community c ON c.id = s."communityId"
JOIN role r ON r."roleSetId" = c."roleSetId" WHERE r.credential->>'resourceID' IS DISTINCT FROM s.id::text

-- rule: space-l0-nameid-surplus
-- class: bug-heritage
-- why: legacy reserves L0 nameIDs platform-wide (lower-cased) and refuses a taken one on create, rename and conversion to L0; in a duplicate group every L0 after the earliest is one the reservation refuses
-- cite: S:services/infrastructure/naming/naming.service.ts:48; S:domain/space/account/account.service.ts:102
SELECT d.id FROM (
  SELECT s.id, row_number() OVER (PARTITION BY lower(a."nameID") ORDER BY a."createdDate", s.id) AS rn
  FROM admitted.space s JOIN admitted.actor a ON a.id = s.id
  WHERE s.level = 0) d
WHERE d.rn > 1

-- rule: space-subspace-nameid-surplus
-- class: bug-heritage
-- why: legacy reserves subspace nameIDs within their L0 (all non-L0 spaces with the same levelZeroSpaceID) and refuses a taken one; in a duplicate group every subspace after the earliest is one the reservation refuses
-- cite: S:services/infrastructure/naming/naming.service.ts:28; S:domain/space/space/space.service.ts:1636
SELECT d.id FROM (
  SELECT s.id, row_number() OVER (PARTITION BY s."levelZeroSpaceID", a."nameID" ORDER BY a."createdDate", s.id) AS rn
  FROM admitted.space s JOIN admitted.actor a ON a.id = s.id
  WHERE s.level <> 0) d
WHERE d.rn > 1

-- rule: space-l0-restricted-nameid
-- class: bug-heritage
-- why: legacy appends RestrictedSpaceNames to the L0 reservation and refuses those words as L0 nameIDs ("already taken or restricted"); the list below is that legacy list verbatim
-- cite: S:common/enums/restricted.space.names.ts:1; S:services/infrastructure/naming/naming.service.ts:50
SELECT s.id FROM space s JOIN admitted.actor a ON a.id = s.id
WHERE s.level = 0 AND a."nameID" = ANY (ARRAY[
  'home', 'user', 'admin', 'vc', 'organization', 'documentation', 'innovation-library', 'innovation-packs',
  'innovation-hubs', 'forum', 'spaces', 'contributors', 'about', 'profile', 'restricted', 'docs', 'contact',
  'create-space', 'landing', 'identity', 'flows', 'root', 'root-admin', 'root-user', 'dashboard', 'start', 'login',
  'logout', 'register', 'settings', 'system', 'error', '404', '500', 'help', 'support', 'official-support', 'api',
  'faq', 'contact-us', 'feedback', 'test', 'null', 'undefined', 'graphql', 'graphql-api', 'ws', 'websocket', 'socket',
  'rest', 'official', 'admin-help', 'moderator', 'support-team', 'fake', 'scam', 'phishing', 'report', 'security',
  'malware', 'hacker', 'bitcoin', 'crypto', 'money', 'free', 'giveaway', 'auth', 'oauth', 'authentication',
  'authorization', 'identity-verification', 'callback', 'validation', 'validate', 'confirmation', 'confirm', 'verify',
  'verify-email', 'verify-identity', 'verify-phone', 'verify-account', 'token', 'access-token', 'terms', 'privacy',
  'terms-of-service', 'privacy-policy', 'cookie-policy', 'legal-notice', 'legal-terms', 'terms-and-conditions',
  'privacy-notice', 'nda', 'eula', 'gdpr', 'legal', 'cookie', 'alkemio', 'alchemy', 'alkemiofoundation',
  'alkemio-foundation', 'alkemiobv', 'alkemio-bv', 'cherrytwist', 'create-subspace', 'create-vc', 'create-user',
  'create-account', 'innovation-pack', 'innovation-hub', 'space', 'subspace', 'virtualcontributor',
  'virtual-contributor', 'virtual-contributors', 'org', 'official-features', 'updates', 'announcements', 'news',
  'releases', 'features', 'guides', 'resources', 'workspace', 'team', 'project', 'initiative', 'partners', 'community',
  'hub', 'event', 'events', 'office', 'timeline', 'calendar'
  ])
