-- Catalogued source-preparation step: the four TypeORM migrations of legacy server f155cae22
-- that the acceptance copy lacks (140 -> 144 rows in migrations_typeorm), replayed on a DISPOSABLE restore only.
-- The statements are the f155 files' up() queries verbatim, except that 1791100000000's count/log/throw becomes a temp
-- view (same predicate), an ids SELECT and a DO-block residual check; sha256 = git show f155cae22:src/migrations/<file>.
--   1790800000000-CreateDevicePushTokenTable.ts                 860cbce452e58d58920ba223cc7af1deb25d234ae663c61dcd3e39e9fe7588b6
--   1791100000000-SubspaceSidebarPositionalDefaults.ts          717173b3a067a533fc235bd218b2b208e139f54b5f6f296ab7d4f418b0827673
--   1791200000000-AddOrganizationAdministrationAuditCategory.ts 82024751466577a924a6cae48594593b1d9edebb2cf60989910c596dc3a9ba15
--   1791300000000-AddMatrixSessionAuditCategory.ts              585ad2c76d57a126091de452bc1e9c21235344ab561f5579b153d672065b7526
-- Run by restore-f155.sh with psql --single-transaction -v ON_ERROR_STOP=1 (TypeORM's migrationsTransactionMode 'all').
\pset format unaligned
\pset tuples_only on
\pset fieldsep ' '

-- 1790800000000 CreateDevicePushTokenTable
CREATE TABLE "device_push_token" (
        "id" uuid NOT NULL DEFAULT uuid_generate_v4(),
        "createdDate" TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now(),
        "updatedDate" TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now(),
        "version" integer NOT NULL,
        "token" character varying(512) NOT NULL,
        "platform" character varying(128) NOT NULL,
        "userId" uuid NOT NULL,
        PRIMARY KEY ("id"),
        CONSTRAINT "FK_device_push_token_userId" FOREIGN KEY ("userId") REFERENCES "user"("id") ON DELETE CASCADE ON UPDATE NO ACTION
      );
CREATE UNIQUE INDEX "IDX_device_push_token_token" ON "device_push_token" ("token");
INSERT INTO "migrations_typeorm"("timestamp", "name") VALUES (1790800000000, 'CreateDevicePushTokenTable1790800000000');

-- 1791100000000 SubspaceSidebarPositionalDefaults: the flows the rewrite relists (receipt ids), then the rewrite and
-- its residual check (the migration throws, rolling the transaction back, when any untouched flow remains).
CREATE TEMP VIEW f155_untouched_flow AS
WITH
  owned AS (
    SELECT c."innovationFlowId" AS flow_id
    FROM collaboration c
    JOIN space s ON s."collaborationId" = c.id AND s.level IN (1, 2)
    WHERE c."innovationFlowId" IS NOT NULL
    UNION
    SELECT c."innovationFlowId" AS flow_id
    FROM collaboration c
    JOIN template_content_space tcs ON tcs."collaborationId" = c.id AND tcs.level IN (1, 2)
    WHERE c."innovationFlowId" IS NOT NULL
  ),
  owned_with_states AS (
    SELECT DISTINCT ifs."innovationFlowId" AS flow_id
    FROM innovation_flow_state ifs
    JOIN owned o ON o.flow_id = ifs."innovationFlowId"
  ),
  untouched AS (
    SELECT ifs."innovationFlowId" AS flow_id
    FROM innovation_flow_state ifs
    JOIN owned o ON o.flow_id = ifs."innovationFlowId"
    GROUP BY ifs."innovationFlowId"
    HAVING bool_and(
      jsonb_typeof(ifs.settings -> 'sidebar') IS DISTINCT FROM 'array'
      OR ifs.settings -> 'sidebar' = '["intent","createPost","applicationButton","search","index"]'::jsonb
    )
  )
SELECT u.flow_id,
       (SELECT count(*) FROM owned_with_states) AS in_scope,
       CASE WHEN EXISTS (SELECT 1 FROM collaboration c JOIN space s ON s."collaborationId" = c.id AND s.level IN (1, 2)
                         WHERE c."innovationFlowId" = u.flow_id)
            THEN 'space' ELSE 'template_content_space' END AS owner
FROM untouched u;

SELECT 'F155_IN_SCOPE', coalesce(max(in_scope), 0) FROM f155_untouched_flow;
SELECT 'F155_RELISTED', flow_id, owner FROM f155_untouched_flow ORDER BY flow_id;

WITH ranked AS (
  SELECT
    ifs.id,
    ROW_NUMBER() OVER (
      PARTITION BY ifs."innovationFlowId"
      ORDER BY ifs."sortOrder" ASC, ifs.id ASC
    ) AS position
  FROM innovation_flow_state ifs
  JOIN f155_untouched_flow u ON u.flow_id = ifs."innovationFlowId"
)
UPDATE innovation_flow_state ifs
SET settings = jsonb_set(
  COALESCE(ifs.settings, '{}'::jsonb),
  '{sidebar}',
  CASE r.position
    WHEN 1 THEN '["intent","about","createPost","community","events","activity","index","subspaceLinks","virtualContributors","updates"]'::jsonb
    WHEN 2 THEN '["intent","createPost","search","applicationButton","contactLeads","addUser","virtualContributors","guidelines"]'::jsonb
    WHEN 3 THEN '["intent","createSubspace","createPost","search","applicationButton"]'::jsonb
    ELSE '["intent","createPost","applicationButton","search","index"]'::jsonb
  END,
  true
)
FROM ranked r
WHERE r.id = ifs.id;

DO $$
BEGIN
  IF (SELECT count(*) FROM f155_untouched_flow) > 0 THEN
    RAISE EXCEPTION 'SubspaceSidebarPositionalDefaults: untouched L1/L2 flows remain after the rewrite';
  END IF;
END $$;
DROP VIEW f155_untouched_flow;
INSERT INTO "migrations_typeorm"("timestamp", "name") VALUES (1791100000000, 'SubspaceSidebarPositionalDefaults1791100000000');

-- 1791200000000 AddOrganizationAdministrationAuditCategory
ALTER TYPE "platform_audit_category" ADD VALUE IF NOT EXISTS 'organization_administration';
INSERT INTO "migrations_typeorm"("timestamp", "name") VALUES (1791200000000, 'AddOrganizationAdministrationAuditCategory1791200000000');

-- 1791300000000 AddMatrixSessionAuditCategory
ALTER TYPE "platform_audit_category" ADD VALUE IF NOT EXISTS 'matrix_session';
INSERT INTO "migrations_typeorm"("timestamp", "name") VALUES (1791300000000, 'AddMatrixSessionAuditCategory1791300000000');
