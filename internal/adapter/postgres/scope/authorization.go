package scope

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

var _ app.BoundAuthorization = (*View)(nil)

// Only codec metadata is retained on the physical connection. Decisions and
// dependencies are fetched anew on this View's transaction for every call.
// Every minted View loads these before its callback can encode raw sqlc inputs.
func (v *View) authorizationTypes(ctx context.Context) error {
	if err := v.check(ctx); err != nil {
		return err
	}
	ctx, cancel := v.held.context(ctx)
	defer cancel()
	return loadAuthorizationTypes(ctx, v.held.tx.Conn())
}

// PrepareAuthorizationPool shares codec definitions across the pool before it serves reads.
func PrepareAuthorizationPool(ctx context.Context, conn *pgx.Conn, config *pgxpool.Config) error {
	types, err := readAuthorizationTypes(ctx, conn)
	if err != nil {
		return err
	}
	for _, typ := range types {
		// EnumCodec caches decoded labels in a mutable map. TextCodec uses the same wire format.
		if _, ok := typ.Codec.(*pgtype.EnumCodec); ok {
			typ.Codec = pgtype.TextCodec{}
		}
	}
	config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		conn.TypeMap().RegisterTypes(types)
		return prepareHotStatements(ctx, conn)
	}
	return nil
}

// PrepareConnection sets up standalone connections without a shared type list.
func PrepareConnection(ctx context.Context, conn *pgx.Conn) error {
	if err := loadAuthorizationTypes(ctx, conn); err != nil {
		return err
	}
	return prepareHotStatements(ctx, conn)
}

// Register by SQL text so pgx reuses the plan in both Query and SendBatch.
func prepareHotStatements(ctx context.Context, conn *pgx.Conn) error {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	// ctx is the pool's connection constructor context: no request cancels it and it ends with the pool, and the statements
	// below share it. The server ends this transaction at its own transaction_timeout, as it ends every transaction
	// (DB_TRANSACTION_TIMEOUT, asserted at start); a rollback that fails makes pgx close the connection.
	defer func(ctx context.Context) { _ = tx.Rollback(ctx) }(ctx)
	// Planning and priming use the seeded visitor only within this transaction.
	ctx = app.WithActor(ctx, app.ActorContext{Anonymous: true})
	actor := app.VerdictActor(ctx)
	if err := SetActorContext(ctx, tx, app.ActingIdentity{Requester: actor, Effective: actor}); err != nil {
		return err
	}
	binds, planned := make([]pgproto3.Bind, 0, len(hotStatements)), make([]string, 0, len(hotStatements))
	for _, sql := range hotStatements {
		description, err := conn.Prepare(ctx, sql, sql)
		if err != nil {
			return fmt.Errorf("prepare %s: %w", StatementName(sql), err)
		}
		if sql == sqlc.ReadActorSettingFacts {
			continue // The bounded read below plans and runs this statement.
		}
		bind := pgproto3.Bind{PreparedStatement: description.Name, Parameters: make([][]byte, len(description.ParamOIDs))}
		for i, oid := range description.ParamOIDs { // NULL, or an empty array, also valid for the required post-read batch domain
			if typ, ok := conn.TypeMap().TypeForOID(oid); ok {
				if _, array := typ.Codec.(*pgtype.ArrayCodec); array {
					bind.Parameters[i] = []byte("{}")
				}
			}
		}
		binds, planned = append(binds, bind), append(planned, sql)
	}
	// Each Bind builds and keeps its statement's generic plan, all in one round trip: no statement runs and, unlike
	// EXPLAIN EXECUTE, no plan text comes back (#57).
	for i := range binds {
		conn.PgConn().Frontend().SendBind(&binds[i])
	}
	conn.PgConn().Frontend().SendSync(&pgproto3.Sync{})
	if err := conn.PgConn().Frontend().Flush(); err != nil {
		return fmt.Errorf("plan hot statements: %w", err)
	}
	if err := receiveBinds(ctx, conn.PgConn(), planned); err != nil {
		return err
	}
	// Prime enum-to-text conversions even for labels the visitor won't receive.
	// Start ICU for the contributor name order: otherwise each backend's first post-face request pays ~24 ms for it.
	if _, err := tx.Exec(ctx, `SELECT enum_range(NULL::public.authz_privilege)::text[],
 enum_range(NULL::public.authz_relation)::text[],'a'<'b' COLLATE public.alkemio_name_primary`); err != nil {
		return fmt.Errorf("prime authorization labels and name collation: %w", err)
	}
	// Plan the nested authorization SQL and initialize the native rule program
	// once per connection. No account or actor settings projection is requested.
	if _, err := sqlc.New(tx).ReadActorSettingFacts(ctx, sqlc.ReadActorSettingFactsParams{PlatformActor: &actor}); err != nil {
		return fmt.Errorf("prime viewer platform access: %w", err)
	}
	return tx.Commit(ctx)
}

// receiveBinds reads the answers to the hot statements' Binds up to their Sync; the server skips the Binds after an error.
func receiveBinds(ctx context.Context, conn *pgconn.PgConn, planned []string) error {
	var failure error
	for bound := 0; ; {
		message, err := conn.ReceiveMessage(ctx)
		if err != nil {
			return fmt.Errorf("plan hot statements: %w", err)
		}
		switch message := message.(type) {
		case *pgproto3.BindComplete:
			bound++
		case *pgproto3.ErrorResponse:
			name := "hot statements" // after the last Bind, the server's own error, such as a shutdown
			if bound < len(planned) {
				name = StatementName(planned[bound])
			}
			failure = fmt.Errorf("plan %s: %w", name, pgconn.ErrorResponseToPgError(message))
		case *pgproto3.ReadyForQuery:
			return failure
		}
	}
}

// Generic planning for these reads showed up in first-use timings.
var hotStatements = []string{
	sqlc.ReadRouteResolution,
	sqlc.ReadKeyedFaces,
	sqlc.ReadCardFaces,
	sqlc.ReadPostFace,
	sqlc.ReadDocumentFaces,
	sqlc.ReadForumPage,
	sqlc.ReadSpaceNavigation,
	sqlc.ReadSpaceEventWindow,
	sqlc.ReadManualPostFeed,
	sqlc.ReadPlainPostFace,
	sqlc.ReadViewerFace,
	sqlc.ReadSubtreePage,
	sqlc.ReadLastVisibleActivity,
	sqlc.ReadActorAccounts,
	sqlc.ReadActorSettingFacts,
	sqlc.ReadActorAdmission,
	sqlc.NotificationInbox,
	sqlc.MembershipRequestRows,
	sqlc.MembershipTransitions,
	sqlc.MembershipJoiningSpaces,
	sqlc.ViewerOpenRequests,
	evaluateAuthorization,
	sqlc.GraphSpacePlans,
	sqlc.GraphSpaceBodies,
	sqlc.ReadSpaceStages,
	sqlc.ReadUploadAuthorization,
	sqlc.MembershipInviteDirectory,
}

var authorizationTypeNames = []string{
	"public._authz_demand", "public._authz_proof",
	"public._authz_relation", "public._authz_credential_role", "public._authz_decision",
	"public._authz_membership_invite_candidate", "public._authz_membership_invite_gate",
	"public._authz_membership_invite_answer",
	"public._authz_membership_role_change", "public._authz_membership_role_placement",
	"public.post_read_batch",
	"public._authz_read_path", "public._authz_entity_type",
	"public.authz_copy_plan",
}

// loadAuthorizationTypes serves a standalone connection without the production pool's types.
func loadAuthorizationTypes(ctx context.Context, conn *pgx.Conn) error {
	for _, name := range authorizationTypeNames {
		if _, ok := conn.TypeMap().TypeForName(name); !ok {
			_, err := readAuthorizationTypes(ctx, conn)
			return err
		}
	}
	return nil
}

func readAuthorizationTypes(ctx context.Context, conn *pgx.Conn) ([]*pgtype.Type, error) {
	types, err := conn.LoadTypes(ctx, authorizationTypeNames)
	if err != nil {
		return nil, fmt.Errorf("load bound authorization types: %w", err)
	}
	for _, name := range authorizationTypeNames { // LoadTypes skips a name the database does not declare
		if _, ok := conn.TypeMap().TypeForName(name); !ok {
			return nil, fmt.Errorf("load bound authorization types: %s is not declared", name)
		}
	}
	return types, nil
}

const evaluateAuthorization = `SELECT target,privilege,allowed,proofs
FROM public.authz_evaluate($1::public.authz_demand[],$2::boolean)`

func (v *View) EvaluateAuthorization(ctx context.Context, demands []app.AuthorizationDemand, proofs bool) ([]app.AuthorizationDecision, error) {
	rows, err := v.Query(ctx, evaluateAuthorization, demands, proofs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	decisions := make([]app.AuthorizationDecision, 0, len(demands))
	for rows.Next() {
		var decision app.AuthorizationDecision
		if err := rows.Scan(&decision.Target, &decision.Privilege, &decision.Allowed, &decision.Proofs); err != nil {
			return nil, err
		}
		decisions = append(decisions, decision)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return decisions, nil
}
