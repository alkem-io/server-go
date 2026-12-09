-- rule: application-endpoint-missing
-- class: orphaned
-- why: closure only: an application is one user's request to join one role set (ManyToOne roleSet and ManyToOne user, both NOT NULL in data and ON DELETE CASCADE: legacy deletes the application with either); one whose role set or applicant is not admitted is a dependent of a skipped endpoint. Owner columns: application holds 4 FKs (roleSetId, userId = these endpoints; authorizationId, lifecycleId = its own one-to-one children); the 2 FKs into application (application_questions, in_app_notification) are its children
-- cite: S:domain/access/application/application.entity.ts:34-54
SELECT a.id FROM application a
WHERE NOT EXISTS (SELECT 1 FROM admitted.role_set s WHERE s.id = a."roleSetId")
   OR NOT EXISTS (SELECT 1 FROM admitted."user" u WHERE u.id = a."userId")
