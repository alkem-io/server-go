-- rule: nvp-no-application
-- class: orphaned
-- why: an nvp row is an answer of an application (Application.questions, ManyToMany through application_questions); one linked to no admitted application has no owner
-- cite: S:domain/access/application/application.entity.ts:31-32
SELECT n.id FROM nvp n
WHERE NOT EXISTS (
  SELECT 1 FROM admitted.application_questions q JOIN admitted.application a ON a.id = q."applicationId"
  WHERE q."nvpId" = n.id)
