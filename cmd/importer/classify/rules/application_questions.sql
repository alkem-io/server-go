-- rule: application-questions-endpoint-missing
-- class: orphaned
-- why: closure only: a row is one entry of the ManyToMany Application.questions join table (JoinTable application_questions, both key columns FK ON DELETE CASCADE); a row whose application or answer nvp is not admitted links a skipped endpoint
-- cite: S:domain/access/application/application.entity.ts:26-32
SELECT q."applicationId", q."nvpId" FROM application_questions q
WHERE NOT EXISTS (SELECT 1 FROM admitted.application a WHERE a.id = q."applicationId")
   OR NOT EXISTS (SELECT 1 FROM admitted.nvp n WHERE n.id = q."nvpId")
