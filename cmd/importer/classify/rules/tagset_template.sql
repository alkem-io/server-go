-- rule: tagset_template-owner-missing
-- class: orphaned
-- why: a tagset template belongs to its set (ManyToOne tagsetTemplateSet); a task-board template is created standalone (no set) and is held by the board's tagsets (tagset.tagsetTemplateId); a template with no admitted holder of its kind has no owner
-- cite: S:domain/common/tagset-template/tagset.template.entity.ts:61; S:domain/collaboration/callout/callout.service.ts:368; S:domain/collaboration/callout/task-board/task.board.service.ts:59
SELECT tt.id FROM tagset_template tt
WHERE (tt."tagsetTemplateSetId" IS NOT NULL
       AND NOT EXISTS (SELECT 1 FROM admitted.tagset_template_set s WHERE s.id = tt."tagsetTemplateSetId"))
   OR (tt."tagsetTemplateSetId" IS NULL
       AND NOT EXISTS (SELECT 1 FROM admitted.tagset t WHERE t."tagsetTemplateId" = tt.id))
