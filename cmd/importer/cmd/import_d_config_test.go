package main

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
)

func TestImporterPlatformAndLicensingRootTimestamps(t *testing.T) {
	f := newImportFixture(t, "Configuration fixture")
	ctx := t.Context()
	framework, missingVC := uuid.New(), uuid.New()
	_, err := f.source.Exec(ctx, `
 INSERT INTO licensing_framework(id,version,"createdDate","updatedDate")
 VALUES($1,1,'2011-01-02T03:04:05Z','2012-01-02T03:04:05Z');
 UPDATE platform SET "licensingFrameworkId"=$1, "createdDate"='2013-01-02T03:04:05Z',
  "updatedDate"='2014-01-02T03:04:05Z',
  settings='{"integration":{"notificationEmailBlacklist":["  User@Example.Test ","user@example.test","recipient@example.test"]}}',
  "wellKnownVirtualContributors"=jsonb_build_object('mappings',jsonb_build_array(
    jsonb_build_object('wellKnown','CHAT_GUIDANCE','virtualContributorID',$2::uuid)))`,
		pgx.QueryExecModeSimpleProtocol, framework, missingVC)
	require.NoError(t, err)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))

	for kind, years := range map[string][2]int{"platform": {2013, 2014}, "licensing": {2011, 2012}} {
		var created, updated time.Time
		require.NoError(t, f.target.QueryRow(ctx,
			"SELECT created_at,updated_at FROM entity WHERE entity_type=$1::authz_entity_type", kind).Scan(&created, &updated))
		require.Equal(t, time.Date(years[0], 1, 2, 3, 4, 5, 0, time.UTC), created.UTC())
		require.Equal(t, time.Date(years[1], 1, 2, 3, 4, 5, 0, time.UTC), updated.UTC())
	}
	var blocked []byte
	require.NoError(t, f.target.QueryRow(ctx, `SELECT a.value->'notificationEmailBlacklist'
 FROM entity_attribute a JOIN attribute_type k ON k.id=a.attribute_type_id
 WHERE a.entity_id=platform_id() AND k.namespace='core' AND k.name='platform_settings'`).Scan(&blocked))
	require.JSONEq(t, `["user@example.test","recipient@example.test"]`, string(blocked))

	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var receipt struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &receipt))
	require.EqualValues(t, 1, receipt.Counts["platform/legacy_timestamps"].Written)
	require.EqualValues(t, 1, receipt.Counts["licensing/legacy_timestamps"].Written)
	require.EqualValues(t, 3, receipt.Counts["platform/notification_email_blacklist"].Read)
	require.EqualValues(t, 2, receipt.Counts["platform/notification_email_blacklist"].Written)
	require.Equal(t, []uuid.UUID{missingVC}, receipt.Counts["platform/vc_markers/missing_virtual_contributor"].SkippedIDs)
}

func TestImporterPreservesSecondFactorSettings(t *testing.T) {
	f := newImportFixture(t, "Security settings")
	on := f.addOrganization(t, "Enforced organization", "security-on",
		`{"security":{"secondFactorRequired":true,"secondFactorRequiredSince":"2026-11-01T10:00:00Z"}}`, `{}`).ID
	off := f.addOrganization(t, "Opted-out organization", "security-off",
		`{"security":{"secondFactorRequired":false,"secondFactorRequiredSince":null}}`, `{}`).ID
	unset := f.addOrganization(t, "Unconfigured organization", "security-unset", `{}`, `{}`).ID
	f.exec(t, `UPDATE platform SET settings=
  '{"security":{"secondFactorRequiredForPlatformRoles":true,"secondFactorRequiredForPlatformRolesSince":"2026-11-02T10:00:00Z"}}'`)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))

	var platform, orgOn, orgOff, orgUnset []byte
	require.NoError(t, f.target.QueryRow(t.Context(), `
 WITH settings AS (
  SELECT a.entity_id,a.value->'security' security FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
  WHERE t.namespace='core' AND t.name IN ('platform_settings','org_settings')
 )
 SELECT (SELECT security FROM settings WHERE entity_id=platform_id()),
        (SELECT security FROM settings WHERE entity_id=$1),
        (SELECT security FROM settings WHERE entity_id=$2),
        (SELECT security FROM settings WHERE entity_id=$3)`, on, off, unset).Scan(&platform, &orgOn, &orgOff, &orgUnset))
	require.JSONEq(t, `{"second_factor_required_for_platform_roles":true,"second_factor_required_for_platform_roles_since":"2026-11-02T10:00:00Z"}`, string(platform))
	require.JSONEq(t, `{"second_factor_required":true,"second_factor_required_since":"2026-11-01T10:00:00Z"}`, string(orgOn))
	require.Empty(t, orgOff)
	require.Empty(t, orgUnset)
	require.Equal(t, actors.Count{Read: 3, Written: 1, Skipped: 2}, f.report(t)["org_settings"])
}
