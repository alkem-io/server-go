package membership

import (
	"context"
	_ "embed"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/cmd/importer/actors"
)

//go:embed source.sql
var sourceSQL string

//go:embed forms_write.sql
var formsSQL string

//go:embed requests_write.sql
var requestsSQL string

//go:embed offers_source.sql
var offersSourceSQL string

//go:embed offers_write.sql
var offersWriteSQL string

func Import(ctx context.Context, source, target pgx.Tx, report actors.Report) error {
	if err := actors.ImportJSON(ctx, source, target, report, sourceSQL, requestsSQL+formsSQL, "import_membership_report", actors.CredentialMappings); err != nil {
		return err
	}
	var invited, archived, writtenInvited, writtenArchived int64
	if err := source.QueryRow(ctx, `SELECT count(*) FILTER (WHERE NOT "profileCreated"),
 count(*) FILTER (WHERE "profileCreated") FROM platform_invitation`).Scan(&invited, &archived); err != nil {
		return err
	}
	if err := target.QueryRow(ctx, `SELECT count(*) FILTER (WHERE state='invited'),
 count(*) FILTER (WHERE state='archived') FROM import_requests WHERE kind='platform_invitation' AND skip IS NULL`).Scan(&writtenInvited, &writtenArchived); err != nil {
		return err
	}
	report["platform_invitation/invited"] = actors.Count{Read: invited, Written: writtenInvited, Skipped: invited - writtenInvited}
	report["platform_invitation/archived"] = actors.Count{Read: archived, Written: writtenArchived, Skipped: archived - writtenArchived}
	return rolePolicies(ctx, source, report)
}

// rolePolicies (MEM07): legacy per-role-set policies are not imported by design; every role takes the seed's type-level
// declaration.
// The roles whose policy differs from the others of their name and role-set type
// are counted, with their ids, as the instance values that are not carried.
func rolePolicies(ctx context.Context, source pgx.Tx, report actors.Report) error {
	var roles int64
	var varying []uuid.UUID
	if err := source.QueryRow(ctx, `WITH r AS (SELECT r.id,s.type,r.name,(r."userPolicy"::text,r."organizationPolicy"::text,
 r."virtualContributorPolicy"::text,r."requiresEntryRole",r."requiresSameRoleInParentRoleSet") policy
 FROM admitted.role r JOIN admitted.role_set s ON s.id=r."roleSetId"),
 v AS (SELECT type,name FROM r GROUP BY type,name HAVING count(DISTINCT policy)>1)
 SELECT (SELECT count(*) FROM r),COALESCE((SELECT array_agg(r.id ORDER BY r.id) FROM r JOIN v USING(type,name)),'{}')`).Scan(&roles, &varying); err != nil {
		return err
	}
	report["MEM07"] = actors.Count{Read: roles}
	report["MEM07/not_imported_by_design"] = actors.Count{Read: int64(len(varying)), Skipped: int64(len(varying)), SkippedIDs: varying}
	return nil
}

// CourtesyOffers (MEM10) mints the courtesy offers on the imported whiteboard documents; it runs after the posts
// family has published the documents. The receipt lists each offer under the legacy whiteboard id.
func CourtesyOffers(ctx context.Context, source, target pgx.Tx, report actors.Report) error {
	var whiteboards []byte
	if err := source.QueryRow(ctx, offersSourceSQL).Scan(&whiteboards); err != nil {
		return err
	}
	if _, err := target.Exec(ctx, offersWriteSQL, pgx.QueryExecModeSimpleProtocol, string(whiteboards)); err != nil {
		return err
	}
	if err := report.ReadOutcomes(ctx, target, `SELECT 'MEM10',source_id,refusal IS NULL,refusal FROM import_courtesy_offers`); err != nil {
		return err
	}
	var listed actors.Count
	if err := target.QueryRow(ctx, `SELECT count(*),COALESCE(array_agg(source_id ORDER BY source_id),'{}') FROM import_courtesy_offers
 WHERE refusal IS NULL`).Scan(&listed.Written, &listed.AlteredIDs); err != nil {
		return err
	}
	report["import_created_offer/courtesy"] = listed
	return nil
}
