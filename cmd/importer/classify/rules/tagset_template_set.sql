-- rule: tagset_template_set-callouts_set-missing
-- class: orphaned
-- why: a tagset template set is owned one-to-one by a callouts set (callouts_set.tagsetTemplateSetId); a set no admitted callouts set holds has no owner
-- cite: S:domain/collaboration/callouts-set/callouts.set.entity.ts:33
SELECT s.id FROM tagset_template_set s
WHERE NOT EXISTS (SELECT 1 FROM admitted.callouts_set cs WHERE cs."tagsetTemplateSetId" = s.id)
