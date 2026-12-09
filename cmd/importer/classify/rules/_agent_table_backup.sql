-- rule: agent-table-backup-dropped-agent
-- class: orphaned
-- why: every row is a SELECT * snapshot of the `agent` table taken by migration DropAgentTable, which then dropped the table and the owners' agentId columns; no entity of the type exists any more (none of the 2,668 authorizationIds resolves either), so no row has an owner
-- cite: S:migrations/1771000013000-DropAgentTable.ts:9
SELECT t.id FROM _agent_table_backup t
WHERE to_regclass('public.agent') IS NULL
