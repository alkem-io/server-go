package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

type accessChange struct {
	scope string
	id    uuid.UUID
}

const (
	accessActor   = "actor"
	accessSubtree = "subtree"
)

type accessUser struct {
	UserID    uuid.UUID `json:"user_id"`
	AccountID uuid.UUID `json:"account_id"`
}

type accessFixture struct {
	*testing.T
	pool   *pgxpool.Pool
	store  *postgres.Store
	commit *accessCommitWitness
	actor  uuid.UUID
	owner  accessUser
	member uuid.UUID
	root   uuid.UUID
}

func (f accessFixture) ctx() context.Context {
	actor := cmp.Or(f.actor, f.owner.UserID)
	return app.WithActor(f.Context(), app.ActorContext{Requester: actor, Effective: actor})
}

func (f accessFixture) id(query string, args ...any) uuid.UUID {
	f.Helper()
	var id uuid.UUID
	require.NoError(f.T, f.pool.QueryRow(f.ctx(), query, args...).Scan(&id))
	return id
}

func (f accessFixture) user(label string) accessUser {
	f.Helper()
	var raw []byte
	require.NoError(f.T, f.pool.QueryRow(f.ctx(), `SELECT create_user_graph(NULL,$1,'Access','Tester',$2)`,
		label+"@example.test", label).Scan(&raw))
	var actor accessUser
	require.NoError(f.T, json.Unmarshal(raw, &actor))
	return actor
}

func (f accessFixture) messageActor(actor uuid.UUID) context.Context {
	ctx := app.WithActor(f.ctx(), app.ActorContext{Requester: actor, Effective: actor})
	return app.WithMessageIdentity(ctx, app.MessageIdentity{DeviceID: uuid.NewString(),
		Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession})
}

func (f accessFixture) space(parent uuid.UUID) uuid.UUID {
	f.Helper()
	var account *uuid.UUID
	if parent == entity.PlatformID {
		account = &f.owner.AccountID
	}
	return f.id(`SELECT create_space_graph($1,$4,'Access space',
 '{"allow_guests":true,"allow_subspaces":true,"inherit_membership":true,"parent_rights_policy":"inherit","visibility":"active"}',$2,$3,p_creator_roles=>false)`,
		parent, account, f.owner.UserID, "access-"+uuid.NewString())
}

func (f accessFixture) post(parent uuid.UUID, kind string) uuid.UUID {
	f.Helper()
	return f.id(`INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Access post',p_created_by=>$2),$3::authz_entity_kind) RETURNING id`,
		parent, f.owner.UserID, kind)
}

func (f accessFixture) document(draft bool) uuid.UUID {
	f.Helper()
	return f.documentIn(f.root, draft)
}

func (f accessFixture) documentIn(parent uuid.UUID, draft bool) uuid.UUID {
	f.Helper()
	return f.id(`INSERT INTO document(id,doc_type,role,draft_expires_at)
 VALUES(create_entity_with_profile('document',$1,NULL,'Access document',p_created_by=>$2,p_doc_type=>'excalidraw'),
 'excalidraw','standalone',CASE WHEN $3::boolean THEN now()+interval '1 hour' END) RETURNING id`, parent, f.owner.UserID, draft)
}

func (f accessFixture) grant(actor, resource uuid.UUID, role string, offer *uuid.UUID, expiry *time.Time) uuid.UUID {
	f.Helper()
	return f.id(`INSERT INTO credential(actor_id,resource_id,role,granted_via,expires_at)
 VALUES($1,$2,$3::authz_credential_role,$4,$5) RETURNING id`, actor, resource, role, offer, expiry)
}

func (f accessFixture) offer(target uuid.UUID, role credential.Role, deadline *time.Time) uuid.UUID {
	f.Helper()
	id := uuid.New()
	require.NoError(f.T, f.store.WithOffer(f.ctx(), func(ctx context.Context, tx app.OfferTransaction) error {
		return tx.InsertOffer(ctx, app.Offer{ID: id, Target: target, Issuer: f.owner.UserID, Role: role,
			ExpiresAt: deadline, CreatedAt: time.Now(), TokenHash: sha256.Sum256(id[:])})
	}))
	return id
}

func (f accessFixture) virtualContributor(account uuid.UUID) uuid.UUID {
	f.Helper()
	id := uuid.New()
	_, err := f.pool.Exec(f.ctx(), `SELECT create_agent_graph($1,NULL,'Access contributor','expert','{}','space',$2,
 p_created_by=>$3,p_id=>$4,p_knowledge_base_id=>$5,p_persona_id=>$6)`, account, f.root, f.owner.UserID, id, uuid.New(), uuid.New())
	require.NoError(f.T, err)
	return id
}

func (f accessFixture) invitation(space, addressee uuid.UUID) uuid.UUID {
	f.Helper()
	id := uuid.New()
	_, err := f.pool.Exec(f.ctx(), `SELECT create_membership_request($1,$2,'membership_invitation',$3,NULL,
 ARRAY['member']::authz_credential_role[],'m',NULL,NULL,$4,now(),NULL,false)`, id, space, addressee, f.owner.UserID)
	require.NoError(f.T, err)
	return id
}

func (f accessFixture) after() int64 {
	f.Helper()
	var last int64
	require.NoError(f.T, f.pool.QueryRow(f.ctx(), `SELECT COALESCE(max(id),0) FROM outbox`).Scan(&last))
	return last
}

func (f accessFixture) facts(after int64, want ...accessChange) {
	f.Helper()
	rows, err := f.pool.Query(f.ctx(), `SELECT payload->>'scope',aggregate_id FROM outbox WHERE kind='access.changed.v1' AND id>$1`, after)
	require.NoError(f.T, err)
	defer rows.Close()
	var got []accessChange
	for rows.Next() {
		var event accessChange
		require.NoError(f.T, rows.Scan(&event.scope, &event.id))
		got = append(got, event)
	}
	require.NoError(f.T, rows.Err())
	require.ElementsMatch(f.T, want, got)
}

type accessCommitWitness struct {
	refuse, enqueued bool
}

func (w *accessCommitWitness) TraceQueryStart(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryStartData) context.Context {
	if !w.refuse {
		return ctx
	}
	if strings.HasPrefix(query.SQL, "-- name: InsertOutbox ") {
		kinds, _ := query.Args[0].([]string)
		w.enqueued = w.enqueued || slices.Contains(kinds, "access.changed.v1")
	}
	if w.enqueued && query.SQL == "commit" {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		return cancelled
	}
	return ctx
}

func (*accessCommitWitness) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (f accessFixture) write(want []accessChange, run func(*postgres.Store) error) {
	f.Helper()
	before := f.after()
	*f.commit = accessCommitWitness{refuse: true}
	err := run(f.store)
	require.ErrorIs(f.T, err, context.Canceled)
	require.True(f.T, f.commit.enqueued)
	f.facts(before)
	*f.commit = accessCommitWitness{}
	require.NoError(f.T, run(f.store))
	f.facts(before, want...)
}

func (f accessFixture) tx(want accessChange, run func(context.Context, app.Transaction) error) {
	f.Helper()
	f.write([]accessChange{want}, func(s *postgres.Store) error { return s.WithTx(f.ctx(), run) })
}

// Parking a user names the user's own scope, not the platform, so the recheck it asks for must be enough: a document
// the user could read under a membership is answered 'none' for the user's session as soon as the user is parked.
func TestParkedUsersLiveSessionIsEndedByTheActorScope(t *testing.T) {
	t.Parallel()
	f := accessFixture{T: t, pool: testkit.RegistryDatabase(t)}
	source := pgscope.New(f.pool)
	f.store = postgres.NewStore(source, config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(f.ctx(), source, kind.GeneratedMirror())
	require.NoError(t, err)
	f.store.SetRegistry(registry)
	f.owner = f.user("parked-session-owner")
	f.root = f.space(entity.PlatformID)
	f.grant(f.owner.UserID, f.root, "admin", nil, nil)
	parked := f.user("parked-session")
	f.grant(parked.UserID, f.root, "member", nil, nil)
	document := f.document(false)
	session := domain.LiveAccessPair{Document: document, Actor: parked.UserID}
	ask := func() domain.LiveAccessLevel {
		verdicts, err := f.store.LiveAccess(f.ctx(), domain.LiveAccessRequest{
			Scope: domain.AccessScope{Kind: accessActor, ID: parked.UserID}, Pairs: []domain.LiveAccessPair{session}})
		require.NoError(f.T, err)
		require.Len(f.T, verdicts, 1)
		return verdicts[0].Level
	}
	require.NotEqual(t, domain.AccessNone, ask(), "the member holds a session")
	require.NoError(t, f.store.WithActorLifecycle(f.ctx(), func(ctx context.Context, tx app.ActorLifecycleTx) error {
		state, err := tx.LifecycleState(ctx, parked.UserID, app.ParkKept)
		if err != nil {
			return err
		}
		_, err = tx.ParkActor(ctx, parked.UserID, state, app.ParkKept, f.owner.UserID, nil)
		return err
	}))
	require.Equal(t, domain.AccessNone, ask(), "the parked user's session is ended")
}

// The admins of an account hold READ on the space its organization or virtual contributor is invited to for as long as
// the invitation is open, which matters where nothing else lets them in: a subspace of a restricted space. However the
// invitation ends, the access change it records must be enough: their live session on the subspace is answered 'none' on
// the recheck it asks for.
func TestInvitedAccountAdminSessionEndsWithTheInvitation(t *testing.T) {
	t.Parallel()
	ends := map[string]func(f accessFixture, admin accessUser, contributor, invitation uuid.UUID) error{
		"cancelling the invitation": func(f accessFixture, _ accessUser, _, invitation uuid.UUID) error {
			_, err := (&app.MembershipService{Repo: f.store}).Respond(f.ctx(), invitation, "CANCEL")
			return err
		},
		"declining the invitation": func(f accessFixture, admin accessUser, _, invitation uuid.UUID) error {
			ctx := app.WithActor(f.Context(), app.ActorContext{Requester: admin.UserID, Effective: admin.UserID})
			_, err := (&app.MembershipService{Repo: f.store}).Respond(ctx, invitation, "REJECT")
			return err
		},
		"parking the contributor": func(f accessFixture, _ accessUser, contributor, _ uuid.UUID) error {
			return f.store.WithCreation(f.ctx(), func(ctx context.Context, tx app.CreationTx) error {
				return tx.ParkVirtualContributors(ctx, []uuid.UUID{contributor}, nil)
			})
		},
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := accessFixture{T: t, pool: testkit.RegistryDatabase(t)}
			source := pgscope.New(f.pool)
			f.store = postgres.NewStore(source, config.DefaultCorePolicy())
			registry, err := postgres.LoadRegistryDeclarations(f.ctx(), source, kind.GeneratedMirror())
			require.NoError(t, err)
			f.store.SetRegistry(registry)
			f.owner = f.user("invitation-owner")
			f.root = f.space(entity.PlatformID)
			f.grant(f.owner.UserID, f.root, "admin", nil, nil)
			require.NoError(t, f.store.WithTx(f.ctx(), func(ctx context.Context, tx app.Transaction) error {
				return tx.SpaceWrites().SetAudience(ctx, f.root, "RESTRICTED")
			}))
			invited := f.space(f.root)
			admin := f.user("invited-account-admin")
			_, err = f.pool.Exec(f.ctx(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin') ON CONFLICT DO NOTHING`,
				admin.UserID, admin.AccountID)
			require.NoError(t, err)
			session := domain.LiveAccessPair{Document: f.documentIn(invited, false), Actor: admin.UserID}
			ask := func() domain.LiveAccessLevel {
				verdicts, err := f.store.LiveAccess(f.ctx(), domain.LiveAccessRequest{
					Scope: domain.AccessScope{Kind: accessSubtree, ID: invited}, Pairs: []domain.LiveAccessPair{session}})
				require.NoError(f.T, err)
				require.Len(f.T, verdicts, 1)
				return verdicts[0].Level
			}
			require.Equal(t, domain.AccessNone, ask(), "the admin reads nothing of the subspace before the invitation")
			contributor := f.virtualContributor(admin.AccountID)
			invitation := f.invitation(invited, contributor)
			require.NotEqual(t, domain.AccessNone, ask(), "the invited account's admin reads the subspace")
			before := f.after()
			require.NoError(t, end(f, admin, contributor, invitation))
			var recorded bool
			require.NoError(t, f.pool.QueryRow(f.ctx(), `SELECT EXISTS(SELECT FROM outbox WHERE kind='access.changed.v1' AND id>$1
 AND aggregate_id=$2 AND payload->>'scope'='subtree')`, before, invited).Scan(&recorded))
			require.True(t, recorded, "the change names the invited space")
			require.Equal(t, domain.AccessNone, ask(), "the admin's session is ended")
		})
	}
}

func TestAccessChangeProducerCoverage(t *testing.T) {
	t.Parallel()
	f := accessFixture{T: t, pool: testkit.RegistryDatabase(t)}
	f.commit = &accessCommitWitness{}
	cfg := f.pool.Config()
	cfg.ConnConfig.Tracer = f.commit
	serving, err := pgxpool.NewWithConfig(f.ctx(), cfg)
	require.NoError(t, err)
	t.Cleanup(serving.Close)
	source := pgscope.New(serving)
	f.store = postgres.NewStore(source, config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(f.ctx(), source, kind.GeneratedMirror())
	require.NoError(t, err)
	f.store.SetRegistry(registry)
	f.owner = f.user("access-owner")
	f.member = f.user("access-member").UserID
	f.root = f.space(entity.PlatformID)
	f.grant(f.owner.UserID, f.root, "admin", nil, nil)
	covered := map[string]int{}
	run := func(label string, sites string, exercise func(accessFixture)) {
		t.Helper()
		if t.Run(label, func(t *testing.T) {
			fixture := f
			fixture.T = t
			exercise(fixture)
		}) {
			for site := range strings.FieldsSeq(sites) {
				covered[site]++
			}
		}
	}
	actor := accessChange{accessActor, f.member}
	platform := accessChange{accessSubtree, entity.PlatformID}
	room := func(f accessFixture) uuid.UUID {
		svc := app.ConversationService{Rooms: f.store}
		id, err := svc.CreateConversation(f.messageActor(f.owner.UserID),
			app.CreateConversationInput{Invitees: []uuid.UUID{f.member}})
		require.NoError(f.T, err)
		return id
	}
	run("Credential by ID", "RevokeCredentials", func(f accessFixture) {
		id := f.grant(f.member, f.root, "member", nil, nil)
		f.write([]accessChange{actor}, func(s *postgres.Store) error {
			_, err := s.Credentials().Revoke(f.ctx(), []uuid.UUID{id}, nil)
			return err
		})
	})
	for _, dedicated := range []bool{false, true} {
		sites := "RevokeCredentials"
		if dedicated {
			sites = ""
		}
		run(fmt.Sprintf("Offer cancellation dedicated=%t", dedicated), sites, func(f accessFixture) {
			target := f.space(entity.PlatformID)
			f.grant(f.owner.UserID, target, "admin", nil, nil)
			offer := f.offer(target, credential.RoleMember, nil)
			f.grant(f.member, target, "member", &offer, nil)
			f.write([]accessChange{{accessSubtree, target}, actor}, func(s *postgres.Store) error {
				service := app.MembershipService{Repo: s}
				if dedicated {
					_, err := service.RevokeOffer(f.ctx(), offer)
					return err
				}
				_, err := service.Respond(f.ctx(), offer, "CANCEL")
				return err
			})
		})
	}
	run("Credential held across trees", "", func(f accessFixture) {
		holder, resource := f.space(entity.PlatformID), f.space(entity.PlatformID)
		id := f.grant(holder, resource, "member", nil, nil)
		f.write([]accessChange{platform}, func(s *postgres.Store) error {
			_, err := s.Credentials().Revoke(f.ctx(), []uuid.UUID{id}, nil)
			return err
		})
	})
	run("Entry dependents", "", func(f accessFixture) {
		child := f.space(f.root)
		parentMember := f.grant(f.member, f.root, "member", nil, nil)
		f.grant(f.member, child, "member", nil, nil)
		f.tx(actor, func(ctx context.Context, tx app.Transaction) error {
			if _, err := tx.Credentials().Revoke(ctx, []uuid.UUID{parentMember}, nil); err != nil {
				return err
			}
			ids, err := tx.MembershipRoles().RevokeEntryDependents(ctx, f.member, f.root, "member")
			require.Len(f.T, ids, 1)
			return err
		})
	})
	run("Cancelling a subspace admin offer", "", func(f accessFixture) {
		parent := f.space(entity.PlatformID)
		child := f.space(parent)
		f.grant(f.owner.UserID, child, "admin", nil, nil)
		offer := f.offer(child, credential.RoleAdmin, nil)
		f.grant(f.member, child, "admin", &offer, nil)
		f.grant(f.member, parent, "inviter", nil, nil)
		f.write([]accessChange{{accessSubtree, child}, actor}, func(s *postgres.Store) error {
			service := app.MembershipService{Repo: s}
			_, err := service.RevokeOffer(f.ctx(), offer)
			return err
		})
	})
	run("Offer cleanup and deadlines", "SweepOffers SweepOffers", func(f accessFixture) {
		core, err := f.store.ServiceActor(f.ctx(), "core")
		require.NoError(f.T, err)
		f.actor = core
		f.write([]accessChange{platform}, func(s *postgres.Store) error { return s.SweepOffers(f.ctx()) })
		// Deadlines fall between the committed sweep's DB timestamp and the next statement.
		var deadline time.Time
		require.NoError(f.T, f.pool.QueryRow(f.ctx(), `SELECT clock_timestamp()`).Scan(&deadline))
		offerSpace := f.space(entity.PlatformID)
		offer := f.offer(offerSpace, credential.RoleMember, &deadline)
		bearer := f.user("access-bearer").UserID
		f.grant(bearer, offerSpace, "member", &offer, nil)
		f.grant(f.member, f.root, "member", nil, &deadline)
		guest := f.id(`SELECT create_guest_graph('Guest','',$1)`, deadline)
		f.write([]accessChange{{accessSubtree, offerSpace}, {accessActor, bearer}, actor, {accessActor, guest}},
			func(s *postgres.Store) error { return s.SweepOffers(f.ctx()) })
		last := f.after()
		require.NoError(f.T, f.store.SweepOffers(f.ctx()))
		f.facts(last)
	})
	run("Guest upgrade", "UpgradeOfferGuest UpgradeOfferGuest UpgradeOfferGuest UpgradeOfferGuest", func(f accessFixture) {
		first, second := f.document(false), f.document(false)
		guest := f.id(`SELECT create_guest_graph('Guest','',now()+interval '1 hour')`)
		f.grant(guest, first, "guest-contributor", nil, nil)
		f.grant(guest, second, "guest-contributor", nil, nil)
		f.grant(f.member, first, "guest-contributor", nil, nil)
		guestDraft := f.id(`INSERT INTO document(id,doc_type,role,draft_expires_at)
 VALUES(create_entity_with_profile('document',$1,NULL,'Guest draft',p_created_by=>$2,p_doc_type=>'excalidraw'),
 'excalidraw','standalone',now()+interval '1 hour') RETURNING id`, f.root, guest)
		f.write([]accessChange{{accessActor, guest}}, func(s *postgres.Store) error {
			upgraded, err := s.UpgradeOfferGuest(f.ctx(), guest, f.member)
			require.True(f.T, upgraded)
			return err
		})
		require.Equal(f.T, f.member, f.id(`SELECT created_by FROM entity WHERE id=$1`, guestDraft))
	})
	park := func(f accessFixture, id uuid.UUID) func(*postgres.Store) error {
		return func(s *postgres.Store) error {
			return s.WithActorLifecycle(f.ctx(), func(ctx context.Context, tx app.ActorLifecycleTx) error {
				state, err := tx.LifecycleState(ctx, id, app.ParkKept)
				if err != nil {
					return err
				}
				_, err = tx.ParkActor(ctx, id, state, app.ParkKept, f.owner.UserID, nil)
				return err
			})
		}
	}
	// A user's credentials lend reach to no one: parking names the user, the account paired with it and what is under each.
	run("Parking", "FlipActorToParked DropPreParkingRows DropPreParkingRows DropParkedActorRows", func(f accessFixture) {
		parked := f.user("access-parked")
		f.grant(parked.UserID, f.root, "member", nil, nil)
		f.grant(f.owner.UserID, parked.UserID, "owner", nil, nil)
		f.write([]accessChange{{accessActor, parked.UserID}, {accessSubtree, parked.UserID},
			{accessActor, parked.AccountID}, {accessSubtree, parked.AccountID}}, park(f, parked.UserID))
	})
	// An organization's credentials lend reach to its members, so parking it is a platform change.
	run("Parking a lending actor", "", func(f accessFixture) {
		organization := f.id(`SELECT (create_organization(NULL,'Access parked organization',p_created_by=>$1)->>'organization_id')::uuid`, f.owner.UserID)
		f.write([]accessChange{platform}, park(f, organization))
	})
	// An invitation held by an organization or a virtual contributor lets that account's admins read the invited space while it
	// is open, so each change of its state names that space; one held by a user gives no one else access and names nothing.
	setInvitationState := func(f accessFixture, invitation uuid.UUID) func(*postgres.Store) error {
		return func(s *postgres.Store) error {
			return s.WithMembership(f.ctx(), func(ctx context.Context, tx app.MembershipTx) error {
				return tx.SetRequestState(ctx, invitation, "invited", "cancelled", &f.owner.UserID, nil)
			})
		}
	}
	run("Invitation to a virtual contributor", "SetMembershipRequestState", func(f accessFixture) {
		invitation := f.invitation(f.root, f.virtualContributor(f.owner.AccountID))
		f.write([]accessChange{{accessSubtree, f.root}}, setInvitationState(f, invitation))
	})
	run("Invitation to an organization", "", func(f accessFixture) {
		organization := f.id(`SELECT (create_organization(NULL,'Access invited organization',p_created_by=>$1)->>'organization_id')::uuid`, f.owner.UserID)
		f.write([]accessChange{{accessSubtree, f.root}}, setInvitationState(f, f.invitation(f.root, organization)))
	})
	run("Invitation to a user", "", func(f accessFixture) {
		before := f.after()
		require.NoError(f.T, setInvitationState(f, f.invitation(f.root, f.member))(f.store))
		f.facts(before)
	})
	run("Parking an invited virtual contributor", "FinishParkingRequests", func(f accessFixture) {
		contributor := f.virtualContributor(f.owner.AccountID)
		f.invitation(f.root, contributor)
		f.write([]accessChange{{accessActor, contributor}, {accessSubtree, contributor}, {accessSubtree, f.root}}, func(s *postgres.Store) error {
			return s.WithCreation(f.ctx(), func(ctx context.Context, tx app.CreationTx) error {
				return tx.ParkVirtualContributors(ctx, []uuid.UUID{contributor}, nil)
			})
		})
	})
	run("Parking an invited user", "", func(f accessFixture) {
		parked := f.user("access-parked-invitee")
		f.invitation(f.root, parked.UserID)
		f.write([]accessChange{{accessActor, parked.UserID}, {accessSubtree, parked.UserID},
			{accessActor, parked.AccountID}, {accessSubtree, parked.AccountID}}, park(f, parked.UserID))
	})
	run("Conversation role removal", "RevokeConversationRole", func(f accessFixture) {
		id := room(f)
		f.write([]accessChange{actor}, func(s *postgres.Store) error {
			_, err := s.UpdateConversation(f.messageActor(f.owner.UserID), app.ConversationUpdate{
				Room: id, Target: f.member, Change: app.ConversationKick})
			return err
		})
	})
	run("Conversation leave", "LeaveNativeConversation", func(f accessFixture) {
		id := room(f)
		f.write([]accessChange{actor}, func(s *postgres.Store) error {
			return s.LeaveNativeConversation(f.messageActor(f.member), id)
		})
	})
	run("Document retirement", "ClearDocumentContent ClearDocumentContent TombstoneDocument DeleteDocumentRow", func(f accessFixture) {
		id := f.document(false)
		f.grant(f.member, id, "guest-contributor", nil, nil)
		f.tx(accessChange{accessSubtree, id}, func(ctx context.Context, tx app.Transaction) error {
			_, err := tx.Documents().DeleteDocuments(ctx, []uuid.UUID{id}, app.RemoveDocument)
			return err
		})
	})
	run("Post retirement", "ClearRetiredPostContent ClearRetiredPostContent ClearRetiredPostContent TombstoneRetiredPosts", func(f accessFixture) {
		id := f.post(f.root, "text")
		f.grant(f.member, id, "guest-contributor", nil, nil)
		f.tx(accessChange{accessSubtree, id}, func(ctx context.Context, tx app.Transaction) error {
			nodes, err := tx.Posts().RetirementTree(ctx, id)
			if err != nil {
				return err
			}
			return tx.Posts().Tombstone(ctx, nodes)
		})
	})
	run("Space retirement across trees", "RelocateDeletedSpace RelocateDeletedSpace RelocateDeletedSpace RelocateDeletedSpace RelocateDeletedSpace", func(f accessFixture) {
		deleted, elsewhere := f.space(entity.PlatformID), f.space(entity.PlatformID)
		id := f.grant(deleted, elsewhere, "member", nil, nil)
		inTree := f.grant(f.member, deleted, "member", nil, nil)
		f.tx(platform, func(ctx context.Context, tx app.Transaction) error {
			_, err := tx.SpaceWrites().RelocateDeletedSpace(ctx, deleted, []uuid.UUID{deleted}, f.owner.UserID)
			return err
		})
		var left bool
		require.NoError(f.T, f.pool.QueryRow(f.ctx(), `SELECT EXISTS(SELECT FROM credential WHERE id IN ($1,$2))`, id, inTree).Scan(&left))
		require.False(f.T, left)
	})
	f.policyWrites(run)

	discovered := f.discoverAccessWrites()
	for site, reason := range accessWriteExclusions {
		require.Contains(t, discovered, site, reason)
		delete(discovered, site)
	}
	require.Equal(t, discovered, covered)
	var sites int
	for _, count := range covered {
		sites += count
	}
	t.Logf("%d shrinking write sites across %d named queries", sites, len(covered))
}

var accessWriteExclusions = map[string]string{
	"RevokeEntryDependents":         "the entry role and its dependents retire together under the same actor or platform scope",
	"SetCreatedPostComments":        "initial comments fact on a new post",
	"InsertGraphReferences":         "initial references on a new graph",
	"InsertOffer":                   "initial state on a new offer",
	"SeedArchivedFacts":             "the seeded forum categories' initial archived facts, written at startup before serving; no rule reads the fact yet (#370)",
	"FlipActorFromParked":           "restoring an actor adds access",
	"DeleteParkedVCPersonas":        "personas have no credentials",
	"ClearPostCarriers":             "item references order content, and the framing reset changes only kinds without document grants",
	"RemoveRetiredPostDetails":      "the writer tombstones the entities and records their scope before commit",
	"DeleteParkedVCAgents":          "the actor already has a parked spine and an access change naming it",
	"DeleteParkedActor":             "restoration has already changed the spine to its live actor type",
	"ClaimVerifiedEmailInvitations": "claiming an invitation adds access",
	"GrantCredential":               "inserting a credential adds access",
	"GrantConversationRole":         "inserting a room role adds access",
	"GrantConversationParticipants": "initial room members",
	"UpsertPromotion":               "directory promotion does not affect the access verdict",
}

func (f accessFixture) discoverAccessWrites() map[string]int {
	f.Helper()
	root, err := os.OpenRoot("../../internal/adapter/postgres/queries")
	require.NoError(f.T, err)
	f.Cleanup(func() { require.NoError(f.T, root.Close()) })
	statements, err := fs.Glob(root.FS(), "*.sql")
	require.NoError(f.T, err)
	require.NotEmpty(f.T, statements)

	columns := map[string][]string{
		"entity": {"parent_id", "created_by", "entity_type"},
		"guest":  {"expires_at"},
		"space":  {"account_id"},
		"agent":  {"knowledge_entity_id"},
	}
	rows, err := f.pool.Query(f.ctx(), `SELECT specialization_table,COALESCE(authz_kind_column,''),COALESCE(authz_status_column,'')
 FROM entity_type_config WHERE specialization_table IS NOT NULL AND (authz_kind_column IS NOT NULL OR authz_status_column IS NOT NULL)`)
	require.NoError(f.T, err)
	defer rows.Close()
	for rows.Next() {
		var table, kindColumn, statusColumn string
		require.NoError(f.T, rows.Scan(&table, &kindColumn, &statusColumn))
		table = strings.Trim(table, `"`)
		columns[table] = append(columns[table], kindColumn, statusColumn)
	}
	require.NoError(f.T, rows.Err())
	rows.Close()

	rows, err = f.pool.Query(f.ctx(), `SELECT tgrelid::regclass::text FROM pg_trigger WHERE tgfoid='trg_specialization_delete()'::regprocedure`)
	require.NoError(f.T, err)
	defer rows.Close()
	spines := map[string]bool{"entity": true}
	for rows.Next() {
		var table string
		require.NoError(f.T, rows.Scan(&table))
		spines[strings.Trim(table, `"`)] = true
	}
	require.NoError(f.T, rows.Err())
	rows.Close()

	writer := regexp.MustCompile(`(?i)\b(delete\s+from|insert\s+into|update)\s+(?:public\.)?("?[a-z_]\w*"?)`)
	assignment := regexp.MustCompile(`(?i)(?:\bset|,)\s+([a-z_]\w*)\s*=`)
	comment := regexp.MustCompile(`(?m)--[^\n]*`)
	discovered := map[string]int{}
	for _, path := range statements {
		body, err := fs.ReadFile(root.FS(), path)
		require.NoError(f.T, err)
		for _, query := range strings.Split(string(body), "-- name: ")[1:] {
			name := strings.Fields(query)[0]
			sql := comment.ReplaceAllString(query, "")
			writes := writer.FindAllStringSubmatchIndex(sql, -1)
			for i, match := range writes {
				table := strings.ToLower(strings.Trim(sql[match[4]:match[5]], `"`))
				verb := strings.ToLower(strings.Fields(sql[match[2]:match[3]])[0])
				switch {
				case table == "credential" || table == "entity_reference" || table == "entity_fact", verb == "delete" && spines[table]:
					discovered[name]++
				case verb == "update" && len(columns[table]) != 0:
					end := len(sql)
					if i+1 < len(writes) {
						end = writes[i+1][0]
					}
					fields := assignment.FindAllStringSubmatch(sql[match[1]:end], -1)
					if slices.ContainsFunc(fields, func(field []string) bool {
						return slices.Contains(columns[table], strings.ToLower(field[1]))
					}) {
						discovered[name]++
					}
				}
			}
		}
	}
	return discovered
}

func (f accessFixture) policyWrites(run func(string, string, func(accessFixture))) {
	subtree := accessChange{accessSubtree, f.root}
	run("Space audience", "SetSpaceAudience", func(f accessFixture) {
		f.tx(subtree, func(ctx context.Context, tx app.Transaction) error {
			return tx.SpaceWrites().SetAudience(ctx, f.root, "RESTRICTED")
		})
	})
	run("Space settings and status", "UpsertSpaceFacts", func(f accessFixture) {
		no := false
		f.tx(subtree, func(ctx context.Context, tx app.Transaction) error {
			_, err := tx.SpaceWrites().Update(ctx, f.root, app.SpaceUpdate{Facts: app.SpaceFacts{
				AllowGuests: &no, AllowPlatformSupportAsAdmin: &no, InheritMembership: &no,
			}})
			return err
		})
		f.tx(subtree, func(ctx context.Context, tx app.Transaction) error {
			return tx.SpaceWrites().SetSpaceVisibility(ctx, f.root, "inactive")
		})
	})
	run("Fact setting", "SetEntitySetting", func(f accessFixture) {
		id := f.id(`SELECT id FROM attribute_type WHERE namespace='authz' AND name='inherit_membership'`)
		f.write([]accessChange{subtree}, func(s *postgres.Store) error {
			_, err := s.Notifications().SetEntitySetting(f.ctx(), f.root, id, []byte(`false`), &f.owner.UserID)
			return err
		})
	})
	run("Document editing policy", "UpdateDocument", func(f accessFixture) {
		id := f.document(false)
		f.tx(accessChange{accessSubtree, id}, func(ctx context.Context, tx app.Transaction) error {
			policy := "admins"
			return tx.Documents().UpdateDocument(ctx, id, nil, &policy)
		})
	})
	run("Post status and comments", "ApplyPostStatus UpdatePostFields", func(f accessFixture) {
		id := f.post(f.root, "text")
		f.tx(accessChange{accessSubtree, id}, func(ctx context.Context, tx app.Transaction) error {
			changed, err := tx.Posts().ApplyStatus(ctx, id, f.owner.UserID, "archived")
			require.True(f.T, changed)
			return err
		})
		f.tx(accessChange{accessSubtree, id}, func(ctx context.Context, tx app.Transaction) error {
			no := false
			return tx.Posts().Update(ctx, id, app.UpdatePostInput{CommentsEnabled: &no})
		})
	})
	run("Template post kind and board framing", "SetTemplatePostKinds SetPostBoardFraming", func(f accessFixture) {
		template := f.id(`INSERT INTO template(id,kind)
 VALUES(create_entity_with_profile('template',platform_id(),NULL,'Access template',p_created_by=>$1),'post') RETURNING id`, f.owner.UserID)
		post := f.post(template, "text")
		f.tx(accessChange{accessSubtree, post}, func(ctx context.Context, tx app.Transaction) error {
			return tx.Posts().Update(ctx, post, app.UpdatePostInput{ContentKind: "gallery"})
		})
		board := f.post(template, "task_board")
		_, err := f.pool.Exec(f.ctx(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES ($1,'post','board_framing',ROW('string',NULL,NULL,'text')::authz_scalar)`, board)
		require.NoError(f.T, err)
		f.tx(accessChange{accessSubtree, board}, func(ctx context.Context, tx app.Transaction) error {
			return tx.Posts().Update(ctx, board, app.UpdatePostInput{BoardFraming: "form"})
		})
	})
	run("Response readers", "PostResponseReaderFact ClearPostResponseReaderFact", func(f accessFixture) {
		id := f.post(f.root, "form")
		for _, readers := range []string{"admin", ""} {
			f.tx(accessChange{accessSubtree, id}, func(ctx context.Context, tx app.Transaction) error {
				return tx.PostCreation().ReaderAudience(ctx, id, readers)
			})
		}
	})
	run("Hosting reference", "SetSpaceMoveAccount ReplaceOwnerReferences ReplaceOwnerReferences", func(f accessFixture) {
		other := f.user("access-host")
		hosted := f.space(entity.PlatformID)
		f.tx(accessChange{accessSubtree, entity.PlatformID}, func(ctx context.Context, tx app.Transaction) error {
			if err := tx.SpaceWrites().SetSpaceAccount(ctx, hosted, &f.owner.AccountID, other.AccountID); err != nil {
				return err
			}
			return tx.References().Replace(ctx, hosted, "host", []uuid.UUID{other.AccountID})
		})
	})
	for _, shorten := range []bool{false, true} {
		sites := "ReparentSpace RevokeCredentialsByID"
		if shorten {
			sites = "RefreshSubspaceInviter"
		}
		run(fmt.Sprintf("Reparenting a subspace admin, shorten expiry=%t", shorten), sites, func(f accessFixture) {
			parent, destination := f.space(entity.PlatformID), f.space(entity.PlatformID)
			child := f.space(parent)
			expires := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
			f.grant(f.member, child, "admin", nil, nil)
			inviter := f.grant(f.member, parent, "inviter", nil, nil)
			if shorten {
				f.grant(f.member, f.space(parent), "admin", nil, &expires)
			}
			f.write([]accessChange{{accessSubtree, child}, {accessActor, f.member}}, func(s *postgres.Store) error {
				return s.WithTx(f.ctx(), func(ctx context.Context, tx app.Transaction) error {
					return tx.SpaceWrites().ReparentSpace(ctx, child, parent, destination)
				})
			})
			if shorten {
				var actual time.Time
				require.NoError(f.T, f.pool.QueryRow(f.ctx(), `SELECT expires_at FROM credential WHERE id=$1`, inviter).Scan(&actual))
				require.True(f.T, expires.Equal(actual))
			} else {
				var held bool
				require.NoError(f.T, f.pool.QueryRow(f.ctx(), `SELECT EXISTS(SELECT FROM credential WHERE id=$1)`, inviter).Scan(&held))
				require.False(f.T, held)
			}
		})
	}
	run("Moving a post", "MovePostParent", func(f accessFixture) {
		id, other := f.post(f.root, "text"), f.space(entity.PlatformID)
		f.tx(accessChange{accessSubtree, id}, func(ctx context.Context, tx app.Transaction) error {
			return tx.Posts().Move(ctx, id, other, nil, nil, true)
		})
	})
	run("Draft adoption", "AdoptPostDraft", func(f accessFixture) {
		draft, post := f.document(true), f.post(f.root, "document")
		f.tx(accessChange{accessSubtree, draft}, func(ctx context.Context, tx app.Transaction) error {
			adopted, err := tx.Documents().AdoptDraft(ctx, draft, post, f.root, app.PostDocumentContent, "document")
			require.True(f.T, adopted)
			return err
		})
	})
	run("Account transfer", "TransferParent", func(f accessFixture) {
		destination := f.user("access-transfer")
		id := f.id(`SELECT create_agent_graph($1,'access-transfer-vc','Transfer contributor',
 'generic','{}','space',$2,p_created_by=>$3)->>'agent_id'`, f.owner.AccountID, f.root, f.owner.UserID)
		f.tx(accessChange{accessSubtree, id}, func(ctx context.Context, tx app.Transaction) error {
			return tx.SpaceWrites().TransferParent(ctx, id, f.owner.AccountID, destination.AccountID)
		})
	})
	run("Contributor knowledge", "UpdateContributor SelectOwnedAgentKnowledge", func(f accessFixture) {
		source, other := f.space(entity.PlatformID), f.space(entity.PlatformID)
		f.grant(f.owner.UserID, other, "admin", nil, nil)
		agent := f.id(`SELECT create_agent_graph($1,'access-knowledge-vc','Knowledge contributor',
 'generic','{}','space',$2,p_created_by=>$3)->>'agent_id'`, f.owner.AccountID, source, f.owner.UserID)
		want := accessChange{accessSubtree, entity.PlatformID}
		f.write([]accessChange{want}, func(s *postgres.Store) error {
			return (app.Creation{Repo: s}).UpdateContributor(f.ctx(), app.AgentWrite{ID: agent, Knowledge: &other})
		})
		f.tx(want, func(ctx context.Context, tx app.Transaction) error {
			return tx.SpaceWrites().SelectOwnedAgentKnowledge(ctx, agent, other, source)
		})
	})
	run("Contributor knowledge visibility", "UpdateContributor", func(f accessFixture) {
		agent := f.id(`SELECT create_agent_graph($1,'access-owned-knowledge','Knowledge contributor',
 'generic','{}','owned',NULL,p_created_by=>$2)->>'agent_id'`, f.owner.AccountID, f.owner.UserID)
		hidden := false
		f.write([]accessChange{{accessSubtree, agent}}, func(s *postgres.Store) error {
			return (app.Creation{Repo: s}).UpdateContributor(f.ctx(), app.AgentWrite{ID: agent, KnowledgeContentsVisible: &hidden})
		})
		var visible bool
		require.NoError(f.T, f.pool.QueryRow(f.ctx(), `SELECT (fact.value).boolean_value FROM entity kb
 JOIN entity_fact fact ON fact.entity_id=kb.id AND fact.fact_id='contents_visible'
 WHERE kb.parent_id=$1`, agent).Scan(&visible))
		require.False(f.T, visible)
	})
	run("Distinct scopes", "", func(f accessFixture) {
		f.tx(subtree, func(ctx context.Context, tx app.Transaction) error {
			if err := tx.SpaceWrites().SetAudience(ctx, f.root, "PUBLIC"); err != nil {
				return err
			}
			return tx.SpaceWrites().SetAudience(ctx, f.root, "REGISTERED")
		})
	})
}
