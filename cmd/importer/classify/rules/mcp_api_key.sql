-- rule: mcp-api-key-principal-missing
-- class: orphaned
-- why: an MCP key authenticates as exactly one principal: a user-bound key sets userId (buildForUser), an actor-bound key sets actorId (buildForActor) (no FK in the restore); the principal is the key's functional reference, not attribution, so a key whose user or actor is not admitted has no owner (D1.md:295: a dangling functional reference is orphaned)
-- cite: S:services/mcp-server/auth/mcp-api-key.entity.ts:22-40; S:services/mcp-server/auth/mcp-api-key.service.ts:136-141
SELECT k.id FROM mcp_api_key k
WHERE NOT EXISTS (SELECT 1 FROM admitted."user" u WHERE u.id = k."userId")
  AND NOT EXISTS (SELECT 1 FROM admitted.actor a WHERE a.id = k."actorId")
