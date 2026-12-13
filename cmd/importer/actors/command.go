package actors

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alkem-io/server-go/cmd/importer/classify"
	"github.com/alkem-io/server-go/cmd/importer/files"
	"github.com/alkem-io/server-go/cmd/importer/idmap"
	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/cmd/importer/virtualcontributors"
	"github.com/alkem-io/server-go/migrations"
)

type Count = receipt.Count
type Report = receipt.Report

func ImportJSON(ctx context.Context, source, target pgx.Tx, report Report, sourceSQL, writeSQL, reportCursor string, sourceArgs ...any) error {
	return receipt.ImportJSON(ctx, source, target, report, sourceSQL, writeSQL, reportCursor, sourceArgs...)
}

//go:embed space_source_preparation.sql
var spaceSourcePreparation string

type Inputs struct {
	FileStorage     string
	LegacyStorage   string
	PreparedStorage *files.PreparedStorage
	Synapse         pgx.Tx
	PersonaKey      virtualcontributors.LegacyKey
	kratos          *kratosImport
}

//nolint:gocyclo // one linear operator command: flags, inputs, empty-target refusal, source preparation, migration
func Command(ctx context.Context, args []string, out io.Writer, kratosURL string, registry func(Inputs) []Family) (err error) {
	started := time.Now()
	flags := flag.NewFlagSet("import", flag.ContinueOnError)
	targetFile := flags.String("target-dsn-file", "", "empty target database DSN file")
	sourceFile := flags.String("source-dsn-file", "", "fresh disposable f155 restore DSN file")
	output := flags.String("out", "", "private counts, skipped/altered IDs and whole run time")
	fileStorage := flags.String("file-storage-config", "", "native file storage targets JSON: all configured targets carry every published blob")
	legacyStorage := flags.String("legacy-storage-file", "", "legacy storage JSON: the legacy volume, the legacy replicas (empty for none) and their ledger DSN file")
	preparedStorage := flags.String("pre-migrated-storage-config", "", "operator config for sealed native storage and the read-only mapping database")
	synapseFile := flags.String("synapse-dsn-file", "", "read-only same-capture Synapse database DSN file")
	kratosDatabase := flags.String("kratos-database", "", "required DSN of the migrated Kratos database this environment will serve (or KRATOS_DATABASE_URL)")
	// Apply the configured value without including credentials in flag usage.
	*kratosDatabase = kratosURL
	legacyKeyFile := flags.String("legacy-encryption-key-file", "", "private 0600 file containing the raw 32-byte legacy encryption key")
	census := flags.Bool("census", false, "exclude classified source refusals and their dependents for a trial run")
	preparer := flags.String("document-preparer", "/opt/wb-rehome/rehome.cjs", "offline whiteboard and memo preparer, run with node when the source has no preparation table")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*kratosDatabase) == "" {
		return fmt.Errorf("import: -kratos-database or KRATOS_DATABASE_URL is required")
	}
	for name, value := range map[string]string{"source-dsn-file": *sourceFile, "target-dsn-file": *targetFile, "out": *output, "file-storage-config": *fileStorage} {
		if value == "" {
			return fmt.Errorf("import: -%s is required", name)
		}
	}
	if *preparedStorage == "" && *legacyStorage == "" {
		return fmt.Errorf("import: -legacy-storage-file is required without -pre-migrated-storage-config")
	}
	if *preparedStorage != "" && *legacyStorage != "" {
		return fmt.Errorf("import: choose one of -legacy-storage-file and -pre-migrated-storage-config")
	}
	inputs := Inputs{FileStorage: *fileStorage, LegacyStorage: *legacyStorage}
	if *preparedStorage != "" {
		inputs.PreparedStorage, err = files.ReadPreparedStorage(*preparedStorage, *fileStorage)
		if err != nil {
			return err
		}
	}
	key, err := readPersonaKey(*legacyKeyFile)
	if err != nil {
		return err
	}
	defer clear(key)
	source, err := importConnection(ctx, *sourceFile)
	if err != nil {
		return err
	}
	defer source.Close()
	inputs.PersonaKey = key
	if *synapseFile != "" {
		synapse, err := importConnection(ctx, *synapseFile)
		if err != nil {
			return fmt.Errorf("open Synapse capture: %w", err)
		}
		defer synapse.Close()
		inputs.Synapse, err = synapse.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			return fmt.Errorf("read Synapse capture: %w", err)
		}
		defer func() { _ = inputs.Synapse.Rollback(context.WithoutCancel(ctx)) }()
	}
	target, err := importConnection(ctx, *targetFile)
	if err != nil {
		return err
	}
	defer target.Close()
	var populated bool
	if err := target.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_tables WHERE schemaname NOT IN ('pg_catalog','information_schema'))`).Scan(&populated); err != nil {
		return err
	}
	if populated {
		return fmt.Errorf("import requires an empty target database")
	}
	if err := files.PrepareDocuments(ctx, source, *sourceFile, *legacyStorage, *preparedStorage, inputs.PreparedStorage, *preparer, out); err != nil {
		return err
	}
	preparation, err := source.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = preparation.Rollback(context.WithoutCancel(ctx)) }()
	report := Report{}
	_, err = preparation.Exec(ctx, spaceSourcePreparation)
	if err == nil {
		err = preparation.QueryRow(ctx, `FETCH ALL FROM import_preparation`).Scan(&report)
	}
	if err != nil {
		return err
	}
	rules, err := classify.Declared()
	if err != nil {
		return err
	}
	classification, err := classify.Run(ctx, preparation, rules, *census)
	if err != nil {
		return err
	}
	if err := key.Preflight(ctx, preparation); err != nil {
		return err
	}
	initialization, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := migrations.Up(initialization, target); err != nil {
		return err
	}
	if err = preparation.Commit(ctx); err != nil {
		return err
	}
	if !*census {
		kratos, err := pgx.Connect(ctx, *kratosDatabase)
		if err != nil {
			return fmt.Errorf("open Kratos database: %w", err)
		}
		defer func() { _ = kratos.Close(context.WithoutCancel(ctx)) }()
		tx, err := kratos.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin Kratos cleanup: %w", err)
		}
		inputs.kratos = &kratosImport{Tx: tx}
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	}
	return executeImport(ctx, source, target, inputs.kratos, report, classification, *output, started, registry(inputs), out, *census)
}

//nolint:gocyclo // one linear import transaction: families, constraints, migration map, receipt
func executeImport(ctx context.Context, source, target *pgxpool.Pool, kratos *kratosImport, report Report, classification classify.Result, output string, started time.Time, families []Family, out io.Writer, census bool) error {
	for table, rows := range classification.Tables {
		count := Count{Read: rows.Total, Skipped: int64(rows.Orphaned.Len() + rows.Refused.Len()),
			SkippedIDs: append(rows.Orphaned.UUIDs, rows.Refused.UUIDs...),
			Refusals:   make(map[string]receipt.Refusal, len(rows.Exclusions))}
		for reason, ids := range rows.Exclusions {
			count.Refusals[reason] = receipt.Refusal{Count: int64(ids.Len()), IDs: ids.UUIDs, IntegerKeys: ids.Ints, Keys: ids.Keys}
		}
		report["source_census/"+table] = count
	}
	read, err := source.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer func() { _ = read.Rollback(context.WithoutCancel(ctx)) }()
	write, err := target.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = write.Rollback(context.WithoutCancel(ctx)) }()
	if _, err = write.Exec(ctx, idmap.PrepareSQL+`
 -- Flush the import WAL locally before VACUUM checks tuple visibility.
 SET LOCAL synchronous_commit = 'local';
 CREATE TEMP TABLE import_comments_history(room_id uuid NOT NULL,post_id uuid NOT NULL,has_history boolean NOT NULL,
 PRIMARY KEY(room_id,post_id)) ON COMMIT DROP; -- filled by the posts family from the same-capture Synapse`); err != nil {
		return fmt.Errorf("prepare import tables: %w", err)
	}
	triggersSQL := `DO $body$ DECLARE item record; BEGIN
 FOR item IN SELECT n.nspname,c.relname,t.tgname FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid
 JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND NOT t.tgisinternal AND t.tgconstraint=0
 AND t.tgname<>'credential_00_fill_types' -- imported credentials take their types from it
 AND c.relname IN ('entity','entity_marker','profile','storage_bucket','user','identity_binding','account','parked_actor','credential','plan_assignment','entity_attribute','organization','space','storage_target','blob','blob_replica','file','license_plan','plan_entitlement','audit_entry','post','choice_set','choice','room','message','document','attestation','link')
 LOOP EXECUTE format('ALTER TABLE %%I.%%I %s TRIGGER %%I',item.nspname,item.relname,item.tgname); END LOOP; END $body$`
	if _, err = write.Exec(ctx, fmt.Sprintf(triggersSQL, "DISABLE")); err != nil {
		return err
	}
	for _, family := range families {
		if err = family(ctx, read, write, report); err != nil {
			return err
		}
	}
	// Deferred guards plan against the loaded relations before autovacuum can see them.
	if _, err = write.Exec(ctx, `ANALYZE`); err != nil {
		return fmt.Errorf("analyze imported tables before validation: %w", err)
	}
	if _, err = write.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
		return err
	}
	// The role check of the disabled holders trigger, once over the whole load.
	var credentials, refused int64
	if err = write.QueryRow(ctx, `WITH keys AS MATERIALIZED (
 SELECT ROW(c.resource_id,c.role,ROW('exact',c.actor_type)::public.authz_actor_selector)::public.authz_credential_role_key AS key,
  count(*) AS credentials FROM public.credential c GROUP BY 1
), admitted AS (
 SELECT k.demand FROM public.authz_credential_role_selection(ARRAY(SELECT key FROM keys),false,false) k WHERE k.admits
)
SELECT COALESCE(sum(k.credentials),0)::bigint,
 COALESCE(sum(k.credentials) FILTER (WHERE a.demand IS NULL),0)::bigint
FROM keys k LEFT JOIN admitted a ON a.demand=k.key`).Scan(&credentials, &refused); err != nil {
		return err
	}
	report["credential_role_admission"] = Count{Read: credentials, Skipped: refused}
	if refused > 0 {
		return fmt.Errorf("%d imported credentials carry a role no declaration admits (AKR01)", refused)
	}
	if _, err = write.Exec(ctx, fmt.Sprintf(triggersSQL, "ENABLE")); err != nil {
		return err
	}
	if err = read.Commit(ctx); err != nil {
		return err
	}
	mapping, err := source.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = mapping.Rollback(context.WithoutCancel(ctx)) }()
	if err = idmap.Save(ctx, write, mapping); err != nil {
		return fmt.Errorf("save migration ID map: %w", err)
	}
	// Commit the migration map first so a map commit failure leaves the target uncommitted.
	if err = mapping.Commit(ctx); err != nil {
		return fmt.Errorf("commit migration ID map: %w", err)
	}
	if kratos != nil {
		if err := kratos.deleteOrphans(ctx, report); err != nil {
			return fmt.Errorf("delete unmatched Kratos identities: %w", err)
		}
	}
	if err = write.Commit(ctx); err != nil {
		return err
	}
	if kratos != nil {
		if err := kratos.Commit(ctx); err != nil {
			return fmt.Errorf("commit Kratos cleanup: %w", err)
		}
	}
	// The import is committed: a failed receipt or summary write still lets the activity vacuum run.
	written := receipt.Write(output, out, report, time.Since(started), classification.Census, census)
	// Mark the imported partitions all-visible for index-only activity reads.
	if _, err = target.Exec(ctx, `VACUUM (ANALYZE) public.activity`); err != nil {
		return errors.Join(written, fmt.Errorf("vacuum activity after the import committed: %w", err))
	}
	if written != nil {
		return written
	}
	if census {
		_, err = fmt.Fprintln(out, "census complete; not an import result")
		return err
	}
	_, err = fmt.Fprintln(out, "import complete")
	return err
}

func importConnection(ctx context.Context, path string) (*pgxpool.Pool, error) {
	dsn, err := os.ReadFile(path) //nolint:gosec // offline operator supplies the DSN file
	if err != nil {
		return nil, err
	}
	return pgxpool.New(ctx, strings.TrimSpace(string(dsn)))
}
