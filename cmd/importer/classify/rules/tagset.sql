-- rule: tagset-owner-missing
-- class: orphaned
-- why: a tagset belongs to a profile or a classification (ManyToOne profile, ManyToOne classification) or is owned one-to-one by a file (file.tagsetId); with none of them admitted it has no owner
-- cite: S:domain/common/tagset/tagset.entity.ts:39; S:domain/common/tagset/tagset.entity.ts:50; S:domain/storage/document/document.entity.ts:74
SELECT t.id FROM tagset t
WHERE NOT EXISTS (SELECT 1 FROM admitted.profile p WHERE p.id = t."profileId")
  AND NOT EXISTS (SELECT 1 FROM admitted.classification c WHERE c.id = t."classificationId")
  AND NOT EXISTS (SELECT 1 FROM admitted.file f WHERE f."tagsetId" = t.id)

-- rule: tagset-profile-name-surplus
-- class: bug-heritage
-- why: legacy refuses a second tagset with the same name on one profile ("Already exists a Tagset with the given name"); in a same-profile duplicate group every row after the earliest is one that check refuses
-- cite: S:domain/common/tagset/tagset.service.ts:276
SELECT d.id FROM (
  SELECT t.id, row_number() OVER (PARTITION BY t."profileId", t.name ORDER BY t."createdDate", t.id) AS rn
  FROM admitted.tagset t WHERE t."profileId" IS NOT NULL) d
WHERE d.rn > 1

-- rule: tagset-flow-state-unmatched
-- class: bug-heritage
-- why: a callout's select-one flow-state tag must name a state of its collaboration's flow (legacy resets unmatched tags to an allowed value on every flow change); a stored tag equal to no state name is a non-enum value
-- cite: S:domain/common/tagset/tagset.service.ts:233
SELECT t.id FROM admitted.tagset t
JOIN admitted.callout c ON c."classificationId" = t."classificationId"
JOIN admitted.collaboration co ON co."calloutsSetId" = c."calloutsSetId"
WHERE t.name = 'flow-state'
  AND NOT EXISTS (SELECT 1 FROM admitted.innovation_flow_state s
                  WHERE s."innovationFlowId" = co."innovationFlowId" AND s."displayName" = t.tags)
