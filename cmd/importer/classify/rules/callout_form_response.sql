-- rule: callout-form-response-form-missing
-- class: orphaned
-- why: closure only: a response belongs to one callout form (ManyToOne CalloutForm, nullable false, ON DELETE CASCADE); one whose form is not admitted has no parent. createdBy (ManyToOne User, ON DELETE SET NULL) is attribution, not an owner
-- cite: S:domain/collaboration/callout-form-response/callout.form.response.entity.ts:30-48
SELECT r.id FROM callout_form_response r
WHERE NOT EXISTS (SELECT 1 FROM admitted.callout_form f WHERE f.id = r."formId")
