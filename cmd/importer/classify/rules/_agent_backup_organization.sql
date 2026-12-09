-- rule: agent-backup-organization-dropped-agent
-- class: orphaned
-- why: every row is a snapshot of organization."agentId" taken by migration RemoveAgentColumnsFromEntities before it dropped that column; the only reader (its down()) writes the value back as a FOREIGN KEY to "agent", and DropAgentTable then dropped the agent table itself, so a row naming an agent names an entity whose table no longer exists (to_regclass('public.agent') IS NULL; agentId survives only in the 5 backups) — the same reason D1 orphans _agent_table_backup; a NULL agentId names no agent and is not refused by this evidence
-- cite: S:migrations/1771000012000-RemoveAgentColumnsFromEntities.ts:15-16; S:migrations/1771000012000-RemoveAgentColumnsFromEntities.ts:94; S:migrations/1771000012000-RemoveAgentColumnsFromEntities.ts:149-150; S:migrations/1771000012000-RemoveAgentColumnsFromEntities.ts:205; S:migrations/1771000013000-DropAgentTable.ts:71
SELECT b.id FROM _agent_backup_organization b
WHERE b."agentId" IS NOT NULL AND to_regclass('public.agent') IS NULL
