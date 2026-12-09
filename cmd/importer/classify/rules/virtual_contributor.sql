-- rule: virtual-contributor-body-of-knowledge-gone
-- class: orphaned
-- why: an `alkemio-space` virtual contributor's body of knowledge is the space named by "bodyOfKnowledgeID" (read as that space id); one naming no admitted space is a dangling functional reference
-- cite: S:domain/community/virtual-contributor/virtual.contributor.entity.ts:61; S:services/api/conversion/conversion.resolver.mutations.ts:429
SELECT v.id FROM virtual_contributor v
WHERE v."bodyOfKnowledgeType" = 'alkemio-space'
  AND NOT EXISTS (SELECT 1 FROM admitted.space s WHERE s.id::text = v."bodyOfKnowledgeID")

-- rule: virtual-contributor-no-account
-- class: orphaned
-- why: closure only: a virtual contributor is hosted by one account (ManyToOne account); one whose account is NULL or not admitted is a dependent of a skipped host
-- cite: S:domain/community/virtual-contributor/virtual.contributor.entity.ts:39-48
SELECT v.id FROM virtual_contributor v
WHERE NOT EXISTS (SELECT 1 FROM admitted.account a WHERE a.id = v."accountId")
