package graphql_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

const contactMutation = `mutation Contact($actor: UUID!, $message: String!, $onBehalfOf: UUID) {
  sendContactMessage(actor: $actor, message: $message, onBehalfOf: $onBehalfOf)
}`

// newContactFixture serves sendContactMessage as core mounts it (cmd/core/spaces.go): the contact service over the
// store, which is also the acting-pair admission, beside the shared settings writer (setSettings) and node reads.
func newContactFixture(t *testing.T) *inviteFixture {
	t.Helper()
	f := newInviteFixture(t)
	boot := &app.BootService{Reader: &app.SubtreeService{Repository: f.store}, Repository: f.store, Domain: "platform.test"}
	svc := &app.Services{ContactMessage: &app.ContactMessageService{Tx: f.store, Acting: f.store}, Settings: &app.SettingsService{Tx: f.store}, Boot: boot}
	executable := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: svc}, Directives: resolver.Directives()})
	f.handler = middleware.RequestID(zaptest.NewLogger(t), graphadapter.NewServer(executable, true, false))
	return f
}

type contactFact struct {
	MessageID   uuid.UUID            `json:"message_id"`
	RecipientID uuid.UUID            `json:"recipient_id"`
	SenderID    uuid.UUID            `json:"sender_id"`
	OnBehalfOf  *uuid.UUID           `json:"on_behalf_of"`
	Attribution map[string]uuid.UUID `json:"attribution"`
	Refs        struct {
		Actors, Subjects []uuid.UUID
	} `json:"refs"`
	ActorFacts map[uuid.UUID]app.ActorFact `json:"actor_facts"`
	Body       *string                     `json:"body"`
}

type contactSource struct {
	ID, Scope, Sender uuid.UUID
	Body              string
	Actors, Subjects  []uuid.UUID
}

// contactRows reads every contact source row and fact on the recipient, oldest first.
func contactRows(t *testing.T, pool *pgxpool.Pool, recipient uuid.UUID) ([]contactSource, []contactFact) {
	t.Helper()
	rows, err := pool.Query(t.Context(), `SELECT m.id,m.scope_id,m.sender_id,m.payload->>'body',
	 ARRAY(SELECT jsonb_array_elements_text(m.payload#>'{refs,actors}'))::uuid[],ARRAY(SELECT jsonb_array_elements_text(m.payload#>'{refs,subjects}'))::uuid[]
	 FROM message m JOIN attribute_type t ON t.id=m.kind_id AND t.namespace='native' AND t.name='contact'
	 WHERE m.scope_id=$1 ORDER BY m.created_at,m.id`, recipient)
	require.NoError(t, err)
	var sources []contactSource
	for rows.Next() {
		var s contactSource
		require.NoError(t, rows.Scan(&s.ID, &s.Scope, &s.Sender, &s.Body, &s.Actors, &s.Subjects))
		sources = append(sources, s)
	}
	require.NoError(t, rows.Err())
	rows, err = pool.Query(t.Context(), `SELECT payload FROM outbox WHERE kind='contact.message.v1' AND aggregate_id=$1 ORDER BY id`, recipient)
	require.NoError(t, err)
	var facts []contactFact
	for rows.Next() {
		var raw []byte
		require.NoError(t, rows.Scan(&raw))
		var fact contactFact
		require.NoError(t, json.Unmarshal(raw, &fact), string(raw))
		facts = append(facts, fact)
	}
	require.NoError(t, rows.Err())
	return sources, facts
}

const organizationContactMutation = `mutation Mode($id: UUID!, $mode: JSON!) {
  setSettings(id: $id, namespace: "core", name: "organization_contact", value: $mode) { id }
}`

// setContact switches an organization's chat contact preference the way its admin does: through the shared settings
// writer (setSettings core.organization_contact, which writes the organization's contact fact).
func (f *inviteFixture) setContact(t *testing.T, admin, organization uuid.UUID, mode string) {
	t.Helper()
	answer := f.do(t, admin, organizationContactMutation, map[string]any{"id": organization, "mode": mode})
	require.Empty(t, answer.Errors, "%+v", answer)
}

// TestContactMessageToAnOrganization: the organization's chat contact verdict (self.contact) decides; an
// admitted send stores one native.contact body on the organization and one references-only contact.message.v1 fact;
// a refused one stores nothing.
func TestContactMessageToAnOrganization(t *testing.T) {
	t.Parallel()
	f := newContactFixture(t)
	sender, _ := inviteUser(t, f.pool, "Sid Sender")
	keeper, _ := inviteUser(t, f.pool, "Kit Keeper")
	recipient := inviteOrganization(t, f.pool, keeper, "Reached org")
	send := func(actor uuid.UUID, body string) gqlAnswer {
		return f.do(t, actor, contactMutation, map[string]any{"actor": recipient, "message": body})
	}

	answer := send(sender, "Hello org")
	require.Empty(t, answer.Errors, "%+v", answer)
	require.JSONEq(t, `{"sendContactMessage":true}`, string(answer.Data))
	sources, facts := contactRows(t, f.pool, recipient)
	require.Len(t, sources, 1)
	require.Len(t, facts, 1)
	source, fact := sources[0], facts[0]
	require.Equal(t, contactSource{ID: source.ID, Scope: recipient, Sender: sender, Body: "Hello org",
		Actors: sortedIDs(sender, recipient), Subjects: []uuid.UUID{recipient}}, source)
	require.Equal(t, source.ID, fact.MessageID)
	require.Equal(t, recipient, fact.RecipientID)
	require.Equal(t, sender, fact.SenderID)
	require.Nil(t, fact.OnBehalfOf, "a direct send omits on_behalf_of")
	require.Nil(t, fact.Body, "the fact never carries the body")
	require.Equal(t, map[string]uuid.UUID{"effective": sender}, fact.Attribution)
	require.Equal(t, sortedIDs(sender, recipient), fact.Refs.Actors)
	require.Equal(t, []uuid.UUID{recipient, source.ID}, fact.Refs.Subjects)
	require.Equal(t, "Sid Sender", fact.ActorFacts[sender].DisplayName)
	require.Equal(t, "organization", fact.ActorFacts[recipient].ActorType)
	require.Len(t, fact.ActorFacts, 2)

	require.Equal(t, "FORBIDDEN", f.do(t, sender, organizationContactMutation, map[string]any{"id": recipient, "mode": "nobody"}).code(t),
		"only the organization's admins edit its contact preference")
	require.Empty(t, send(sender, "Still open").Errors, "a refused edit leaves the preference as it was")
	f.setContact(t, keeper, recipient, "nobody")
	require.Equal(t, "FORBIDDEN", send(sender, "Refused").code(t))
	f.setContact(t, keeper, recipient, "shares_space")
	require.Equal(t, "FORBIDDEN", send(sender, "No shared space").code(t))
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,role,resource_id) VALUES($1,'member',$3),($2,'member',$3)`, sender, recipient, f.space)
	require.NoError(t, err)
	require.Empty(t, send(sender, "We share a space").Errors)
	f.setContact(t, keeper, recipient, "any_registered")
	sources, facts = contactRows(t, f.pool, recipient)
	require.Len(t, sources, 3, "refused sends store no body")
	require.Len(t, facts, 3, "refused sends publish no fact")

	anonymous := f.do(t, entity.AnonymousActorID, contactMutation, map[string]any{"actor": recipient, "message": "Anon"})
	require.Equal(t, "FORBIDDEN", anonymous.code(t))
	require.Equal(t, "NOT_FOUND", f.do(t, sender, contactMutation, map[string]any{"actor": uuid.New(), "message": "Nobody"}).code(t))
	// the private space's updates room exists, and a user who is no member faces it neither by READ nor READ_META
	outsider, _ := inviteUser(t, f.pool, "Ola Outsider")
	require.Equal(t, "NOT_FOUND", f.do(t, outsider, contactMutation, map[string]any{"actor": f.room, "message": "Hidden"}).code(t),
		"an existing recipient the sender cannot face is answered as one that does not exist")
	require.Equal(t, "FORBIDDEN", f.do(t, sender, contactMutation, map[string]any{"actor": f.space, "message": "A space"}).code(t),
		"a kind without a declared contact privilege has no contact route")
	// legacy's isLength: a surrogate pair is one character and so is a base character with its variation selector
	for _, unit := range []string{"é", "😀", "♥\uFE0F"} {
		require.Empty(t, send(sender, strings.Repeat(unit, 2048)).Errors, "2048 %q are the legacy maximum", unit)
		require.Equal(t, "VALIDATION", send(sender, strings.Repeat(unit, 2049)).code(t), "2049 %q exceed legacy's 2048", unit)
	}
	sources, _ = contactRows(t, f.pool, recipient)
	require.Len(t, sources, 6)
}

// TestContactMessageOnBehalfOfAnOrganization: an organization's admin or owner sends as the organization
// through its acts_for role; the organization is the sender and the person the initiator. An associate (acts_for=false),
// a stranger and an unknown actor are refused. Two aliased sends in one request keep their own pairs.
func TestContactMessageOnBehalfOfAnOrganization(t *testing.T) {
	t.Parallel()
	f := newContactFixture(t)
	admin, _ := inviteUser(t, f.pool, "Ana Admin")
	owner, _ := inviteUser(t, f.pool, "Oli Owner")
	associate, _ := inviteUser(t, f.pool, "Asa Associate")
	stranger, _ := inviteUser(t, f.pool, "Sue Stranger")
	keeper, _ := inviteUser(t, f.pool, "Kai Keeper")
	sending := inviteOrganization(t, f.pool, admin, "Sending org")
	recipient := inviteOrganization(t, f.pool, keeper, "Receiving org")
	ctx, creation, core := coreCreation(t, f.pool)
	require.NoError(t, creation.AssignRole(ctx, core, owner, sending, "associate"))
	require.NoError(t, creation.AssignRole(ctx, core, owner, sending, "owner"))
	require.NoError(t, creation.AssignRole(ctx, core, associate, sending, "associate"))

	for _, person := range []uuid.UUID{admin, owner} {
		answer := f.do(t, person, contactMutation, map[string]any{"actor": recipient, "message": "From the org", "onBehalfOf": sending})
		require.Empty(t, answer.Errors, "%+v", answer)
	}
	for _, refused := range []struct {
		caller, subject uuid.UUID
	}{{associate, sending}, {stranger, sending}, {admin, uuid.New()}} {
		answer := f.do(t, refused.caller, contactMutation, map[string]any{"actor": recipient, "message": "No", "onBehalfOf": refused.subject})
		require.Equal(t, "FORBIDDEN", answer.code(t))
	}
	sources, facts := contactRows(t, f.pool, recipient)
	require.Len(t, sources, 2)
	require.Len(t, facts, 2)
	for i, initiator := range []uuid.UUID{admin, owner} {
		require.Equal(t, sending, sources[i].Sender, "the organization is the sender")
		require.Equal(t, sending, facts[i].SenderID)
		require.Equal(t, &sending, facts[i].OnBehalfOf)
		require.Equal(t, map[string]uuid.UUID{"effective": sending, "initiator": initiator}, facts[i].Attribution)
		require.Equal(t, sortedIDs(sending, recipient, initiator), facts[i].Refs.Actors)
		require.Equal(t, sortedIDs(sending, recipient, initiator), sources[i].Actors)
		require.Len(t, facts[i].ActorFacts, 3)
	}

	pair := f.do(t, admin, `mutation Two($actor: UUID!, $org: UUID!) {
	  asOrg: sendContactMessage(actor: $actor, message: "As the org", onBehalfOf: $org)
	  asMe: sendContactMessage(actor: $actor, message: "As me")
	}`, map[string]any{"actor": recipient, "org": sending})
	require.Empty(t, pair.Errors, "%+v", pair)
	sources, facts = contactRows(t, f.pool, recipient)
	require.Len(t, sources, 4)
	senders := map[string]uuid.UUID{}
	for _, source := range sources[2:] {
		senders[source.Body] = source.Sender
	}
	require.Equal(t, map[string]uuid.UUID{"As the org": sending, "As me": admin}, senders, "each alias keeps its own pair")
	for _, fact := range facts[2:] {
		if fact.SenderID == admin {
			require.Equal(t, map[string]uuid.UUID{"effective": admin}, fact.Attribution)
			require.Nil(t, fact.OnBehalfOf)
		}
	}
}

// TestContactMessageBudget measures the mounted request for a direct send, a send on behalf and the two-alias
// request against the sendContactMessage budget row: every send admits its acting pair, (R, R) for a
// direct one, in its own read (bind, ActingSubjectAttribution), then writes in one transaction (bind, admission, faces,
// message, stamp, outbox): 8 statements a send.
func TestContactMessageBudget(t *testing.T) {
	// Serial: it measures a latency budget; wall time is gated outside -race runs.
	f := newContactFixture(t)
	admin, _ := inviteUser(t, f.pool, "Bea Budget")
	keeper, _ := inviteUser(t, f.pool, "Ken Keeper")
	sending := inviteOrganization(t, f.pool, admin, "Budget sender")
	recipient := inviteOrganization(t, f.pool, keeper, "Budget recipient")
	testkit.AnalyzeBeforeBudget(t, f.pool)
	// a cold pool connection loads its types once; warm it, as the other budget witnesses do with their setup requests
	require.Empty(t, f.do(t, admin, contactMutation, map[string]any{"actor": recipient, "message": "Warm"}).Errors)
	for _, request := range []struct {
		label, query string
		variables    map[string]any
		sql          int
	}{
		{"direct send", contactMutation, map[string]any{"actor": recipient, "message": "Budget"}, 8},
		{"send on behalf", contactMutation, map[string]any{"actor": recipient, "message": "Budget", "onBehalfOf": sending}, 8},
		{"two aliases", `mutation Two($actor: UUID!, $org: UUID!) {
		  a: sendContactMessage(actor: $actor, message: "One", onBehalfOf: $org)
		  b: sendContactMessage(actor: $actor, message: "Two")
		}`, map[string]any{"actor": recipient, "org": sending}, 16},
	} {
		samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
		for range testkit.BudgetWarmups + testkit.BudgetMeasurements {
			// the senders' earlier rows would spend their send allowance; each measured send starts unspent
			_, err := f.pool.Exec(t.Context(), `DELETE FROM message WHERE sender_id IN ($1, $2)`, admin, sending)
			require.NoError(t, err)
			start := time.Now()
			answer := f.do(t, admin, request.query, request.variables)
			elapsed := time.Since(start)
			require.Empty(t, answer.Errors, "%+v", answer.Errors)
			require.Equal(t, request.sql, answer.Extensions.SQLQueries, request.label)
			samples = append(samples, testkit.BudgetSample{SQLQueries: answer.Extensions.SQLQueries, SQLControls: answer.Extensions.SQLControls, Elapsed: elapsed})
		}
		testkit.AssertBudget(t, request.query, request.label, samples)
	}
}

func sortedIDs(ids ...uuid.UUID) []uuid.UUID {
	out := append([]uuid.UUID{}, ids...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if strings.Compare(out[j].String(), out[i].String()) < 0 {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// TestContactMessageIsNotAvailableWhereUnmounted: a core that does not mount the contact service answers UNAVAILABLE
// ("not available yet"), never a nil-service panic, and stores nothing.
func TestContactMessageIsNotAvailableWhereUnmounted(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	sender, _ := inviteUser(t, f.pool, "Una Unmounted")
	recipient := inviteOrganization(t, f.pool, sender, "Unmounted org")
	executable := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: &app.Services{}}, Directives: resolver.Directives()})
	f.handler = middleware.RequestID(zaptest.NewLogger(t), graphadapter.NewServer(executable, true, false))
	require.Equal(t, "UNAVAILABLE", f.do(t, sender, contactMutation, map[string]any{"actor": recipient, "message": "Hello"}).code(t))
	sources, facts := contactRows(t, f.pool, recipient)
	require.Empty(t, sources)
	require.Empty(t, facts)
}

// TestContactMessageToAUser: a user is contacted by e-mail on its own e-mail
// consent, written only through the shared settings writer (setSettings core.email_contact), default off as legacy; the
// chat consent stays independent both ways. An organization's admin also reaches a user on behalf of the organization,
// and sending on behalf of their organization to themselves lists them once.
func TestContactMessageToAUser(t *testing.T) {
	t.Parallel()
	f := newContactFixture(t)
	sender, _ := inviteUser(t, f.pool, "Sam Sender")
	user, _ := inviteUser(t, f.pool, "Uma User")
	admin, _ := inviteUser(t, f.pool, "Ari Admin")
	organization := inviteOrganization(t, f.pool, admin, "Acting org")
	send := func(caller, recipient uuid.UUID, onBehalfOf *uuid.UUID) gqlAnswer {
		variables := map[string]any{"actor": recipient, "message": "Hello you"}
		if onBehalfOf != nil {
			variables["onBehalfOf"] = *onBehalfOf
		}
		return f.do(t, caller, contactMutation, variables)
	}
	consent := func(owner uuid.UUID, on bool) {
		t.Helper()
		answer := f.do(t, owner, `mutation Consent($id: UUID!, $on: JSON!) { setSettings(id: $id, namespace: "core", name: "email_contact", value: $on) { id } }`,
			map[string]any{"id": owner, "on": on})
		require.Empty(t, answer.Errors, "%+v", answer)
	}
	chat := func(owner uuid.UUID, mode string) { // the chat consent fact; it has no settings writer of its own
		t.Helper()
		_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
		 VALUES($1,'user','contact',ROW('string',NULL,NULL,$2)::public.authz_scalar)
		 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, owner, mode)
		require.NoError(t, err)
	}
	chatAllowed := func() bool { // the chat contact verdict the conversation writers read (CREATE_MESSAGE on the user)
		t.Helper()
		var decisions []app.AuthorizationDecision
		require.NoError(t, pgscope.New(f.pool).Read(app.WithActor(t.Context(), app.ActorContext{Requester: sender, Effective: sender}), time.Minute, pgx.TxOptions{},
			func(ctx context.Context, view *pgscope.View) (err error) {
				decisions, err = view.EvaluateAuthorization(ctx, []app.AuthorizationDemand{{Target: user, Privilege: "CREATE_MESSAGE"}}, false)
				return err
			}))
		require.Len(t, decisions, 1)
		return decisions[0].Allowed
	}

	require.Equal(t, "FORBIDDEN", send(sender, user, nil).code(t), "e-mail consent is off by default")
	chat(user, "any_registered")
	require.Equal(t, "FORBIDDEN", send(sender, user, nil).code(t), "the chat consent never opens e-mail contact")
	chatBefore := chatAllowed()
	consent(user, true)
	require.Equal(t, chatBefore, chatAllowed(), "the e-mail consent leaves the chat verdict as it was")
	require.Empty(t, send(sender, user, nil).Errors)
	chat(user, "nobody")
	require.Empty(t, send(sender, user, nil).Errors, "closing chat leaves e-mail contact open")
	require.Empty(t, send(admin, user, &organization).Errors, "an organization's admin reaches a user on its behalf")
	consent(user, false)
	require.Equal(t, "FORBIDDEN", send(sender, user, nil).code(t), "turning the consent off refuses again")
	sources, facts := contactRows(t, f.pool, user)
	require.Len(t, sources, 3)
	require.Len(t, facts, 3)
	require.Equal(t, sender, facts[0].SenderID)
	require.Equal(t, organization, facts[2].SenderID)
	require.Equal(t, map[string]uuid.UUID{"effective": organization, "initiator": admin}, facts[2].Attribution)
	require.Equal(t, &organization, facts[2].OnBehalfOf)

	consent(admin, true)
	require.Empty(t, send(admin, admin, &organization).Errors)
	sources, facts = contactRows(t, f.pool, admin)
	require.Len(t, facts, 1)
	require.Equal(t, sortedIDs(organization, admin), facts[0].Refs.Actors, "the recipient who is also the initiator is listed once")
	require.Equal(t, sortedIDs(organization, admin), sources[0].Actors)
	require.Len(t, facts[0].ActorFacts, 2)
}

// TestContactMessageConcurrentSends: sends admitted at once to one recipient are all stored, each with its own body row
// and fact, never refused for the scope ordering they race on (the message writers' one rerun, writeScopeMessage).
func TestContactMessageConcurrentSends(t *testing.T) {
	t.Parallel()
	f := newContactFixture(t)
	sender, _ := inviteUser(t, f.pool, "Cora Concurrent")
	keeper, _ := inviteUser(t, f.pool, "Kip Keeper")
	recipient := inviteOrganization(t, f.pool, keeper, "Concurrent org")
	const sends = 16
	start := make(chan struct{})
	answers := make(chan gqlAnswer, sends)
	for range sends {
		go func() {
			<-start
			answers <- f.do(t, sender, contactMutation, map[string]any{"actor": recipient, "message": "At once"})
		}()
	}
	close(start)
	for range sends {
		answer := <-answers
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
	}
	sources, facts := contactRows(t, f.pool, recipient)
	require.Len(t, sources, sends)
	require.Len(t, facts, sends)
}

// TestContactMessageSendLimit: legacy's allowance of 20 per sender per rolling hour; the 21st send is
// refused with the code the client branches on and stores nothing.
func TestContactMessageSendLimit(t *testing.T) {
	t.Parallel()
	f := newContactFixture(t)
	sender, _ := inviteUser(t, f.pool, "Lou Limit")
	keeper, _ := inviteUser(t, f.pool, "Lee Keeper")
	recipient := inviteOrganization(t, f.pool, keeper, "Limited org")
	for range 20 {
		answer := f.do(t, sender, contactMutation, map[string]any{"actor": recipient, "message": "Again"})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
	}
	over := f.do(t, sender, contactMutation, map[string]any{"actor": recipient, "message": "Over"})
	require.Equal(t, "MESSAGE_SEND_LIMIT_REACHED", over.code(t))
	require.Equal(t, "message send limit reached: 20 or more messages sent in the last 60 minutes, maximum is 20", over.Errors[0].Message)
	sources, facts := contactRows(t, f.pool, recipient)
	require.Len(t, sources, 20)
	require.Len(t, facts, 20)
}
