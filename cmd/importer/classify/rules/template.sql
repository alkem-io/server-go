-- rule: template-set-missing
-- class: orphaned
-- why: a template belongs to its templates set (ManyToOne templatesSet); a template with no admitted set has no parent (D1 counts 0; closure rule along the required owner)
-- cite: S:domain/template/template/template.entity.ts:41
SELECT t.id FROM template t
WHERE NOT EXISTS (SELECT 1 FROM admitted.templates_set s WHERE s.id = t."templatesSetId")

-- rule: template-set-nameid-surplus
-- class: bug-heritage
-- why: legacy reserves template nameIDs per templates set and refuses a taken one; in a same-set duplicate group every row after the earliest is one the reservation refuses
-- cite: S:services/infrastructure/naming/naming.service.ts:83
SELECT d.id FROM (
  SELECT t.id, row_number() OVER (PARTITION BY t."templatesSetId", t."nameID" ORDER BY t."createdDate", t.id) AS rn
  FROM admitted.template t) d
WHERE d.rn > 1
