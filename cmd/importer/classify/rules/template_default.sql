-- rule: template_default-manager-missing
-- class: orphaned
-- why: a template default belongs to its templates manager (ManyToOne templatesManager); a default with no admitted manager has no parent
-- cite: S:domain/template/template-default/template.default.entity.ts:25
SELECT d.id FROM template_default d
WHERE NOT EXISTS (SELECT 1 FROM admitted.templates_manager m WHERE m.id = d."templatesManagerId")
