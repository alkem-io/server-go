package actors

import (
	"context"
	"io"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

// Spine contract: PlanActors publishes its admitted users, organizations and accounts in import_entity_ids
// (ids preserved, owner = the canonical tree parent) for the later families (D's file-owner selector).
func TestPlanActorsPublishesActorIDs(t *testing.T) {
	f := testkit.NewPublicImportFixture(t, "Mapped user")
	org, account, profile, lifecycle, verification := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := f.Source.Exec(t.Context(), `INSERT INTO profile(id,version,"displayName",type) VALUES($3,1,'Mapped organization','organization');
 INSERT INTO actor(id,version,type,"nameID","profileId","createdDate") VALUES($1,1,'organization','mapped-org',$3,now()),($2,1,'account','mapped-account',NULL,now());
 INSERT INTO account(id,"baselineLicensePlan") VALUES($2,'{}');
 INSERT INTO lifecycle(id,version,"machineState") VALUES($4,1,NULL);
 INSERT INTO organization_verification(id,version,"organizationID",status,"lifecycleId") VALUES($5,1,$1::uuid::text,'not-verified',$4);
 INSERT INTO organization(id,"accountID",settings,"legalEntityName",domain,website,"contactEmail","verificationId") VALUES($1,$2,'{}','','','','',$5)`,
		pgx.QueryExecModeSimpleProtocol, org, account, profile, lifecycle, verification)
	require.NoError(t, err)
	testkit.WriteImportFixtureDSN(t, filepath.Join(f.Dir, "source.dsn"), f.Source)
	testkit.WriteImportFixtureDSN(t, filepath.Join(f.Dir, "target.dsn"), f.Target)
	published := map[[2]string]uuid.UUID{}
	probe := func(ctx context.Context, _, target pgx.Tx, _ Report) error {
		rows, err := target.Query(ctx, `SELECT source_table,source_id::text,owner_id FROM import_entity_ids WHERE source_id=target_id`)
		if err != nil {
			return err
		}
		var table, id string
		var owner uuid.UUID
		_, err = pgx.ForEachRow(rows, []any{&table, &id, &owner}, func() error {
			published[[2]string{table, id}] = owner
			return nil
		})
		return err
	}
	require.NoError(t, Command(t.Context(), []string{"--source-dsn-file", filepath.Join(f.Dir, "source.dsn"), "--target-dsn-file", filepath.Join(f.Dir, "target.dsn"),
		"--out", f.Output, "--file-storage-config", filepath.Join(f.Dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.Dir, "legacy-storage.json")},
		io.Discard, f.KratosDSN, func(inputs Inputs) []Family { return []Family{inputs.PlanActors, probe, Credentials} }))
	platform := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	user := f.Users[0]
	require.Equal(t, map[[2]string]uuid.UUID{
		{"user", user.ID.String()}: platform, {"account", user.AccountID.String()}: user.ID,
		{"organization", org.String()}: platform, {"account", account.String()}: org,
	}, published)
}
