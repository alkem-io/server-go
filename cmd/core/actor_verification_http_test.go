package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestOrganizationVerificationThroughPublicGraphQL(t *testing.T) {
	t.Parallel()
	tracer := &verificationQueryHook{}
	f := newDocumentFixture(t, tracer)
	ctx := t.Context()
	bound := app.WithActor(ctx, app.ActorContext{Requester: f.coreActor, Effective: f.coreActor})
	creation := app.Creation{Repo: f.store}
	organization, account, err := creation.CreateOrganization(bound, entity.PlatformID, f.coreActor, nil, app.CreationProfile{Name: "Verification fixture"})
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,$2,'admin'),($3,platform_id(),'support')`, f.member, account, f.admin)
	require.NoError(t, err)

	const mutation = `mutation($id:UUID!,$event:String!){setOrganizationVerification(id:$id,event:$event){id verification}}`
	apply := func(actor, target uuid.UUID, event, expected string) []string {
		t.Helper()
		var result struct {
			SetOrganizationVerification struct {
				ID           uuid.UUID
				Verification string
			}
		}
		codes := f.call(t, actor, mutation, map[string]any{"id": target, "event": event}, &result)
		if expected != "" {
			require.Empty(t, codes)
			require.Equal(t, target, result.SetOrganizationVerification.ID)
			require.Equal(t, expected, result.SetOrganizationVerification.Verification)
		}
		return codes
	}
	assertStorage := func(state string, requested, verified bool) {
		t.Helper()
		var stored string
		var request, confirmation *time.Time
		var verifier *uuid.UUID
		var updated time.Time
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT o.verification_state,o.verification_requested_at,o.verified_at,o.verified_by,e.updated_at
 FROM organization o JOIN entity e USING(id) WHERE o.id=$1`, organization).Scan(&stored, &request, &confirmation, &verifier, &updated))
		require.Equal(t, state, stored)
		require.Equal(t, requested, request != nil)
		require.Equal(t, verified, confirmation != nil)
		if verified {
			require.Equal(t, &f.admin, verifier)
			require.Equal(t, updated, *confirmation)
		} else {
			require.Nil(t, verifier)
		}
	}

	require.Equal(t, []string{"FORBIDDEN"}, apply(f.outsider, organization, "verification_request", ""))
	require.Equal(t, []string{"FORBIDDEN"}, apply(entity.AnonymousActorID, organization, "verification_request", ""))
	require.Equal(t, []string{"NOT_FOUND"}, apply(f.admin, f.space, "verification_request", ""))
	require.Equal(t, []string{"VALIDATION"}, apply(f.admin, organization, "manually_verify", ""))
	assertStorage("not_verified", false, false)
	t.Run("a later request cannot overwrite the winning request", func(t *testing.T) {
		tracer.start = func(ctx context.Context, sql string) context.Context {
			if strings.HasPrefix(sql, "-- name: ApplyOrganizationVerification ") {
				_, err := f.pool.Exec(ctx, `UPDATE organization SET verification_state='verification_pending',
 verification_requested_at=now() WHERE id=$1`, organization)
				require.NoError(t, err)
			}
			return ctx
		}
		require.Equal(t, []string{"CONFLICT"}, apply(f.member, organization, "verification_request", ""))
		tracer.start = nil
		assertStorage("verification_pending", true, false)
		apply(f.admin, organization, "manually_verify", "VERIFIED")
		apply(f.admin, organization, "reset", "NOT_VERIFIED")
	})
	t.Run("an unavailable verdict leaves verification untouched", func(t *testing.T) {
		tracer.start = func(ctx context.Context, sql string) context.Context {
			if strings.HasPrefix(sql, "-- name: DecideAccess ") {
				failed, cancel := context.WithCancel(ctx)
				cancel()
				return failed
			}
			return ctx
		}
		require.Equal(t, []string{"INTERNAL"}, apply(f.member, organization, "verification_request", ""))
		tracer.start = nil
		assertStorage("not_verified", false, false)
	})

	apply(f.member, organization, "verification_request", "PENDING")
	assertStorage("verification_pending", true, false)
	require.Equal(t, []string{"FORBIDDEN"}, apply(f.member, organization, "manually_verify", ""))
	apply(f.admin, organization, "manually_verify", "VERIFIED")
	assertStorage("manually_verified", true, true)
	var verifiedList struct {
		Actors struct {
			TotalCount int
			Edges      []struct{ Node struct{ ID uuid.UUID } }
		}
	}
	const listed = `{actors(filter:{admin:true,types:["organization"],verification:VERIFIED}){totalCount edges{node{id}}}}`
	require.Empty(t, f.call(t, f.admin, listed, nil, &verifiedList))
	require.Equal(t, 1, verifiedList.Actors.TotalCount)
	require.Equal(t, organization, verifiedList.Actors.Edges[0].Node.ID)
	apply(f.admin, organization, "reset", "NOT_VERIFIED")
	assertStorage("not_verified", false, false)

	apply(f.member, organization, "verification_request", "PENDING")
	apply(f.member, organization, "reject", "REJECTED")
	assertStorage("rejected", true, false)
	require.Equal(t, []string{"FORBIDDEN"}, apply(f.member, organization, "reopen", ""))
	apply(f.admin, organization, "reopen", "NOT_VERIFIED")
	assertStorage("not_verified", false, false)
	apply(f.member, organization, "verification_request", "PENDING")
	apply(f.member, organization, "reject", "REJECTED")
	apply(f.admin, organization, "archive", "ARCHIVED")
	assertStorage("archived", true, false)
	require.Equal(t, []string{"VALIDATION"}, apply(f.admin, organization, "reopen", ""))
	f.services.OrganizationVerification = nil
	require.Equal(t, []string{"UNAVAILABLE"}, apply(f.admin, organization, "reopen", ""))
}

type verificationQueryHook struct {
	postgres.SQLTracer
	start func(context.Context, string) context.Context
}

func (t *verificationQueryHook) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = t.SQLTracer.TraceQueryStart(ctx, conn, data)
	if t.start != nil {
		return t.start(ctx, data.SQL)
	}
	return ctx
}
