-- rule: callout_contribution-callout-missing
-- class: orphaned
-- why: a contribution belongs to its callout (ManyToOne callout); a contribution whose callout is not admitted has no parent
-- cite: S:domain/collaboration/callout-contribution/callout.contribution.entity.ts:92
SELECT cc.id FROM callout_contribution cc
WHERE NOT EXISTS (SELECT 1 FROM admitted.callout c WHERE c.id = cc."calloutId")

-- rule: callout_contribution-type-child-mismatch
-- class: bug-heritage
-- why: the contribution type names the one child it carries (post, whiteboard, link, memo, collabora_document); a row whose child set disagrees with its type is an inconsistent type/child pair
-- cite: S:domain/collaboration/callout-contribution/callout.contribution.entity.ts:27
SELECT cc.id FROM callout_contribution cc
WHERE (cc."postId" IS NOT NULL) <> (cc.type = 'post')
   OR (cc."whiteboardId" IS NOT NULL) <> (cc.type = 'whiteboard')
   OR (cc."linkId" IS NOT NULL) <> (cc.type = 'link')
   OR (cc."memoId" IS NOT NULL) <> (cc.type = 'memo')
   OR (cc."collaboraDocumentId" IS NOT NULL) <> (cc.type = 'collabora_document')
