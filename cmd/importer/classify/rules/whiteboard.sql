-- rule: whiteboard-owner-missing
-- class: orphaned
-- why: a whiteboard is owned one-to-one by a framing, a contribution or a whiteboard template (callout_framing.whiteboardId, callout_contribution.whiteboardId, template.whiteboardId); with none admitted it has no owner
-- cite: S:domain/collaboration/callout-framing/callout.framing.entity.ts:52; S:domain/collaboration/callout-contribution/callout.contribution.entity.ts:35; S:domain/template/template/template.entity.ts:79
SELECT w.id FROM whiteboard w
WHERE NOT EXISTS (SELECT 1 FROM admitted.callout_framing f WHERE f."whiteboardId" = w.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.callout_contribution c WHERE c."whiteboardId" = w.id)
  AND NOT EXISTS (SELECT 1 FROM admitted.template t WHERE t."whiteboardId" = w.id)

-- rule: whiteboard-callout-nameid-surplus
-- class: bug-heritage
-- why: legacy reserves the nameIDs of a callout's contribution whiteboards, posts and memos together and refuses a taken one; in a same-callout duplicate group every whiteboard after the earliest row is one the reservation refuses
-- cite: S:services/infrastructure/naming/naming.service.ts:160; S:domain/collaboration/callout/callout.service.ts:1164
SELECT d.id FROM (
  SELECT r.id, r.kind, row_number() OVER (PARTITION BY r."calloutId", r."nameID" ORDER BY r."createdDate", r.id) AS rn
  FROM (SELECT c."calloutId", w.id, w."nameID", w."createdDate", 'whiteboard' AS kind
          FROM admitted.callout_contribution c JOIN admitted.whiteboard w ON w.id = c."whiteboardId"
        UNION ALL
        SELECT c."calloutId", p.id, p."nameID", p."createdDate", 'post'
          FROM admitted.callout_contribution c JOIN admitted.post p ON p.id = c."postId"
        UNION ALL
        SELECT c."calloutId", m.id, m."nameID", m."createdDate", 'memo'
          FROM admitted.callout_contribution c JOIN admitted.memo m ON m.id = c."memoId") r) d
WHERE d.rn > 1 AND d.kind = 'whiteboard'
