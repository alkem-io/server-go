-- rule: callout-form-framing-missing
-- class: orphaned
-- why: closure only: a callout form belongs one-to-one to a callout framing (OneToOne CalloutFraming, nullable false, ON DELETE CASCADE, JoinColumn framingId held by the form); the restore's FKs: framingId out (the owner) and callout_form_response.formId in (its children); a form whose framing is not admitted has no owner
-- cite: S:domain/collaboration/callout-form/callout.form.entity.ts:19-25; S:domain/collaboration/callout-framing/callout.framing.entity.ts:98-108
SELECT f.id FROM callout_form f
WHERE NOT EXISTS (SELECT 1 FROM admitted.callout_framing c WHERE c.id = f."framingId")
