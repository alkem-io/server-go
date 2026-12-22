-- A task card is a contribution like a text, link or document card: its creator gets CREATE on it, cascading to its
-- comment room (callout.contribution.service.authorization.ts:241-257, room.service.authorization.ts:33,80-99), and the
-- platform roles that move posts may move it (post.service.authorization.ts:120-152).
UPDATE public.predicate SET "values"="values"||ROW('string',NULL,NULL,'task')::public.authz_scalar WHERE id IN (118,226);
