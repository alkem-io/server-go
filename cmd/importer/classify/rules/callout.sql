-- rule: callout-owner-missing
-- class: orphaned
-- why: a callout lives in a callouts set (ManyToOne calloutsSet) or is the body of a callout template (template.callout OneToOne); with neither admitted it has no owner
-- cite: S:domain/collaboration/callout/callout.entity.ts:89; S:domain/template/template/template.entity.ts:71
SELECT c.id FROM callout c
WHERE NOT EXISTS (SELECT 1 FROM admitted.callouts_set cs WHERE cs.id = c."calloutsSetId")
  AND NOT EXISTS (SELECT 1 FROM admitted.template t WHERE t."calloutId" = c.id)

-- rule: callout-set-nameid-surplus
-- class: bug-heritage
-- why: legacy reserves callout nameIDs per callouts set and refuses a taken one; in a same-set duplicate group every row after the earliest is one the reservation refuses
-- cite: S:services/infrastructure/naming/naming.service.ts:67
SELECT d.id FROM (
  SELECT c.id, row_number() OVER (PARTITION BY c."calloutsSetId", c."nameID" ORDER BY c."createdDate", c.id) AS rn
  FROM admitted.callout c WHERE c."calloutsSetId" IS NOT NULL) d
WHERE d.rn > 1

-- rule: callout-empty-nameid
-- class: bug-heritage
-- why: the legacy NameID scalar refuses a value that does not match ^[a-zA-Z0-9-]+$, so an empty nameID is a value no legacy write admits
-- cite: S:domain/common/scalars/scalar.nameid.ts:12
SELECT c.id FROM callout c WHERE c."nameID" = ''
