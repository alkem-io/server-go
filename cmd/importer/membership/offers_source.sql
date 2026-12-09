-- MEM10: every admitted whiteboard whose stored legacy policy holds the
-- guest toggle's 'public-access' rule for global-guest (S:src/domain/common/whiteboard/whiteboard.guest-access.service.ts:24,164).
SELECT COALESCE(jsonb_agg(w.id ORDER BY w.id),'[]') FROM admitted.whiteboard w JOIN authorization_policy p ON p.id=w."authorizationId"
WHERE EXISTS(SELECT FROM jsonb_array_elements(p."credentialRules"::jsonb) r CROSS JOIN LATERAL jsonb_array_elements(r->'criterias') c
 WHERE r->>'name'='public-access' AND c->>'type'='global-guest')
