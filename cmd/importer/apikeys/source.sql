-- CFG03: every admitted key plus the classified orphans.
SELECT jsonb_build_object('keys',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',k.id,'user_id',k."userId",
 'actor_id',k."actorId",'name',k.name,'description',k.description,'key_hash',k."keyHash",'scopes',k.scopes,
 'created_at',k."createdDate" AT TIME ZONE 'UTC','updated_at',k."updatedDate" AT TIME ZONE 'UTC',
 'expires_at',k."expiresAt" AT TIME ZONE 'UTC','last_used_at',k."lastUsedAt" AT TIME ZONE 'UTC',
 'ip',k."lastUsedFromIp",'active',k."isActive") ORDER BY k.id) FROM admitted.mcp_api_key k),'[]'),
 'orphans',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM import_classification.mcp_api_key WHERE class='orphaned'),'[]'))
