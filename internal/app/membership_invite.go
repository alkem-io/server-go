package app

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/kind"
)

// MessageBudgetRefusal is a message-budget admission refusal with its client code:
// ErrMessageBudget an exhausted pool (AKQ01), ErrResendTooSoon the recipient's unelapsed resend interval (AKQ03).
type MessageBudgetRefusal struct{ Code, Message string }

func (e *MessageBudgetRefusal) Error() string { return e.Message }

var (
	ErrMessageBudget = &MessageBudgetRefusal{Code: "MESSAGE_BUDGET_EXCEEDED", Message: "message budget exceeded"}
	ErrResendTooSoon = &MessageBudgetRefusal{Code: "INVITATION_RESEND_TOO_SOON", Message: "invitation resend too soon"}
	// ErrMessageSendLimit is legacy's contact allowance refusal (S:common/enums/alkemio.error.status.ts:121).
	ErrMessageSendLimit = &MessageBudgetRefusal{Code: "MESSAGE_SEND_LIMIT_REACHED", Message: "message send limit reached"}
)

type MembershipRepository interface {
	WithMembership(context.Context, func(context.Context, MembershipTx) error) error
}

// MembershipTx is the membership intents' transaction: the creation writes plus the request carrier.
type MembershipTx interface {
	BoundAuthorization
	ApplicationForm(ctx context.Context, resource, actor uuid.UUID) (ApplicationForm, error)
	ValidateApplicationAnswers(json.RawMessage) (json.RawMessage, error)
	MembershipRoles() MembershipRoleRepository
	Credentials() credential.Repository
	Audit() audit.Repository
	Enqueue(context.Context, []kind.OutboxEvent) error
	MembershipResource(context.Context, uuid.UUID) (MembershipResource, error)
	EmailActors(context.Context, []string) (map[string]uuid.UUID, error)
	DomainOrganizations(context.Context, uuid.UUID, *uuid.UUID) ([]uuid.UUID, error)
	InviteTargets(context.Context, MembershipResource, []uuid.UUID, []string) ([]InviteTarget, error)
	InviteRules(context.Context, uuid.UUID, []string, []string) (map[string]map[string]InviteRule, error)
	Entitled(context.Context, uuid.UUID, string) (bool, error)
	AdmitMessageBudgets(ctx context.Context, kind string, actor, resource uuid.UUID, recipient *string, units int) error
	CreateRequest(context.Context, NewMembershipRequest) error
	Request(context.Context, uuid.UUID) (*MembershipRequestRecord, error)
	ClaimVerifiedEmailInvitations(context.Context, uuid.UUID) ([]ClaimedEmailInvitation, error)
	SeedInvitationLanguage(ctx context.Context, actor uuid.UUID, language string) error
	RequestTransitions(context.Context, []string) (map[string][]RequestTransition, error)
	// SetRequestState moves the request from the state the flow read; a request that moved meanwhile is a conflict.
	SetRequestState(ctx context.Context, id uuid.UUID, from, state string, decidedBy *uuid.UUID, withheld []byte) error
	MissingAncestors(ctx context.Context, resource, actor uuid.UUID, entryRole string, requireOpen bool) ([]uuid.UUID, error)
	// RefusedJoinTargets is the self-join's one ancestor check (admission, preview, and can.join, which reads it with the
	// standing in the same statement), keyed by the joined space's parent: the parent and its ancestor spaces the actor is
	// not a member of, top-down, and the parents with a denied JOIN verdict on one.
	RefusedJoinTargets(ctx context.Context, actor uuid.UUID, parents []uuid.UUID) (map[uuid.UUID][]uuid.UUID, map[uuid.UUID]bool, error)
	MembershipGrantAdmission
	HeldRoles(context.Context, uuid.UUID, uuid.UUID) ([]string, error)
	RetireRequestGrants(context.Context, uuid.UUID) error
}

type MembershipResource struct {
	ID, Parent               uuid.UUID
	Type, ParentType         string
	EntryRole, InviteeRole   string
	DeclaredRoles, Languages []string
}

type InviteTarget struct {
	Actor                   *uuid.UUID
	Email                   *string
	ActorType               string
	Active                  bool
	Member, ParentMember    bool
	Invited, Applied        bool
	AcceptsSpaceInvitations bool
	HasAdmin                bool
	SameAccount             bool
}

type InviteRule struct {
	Invitable       bool // the (role, actor) row admits the invite entry mode, for the entry and every extra role
	MaxHolders      *int32
	CapacityOutcome string
	TargetBinding   string
	DirectGrant     string
	Usage           int64
}

type NewMembershipRequest struct {
	ID, Resource, Author uuid.UUID
	Kind                 string
	Actor                *uuid.UUID
	Email                *string
	Roles                []string
	Message, Language    *string
	Answers              json.RawMessage
	InvitedToParent      *bool
}

type InviteInput struct {
	Actors            []uuid.UUID
	Emails            []string
	Roles             []string
	Message, Language *string
}

type InviteOutcome struct {
	Actor               *uuid.UUID
	Email               *string
	Outcome             string
	Request             *uuid.UUID
	NoOrganizationAdmin bool
}

const (
	inviteSent           = "SENT"
	vcSpaceEntitlement   = "space-flag-virtual-contributor-access"
	orgInvitationBinding = "organization_space_invitation"
)

type inviteAddress struct {
	actor *uuid.UUID
	email *string
}

// Invite addresses actors and e-mails on a space or organization (legacy inviteForEntryRoleOnRoleSet,
// role.set.resolver.mutations.membership.ts:429-678): the resource's invitation privilege, one outcome per address, a request,
// the invitee credential and membership.requested.v1 for every one sent.
func (s *MembershipService) Invite(ctx context.Context, resource uuid.UUID, in InviteInput) ([]InviteOutcome, error) {
	actor := ActorFrom(ctx)
	if actor.Anonymous {
		return nil, domain.ErrForbidden
	}
	emails, err := inviteEmails(in.Emails)
	if err != nil {
		return nil, err
	}
	if len(in.Actors)+len(emails) == 0 {
		return nil, fmt.Errorf("invite names no actor or e-mail: %w", domain.ErrInvalid)
	}
	var outcomes map[inviteKey]InviteOutcome
	err = s.Repo.WithMembership(ctx, func(ctx context.Context, tx MembershipTx) error {
		res, err := tx.MembershipResource(ctx, resource)
		if err != nil {
			return err
		}
		actions := []credential.Privilege{credential.PrivilegeInvite()}
		var addresses []inviteAddress
		if res.Type == "organization" {
			addresses, err = inviteAddresses(ctx, tx, in.Actors, emails)
			if err != nil {
				return err
			}
			actions = inviteActions(res, actor, addresses)
		}
		guard := &AuthzGuard{Access: tx.Credentials(), Logger: RequestLogger(ctx)}
		parentInvite, _, err := inviteGate(ctx, res, guard, actions, false)
		if err != nil {
			return err
		}
		roles, err := inviteRoles(res, in)
		if err != nil {
			return err
		}
		if addresses == nil {
			addresses, err = inviteAddresses(ctx, tx, in.Actors, emails)
			if err != nil {
				return err
			}
		}
		outcomes, err = s.inviteIntent(ctx, tx, res, roles, parentInvite, in, addresses)
		return err
	})
	if err != nil {
		return nil, err
	}
	return inviteResults(in.Actors, in.Emails, outcomes), nil
}

func inviteActions(res MembershipResource, actor ActorContext, addresses []inviteAddress) []credential.Privilege {
	var actions []credential.Privilege
	for _, address := range addresses {
		action := inviteAction(res, actor, address.actor)
		if !slices.Contains(actions, action) {
			actions = append(actions, action)
		}
	}
	return actions
}

func inviteAction(res MembershipResource, actor ActorContext, target *uuid.UUID) credential.Privilege {
	if res.Type == "organization" && isRequestActor(actor, target) {
		return credential.PrivilegeAssign()
	}
	return credential.PrivilegeInvite()
}

// inviteIntent is the invite transaction: the outcomes, the e-mail budget, then every sent
// invitation.
func (s *MembershipService) inviteIntent(ctx context.Context, tx MembershipTx, res MembershipResource, roles []string, parentInvite bool, in InviteInput, addresses []inviteAddress) (map[inviteKey]InviteOutcome, error) {
	plan, err := planInvites(ctx, tx, res, roles, parentInvite, addresses)
	if err != nil {
		return nil, err
	}
	if units := plan.emailUnits(); units > 0 {
		if err := tx.AdmitMessageBudgets(ctx, "invitation.email.create", VerdictActor(ctx), res.ID, nil, units); err != nil {
			return nil, err
		}
	}
	var role audit.InitiatorRole
	if res.Type == "organization" && slices.ContainsFunc(plan.outcomes, func(outcome InviteOutcome) bool { return outcome.Outcome == inviteSent }) {
		role, err = tx.Audit().AuthorisingRole(ctx, nil, organizationRequestOwners...)
		if err != nil {
			return nil, err
		}
	}
	outcomes := make(map[inviteKey]InviteOutcome, len(plan.outcomes))
	for i, outcome := range plan.outcomes {
		if outcome.Outcome == inviteSent {
			id, err := sendInvitation(ctx, tx, res, roles, in, addresses[i], res.ParentType == "space", role)
			if err != nil {
				return nil, err
			}
			outcome.Request = &id
		}
		outcomes[addresses[i].key()] = outcome
		if addresses[i].email != nil {
			outcomes[inviteKey{email: *addresses[i].email}] = outcome
		}
	}
	return outcomes, nil
}

type inviteKey struct {
	actor uuid.UUID
	email string
}

func (a inviteAddress) key() inviteKey {
	if a.actor != nil {
		return inviteKey{actor: *a.actor}
	}
	return inviteKey{email: *a.email}
}

// inviteResults answers every input address in input order; a repeated address shares its outcome, an e-mail
// that names a registered user answers with that e-mail (the dialog matches results to its chips).
func inviteResults(actors []uuid.UUID, rawEmails []string, outcomes map[inviteKey]InviteOutcome) []InviteOutcome {
	results := make([]InviteOutcome, 0, len(actors)+len(rawEmails))
	for _, actor := range actors {
		outcome := outcomes[inviteKey{actor: actor}]
		outcome.Actor, outcome.Email = &actor, nil
		results = append(results, outcome)
	}
	for _, raw := range rawEmails {
		email := strings.ToLower(strings.TrimSpace(raw))
		outcome := outcomes[inviteKey{email: email}]
		outcome.Actor, outcome.Email = nil, &email
		results = append(results, outcome)
	}
	return results
}

func inviteEmails(raw []string) ([]string, error) {
	emails := make([]string, 0, len(raw))
	for _, value := range raw {
		email := strings.ToLower(strings.TrimSpace(value))
		if parsed, err := mail.ParseAddress(email); err != nil || parsed.Address != email {
			return nil, fmt.Errorf("invite e-mail %q: %w", value, domain.ErrInvalid)
		}
		if !slices.Contains(emails, email) {
			emails = append(emails, email)
		}
	}
	return emails, nil
}

// inviteRoles puts the resource's entry role first; every other role must be declared for the resource type.
func inviteRoles(res MembershipResource, in InviteInput) ([]string, error) {
	if res.EntryRole == "" {
		return nil, fmt.Errorf("%s takes no invitations: %w", res.Type, domain.ErrInvalid)
	}
	if in.Language != nil && !slices.Contains(res.Languages, *in.Language) {
		return nil, fmt.Errorf("invite language %q: %w", *in.Language, domain.ErrInvalid)
	}
	roles := []string{res.EntryRole}
	for _, role := range in.Roles {
		if !slices.Contains(res.DeclaredRoles, role) || role == res.InviteeRole {
			return nil, fmt.Errorf("invite role %q on %s: %w", role, res.Type, domain.ErrInvalid)
		}
		if !slices.Contains(roles, role) {
			roles = append(roles, role)
		}
	}
	return roles, nil
}

// inviteAddresses resolves each e-mail of a registered, active user to that actor (legacy getUserByEmail);
// an actor named twice is addressed once. Actors come first, unregistered e-mails last, as InviteTargets answers.
func inviteAddresses(ctx context.Context, tx MembershipTx, actors []uuid.UUID, emails []string) ([]inviteAddress, error) {
	known, err := tx.EmailActors(ctx, emails)
	if err != nil {
		return nil, err
	}
	addresses := make([]inviteAddress, 0, len(actors)+len(emails))
	seen := map[uuid.UUID]bool{}
	for _, actor := range actors {
		if !seen[actor] {
			seen[actor] = true
			addresses = append(addresses, inviteAddress{actor: &actor})
		}
	}
	unregistered := []inviteAddress{}
	for _, email := range emails {
		if actor, ok := known[email]; ok {
			if !seen[actor] {
				seen[actor] = true
				addresses = append(addresses, inviteAddress{actor: &actor, email: &email})
			}
			continue
		}
		unregistered = append(unregistered, inviteAddress{email: &email})
	}
	return append(addresses, unregistered...), nil
}

type invitePlan struct {
	outcomes []InviteOutcome
	targets  []InviteTarget
}

func (p invitePlan) emailUnits() int {
	units := 0
	for i, outcome := range p.outcomes {
		if outcome.Outcome == inviteSent && p.targets[i].Actor == nil {
			units++
		}
	}
	return units
}

// planInvites decides every address's outcome in legacy's order
// (role.set.resolver.mutations.membership.ts:1699-1970); a sent invitation counts toward the capacity of later ones.
func planInvites(ctx context.Context, tx MembershipTx, res MembershipResource, roles []string, parentInvite bool, addresses []inviteAddress) (invitePlan, error) {
	var actors []uuid.UUID
	var emails []string
	for _, address := range addresses {
		if address.actor != nil {
			actors = append(actors, *address.actor)
		} else {
			emails = append(emails, *address.email)
		}
	}
	targets, err := tx.InviteTargets(ctx, res, actors, emails)
	if err != nil {
		return invitePlan{}, err
	}
	types := []string{"user"}
	for _, target := range targets {
		if target.ActorType != "" && !slices.Contains(types, target.ActorType) {
			types = append(types, target.ActorType)
		}
	}
	if err := vcInvitationEntitled(ctx, tx, res, types); err != nil {
		return invitePlan{}, err
	}
	rules, err := tx.InviteRules(ctx, res.ID, types, roles)
	if err != nil {
		return invitePlan{}, err
	}
	plan := invitePlan{targets: targets, outcomes: make([]InviteOutcome, len(targets))}
	for i, target := range targets {
		actorType := target.ActorType
		if target.Actor == nil {
			actorType = "user"
		}
		outcome := inviteOutcome(target, res, rules[actorType], roles, parentInvite)
		outcome.NoOrganizationAdmin = actorType == "organization" && !target.HasAdmin
		if outcome.Outcome == inviteSent {
			for _, role := range roles {
				rule := rules[actorType][role]
				rule.Usage++
				rules[actorType][role] = rule
			}
		}
		plan.outcomes[i] = outcome
	}
	return plan, nil
}

func inviteOutcome(target InviteTarget, res MembershipResource, rules map[string]InviteRule, roles []string, parentInvite bool) InviteOutcome {
	outcome := addressOutcome(target, res, rules, roles, parentInvite)
	if outcome == "" {
		outcome = roleOutcome(target, rules, roles)
	}
	return InviteOutcome{Outcome: outcome}
}

// addressOutcome refuses an address the roles cannot reach or whose standing on the resource forbids a new invitation.
func addressOutcome(target InviteTarget, res MembershipResource, rules map[string]InviteRule, roles []string, parentInvite bool) string {
	for _, role := range roles {
		if !target.Active || !rules[role].Invitable {
			return "NOT_ALLOWED"
		}
	}
	switch {
	case res.ParentType == "space" && !parentInvite && !target.ParentMember:
		return "PARENT_NOT_AUTHORIZED"
	case target.Invited:
		return "ALREADY_INVITED"
	case target.Applied:
		return "OPEN_APPLICATION"
	case target.Member:
		return "ALREADY_MEMBER"
	}
	return ""
}

// roleOutcome applies each role row's target binding and maximum (held plus pending); none refusing sends.
func roleOutcome(target InviteTarget, rules map[string]InviteRule, roles []string) string {
	for _, role := range roles {
		if rules[role].TargetBinding == orgInvitationBinding && !target.AcceptsSpaceInvitations {
			return "ORGANIZATION_NOT_ACCEPTING_INVITATIONS"
		}
	}
	for _, role := range roles {
		rule := rules[role]
		if rule.MaxHolders != nil && rule.Usage >= int64(*rule.MaxHolders) {
			return cmp.Or(rule.CapacityOutcome, "ROLE_LIMIT_REACHED")
		}
	}
	return inviteSent
}

// vcInvitationEntitled: inviting a virtual contributor to a space needs the space's entitlement (legacy M:489-499).
func vcInvitationEntitled(ctx context.Context, tx MembershipTx, res MembershipResource, types []string) error {
	if res.Type != "space" || !slices.Contains(types, "virtual_contributor") {
		return nil
	}
	entitled, err := tx.Entitled(ctx, res.ID, vcSpaceEntitlement)
	if err == nil && !entitled {
		err = fmt.Errorf("virtual contributor invitation: %w", domain.ErrEntitlement)
	}
	return err
}

// sendInvitation writes one request (an actor invitation, or a platform invitation for an unregistered e-mail),
// the actor's invitee credential through the one grant path, and its membership.requested.v1 fact.
func sendInvitation(ctx context.Context, tx MembershipTx, res MembershipResource, roles []string, in InviteInput, address inviteAddress, toParent bool, role audit.InitiatorRole) (uuid.UUID, error) {
	inviter := VerdictActor(ctx)
	request := NewMembershipRequest{ID: uuid.Must(uuid.NewV7()), Resource: res.ID, Author: inviter, Kind: "membership_invitation",
		Actor: address.actor, Roles: roles, Message: in.Message, Language: in.Language, InvitedToParent: &toParent}
	if address.actor == nil {
		request.Kind, request.Email = "platform_invitation", address.email
	}
	if err := createAddressedInvitation(ctx, tx, res, request); err != nil {
		return uuid.Nil, err
	}
	if err := recordInvitation(ctx, tx, res, request, role); err != nil {
		return uuid.Nil, err
	}
	attribution := map[string]uuid.UUID{"effective": inviter}
	if address.actor != nil {
		attribution["invitee"] = *address.actor
	}
	fact, err := membershipFact(ctx, tx, "membership.requested.v1", res.ID, roles, attribution, map[string]any{
		"request_id": request.ID, "direction": "outbound", "language": in.Language,
	})
	if err != nil {
		return uuid.Nil, err
	}
	return request.ID, tx.Enqueue(ctx, fact)
}

func createAddressedInvitation(ctx context.Context, tx MembershipTx, res MembershipResource, request NewMembershipRequest) error {
	if err := tx.CreateRequest(ctx, request); err != nil {
		return err
	}
	if request.Actor == nil || res.InviteeRole == "" {
		return nil
	}
	var issuer *uuid.UUID
	if request.Author != uuid.Nil {
		issuer = &request.Author
	}
	return tx.Credentials().Grant(ctx, &credential.Credential{
		ActorID: *request.Actor, ResourceID: res.ID, Role: credential.Role(res.InviteeRole),
		IssuedBy: issuer, GrantedVia: &request.ID,
	})
}

const InvitationClaimHandlerName = "membership.invitation_claim"
const invitationClaimVerifiedFact = "identity.email_verified.v1"
const invitationClaimRegisteredFact = "identity.registered.v1"

// ClaimedEmailInvitation keeps the original send's attribution with the claimed request.
type ClaimedEmailInvitation struct {
	*MembershipRequestRecord
	Offerer     *uuid.UUID
	OffererRole audit.InitiatorRole
}

type InvitationClaimConsumer struct {
	Repo  MembershipRepository
	Actor uuid.UUID
}

// Handle joins the organizations whose domain rule the actor's verified address satisfies, then claims invitations
// for that address. The rule runs when the person registers and when the address first becomes verified
// (became_verified), as legacy ran it at registration (registration.service.ts:96-113, :178-240); a later change of a
// verified address claims invitations only, so it does not re-join an organization the person has left or been removed
// from. It applies to every matching organization, one the person was invited to included: legacy skipped that one
// (registration.service.ts:209-221), and the product ruling of 17 December 2026 replaces it, the invitation deciding
// the role and not whether the rule joins. It runs before the claimed invitations are addressed, so a person it joined
// is not invited again to the entry role, as legacy refused an invitation to a member (role.set.service.ts:1948-1954);
// an invitation that also carries a role beyond the entry role still waits for the person's answer.
func (c *InvitationClaimConsumer) Handle(ctx context.Context, event OutboxMessage) error {
	if event.AggregateID == uuid.Nil || (event.Kind != invitationClaimVerifiedFact && event.Kind != invitationClaimRegisteredFact) {
		return domain.ErrInvalid
	}
	joinByDomain, err := domainRuleApplies(event)
	if err != nil {
		return err
	}
	actor := event.AggregateID
	ctx = WithActor(ctx, ActorContext{Requester: c.Actor, Effective: c.Actor})
	return c.Repo.WithMembership(ctx, func(ctx context.Context, tx MembershipTx) error {
		var byDomain []uuid.UUID
		if joinByDomain {
			var err error
			if byDomain, err = tx.DomainOrganizations(ctx, actor, nil); err != nil {
				return err
			}
			for _, organization := range byDomain {
				if err := joinMembership(ctx, tx, actor, organization, "organization", "", false); err != nil {
					return err
				}
			}
		}
		requests, err := tx.ClaimVerifiedEmailInvitations(ctx, actor)
		if err != nil {
			return err
		}
		slices.SortFunc(requests, func(a, b ClaimedEmailInvitation) int {
			if order := b.CreatedAt.Compare(a.CreatedAt); order != 0 {
				return order
			}
			return strings.Compare(b.ID.String(), a.ID.String())
		})
		var language *string
		for _, request := range requests {
			suggested, err := addressClaimedInvitation(ctx, tx, actor, request, byDomain)
			if err != nil {
				return err
			}
			if language == nil {
				language = suggested
			}
		}
		if language != nil {
			return tx.SeedInvitationLanguage(ctx, actor, *language)
		}
		return nil
	})
}

// domainRuleApplies is whether this fact is the one that runs the domain rule: a registration, or the verification of
// an address the person had not verified before (became_verified); an already verified address that changed does not.
func domainRuleApplies(event OutboxMessage) (bool, error) {
	if event.Kind == invitationClaimRegisteredFact {
		return true, nil
	}
	var fact struct {
		BecameVerified *bool `json:"became_verified"`
	}
	if err := json.Unmarshal(event.Payload, &fact); err != nil || fact.BecameVerified == nil {
		return false, fmt.Errorf("%s of %s names no became_verified: %w", event.Kind, event.AggregateID, domain.ErrInvalid)
	}
	return *fact.BecameVerified, nil
}

func addressClaimedInvitation(ctx context.Context, tx MembershipTx, actor uuid.UUID, request ClaimedEmailInvitation, joinedByDomain []uuid.UUID) (*string, error) {
	res, err := tx.MembershipResource(ctx, request.Resource)
	if err != nil {
		return nil, err
	}
	var language *string
	if request.Language != nil && slices.Contains(res.Languages, *request.Language) {
		language = request.Language
	}
	// A parked actor takes no invitations: its invitation is skipped and the others convert (legacy
	// registration.service.ts:258-265; its language still counts, :254).
	if res.EntryRole == "" {
		RequestLogger(ctx).Error("platform invitation has no membership to convert to", zap.Stringer("invitation_id", request.ID))
		return language, nil
	}
	addresses, err := tx.InviteTargets(ctx, res, []uuid.UUID{actor}, nil)
	if err != nil {
		return nil, err
	}
	// CreatedBy records the effective issuer, whose INVITE covered the email address before it resolved.
	selfClaim := res.Type == "organization" && request.CreatedBy == actor
	// a person the domain rule has just joined has nothing left to answer unless the invitation names a role beyond the entry role
	beyondEntry := slices.Contains(joinedByDomain, res.ID) && slices.ContainsFunc(request.Roles, func(role string) bool { return role != res.EntryRole })
	if target := addresses[0]; !selfClaim && !target.Invited && (!target.Member || beyondEntry) {
		addressed := NewMembershipRequest{
			ID: uuid.Must(uuid.NewV7()), Resource: res.ID, Author: request.CreatedBy, Kind: "membership_invitation",
			Actor: &actor, Roles: request.Roles, Message: request.Message, Language: request.Language,
			InvitedToParent: request.InvitedToParent,
		}
		if err := createAddressedInvitation(ctx, tx, res, addressed); err != nil {
			return nil, err
		}
		if res.Type == "organization" && request.Offerer != nil {
			return language, recordMembership(ctx, tx, &MembershipRequestRecord{ID: addressed.ID, Resource: res.ID,
				Kind: addressed.Kind, Actor: addressed.Actor, Roles: addressed.Roles}, "claim", request.OffererRole,
				request.Offerer, map[string]any{"sourceRequest": request.ID})
		}
	}
	return language, nil
}

// membershipFact builds one membership fact: the aggregate and only subject
// is the resource, refs.actors equals the attribution set, and actor_facts freezes each attributed actor.
func membershipFact(ctx context.Context, tx MembershipTx, kindName string, resource uuid.UUID, roles []string, attribution map[string]uuid.UUID, extra map[string]any) ([]kind.OutboxEvent, error) {
	if requester := ActorFrom(ctx).Requester; requester != attribution["effective"] {
		attribution["initiator"] = requester
	}
	actors := make([]uuid.UUID, 0, len(attribution))
	for _, id := range attribution {
		if !slices.Contains(actors, id) {
			actors = append(actors, id)
		}
	}
	slices.SortFunc(actors, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	facts, err := tx.MembershipRoles().ActorFacts(ctx, actors)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"resource_id": resource, "occurred_at": time.Now().UTC(), "roles": roles, "attribution": attribution,
		"refs": map[string][]uuid.UUID{"actors": actors, "subjects": {resource}}, "actor_facts": facts,
	}
	for key, value := range extra {
		payload[key] = value
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return []kind.OutboxEvent{{Kind: kindName, AggregateID: resource, Payload: data}}, nil
}

// InviteCandidateChunk is one directory chunk with the facts and declarations its invite outcomes read.
type InviteCandidateChunk struct {
	Members []MembershipMember
	Targets []InviteTarget
	Rules   map[string]map[string]InviteRule
}

// directGrantable is the DIRECT entry's new-holder declaration of a role row (credential_allowed_role.
// direct_grant_new_holder): a member of the parent space on a subspace, or the space's own account's actor at the root.
func directGrantable(res MembershipResource, target InviteTarget, rule InviteRule) bool {
	switch rule.DirectGrant {
	case "subspace_only":
		return res.ParentType == "space" && target.ParentMember
	case "same_account_at_root":
		return res.ParentType == "platform" && target.SameAccount
	}
	return false
}

// Candidates is candidates(entry: INVITE): by name, the actors an invitation to the role would be SENT to and that cannot be granted
// it directly (INVITE uses invite admission and excludes directly grantable actors), each
// listed only with a visible face; each CollectPage round filters its span of the directory before the page and its cursor.
func (s *MembershipService) Candidates(ctx context.Context, input MembershipListInput, first int, after *string) (*MembershipList, error) {
	if input.Role == nil || *input.Role == "" {
		return nil, domain.ErrInvalid
	}
	res, err := s.Repository.MembershipResourceRead(ctx, input.Resource)
	if err != nil {
		return nil, err
	}
	parentInvite, selfInvite, err := inviteGate(ctx, res, s.Guard, []credential.Privilege{credential.PrivilegeInvite()}, true)
	if err != nil {
		return nil, err
	}
	role := *input.Role
	roles, err := inviteRoles(res, InviteInput{Roles: []string{role}})
	if err != nil {
		return nil, err
	}
	if input, err = membershipListCursor(input, &first, membershipInvitesPageLimit, after); err != nil {
		return nil, err
	}
	page := &MembershipList{Headers: map[uuid.UUID]*NodeHeader{}, HasPrevious: after != nil}
	actor := ActorFrom(ctx)
	page.Members, page.HasNext, err = CollectPage(ctx, first, func(ctx context.Context, span int) (read RoundRead[MembershipMember], err error) {
		chunk, err := s.Repository.InviteCandidates(ctx, res, role, input, int32(span)) //nolint:gosec // spans start at the clamped page size
		if err != nil || len(chunk.Members) == 0 {
			return read, err
		}
		faces, err := s.Boot.Faces(ctx, inviteAdmitted(chunk, res, role, roles, parentInvite, selfInvite, actor), nil, input.Selection)
		if err != nil {
			return read, err
		}
		for _, member := range chunk.Members {
			if header := faces.Actor(member.ActorID); header.Has("READ_META") {
				face := *header
				face.Privileges, face.Details.Actor = []string{"READ_META"}, nil
				read.Rows, page.Headers[member.ActorID] = append(read.Rows, member), &face
			}
		}
		read.Read = len(chunk.Members)
		last := chunk.Members[len(chunk.Members)-1]
		input.AfterUnpromoted, input.AfterName, input.AfterID = &last.Unpromoted, &last.DisplayName, &last.ActorID
		return read, nil
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

// inviteAdmitted are the chunk's actors an invitation would be sent to and that the role cannot be granted directly.
func inviteAdmitted(chunk *InviteCandidateChunk, res MembershipResource, role string, roles []string, parentInvite, selfInvite bool, actor ActorContext) []uuid.UUID {
	admitted := []uuid.UUID{}
	for i, member := range chunk.Members {
		if !selfInvite && inviteAction(res, actor, &member.ActorID) == credential.PrivilegeAssign() {
			continue
		}
		target, rules := chunk.Targets[i], chunk.Rules[chunk.Targets[i].ActorType]
		if inviteOutcome(target, res, rules, roles, parentInvite).Outcome == inviteSent && !directGrantable(res, target, rules[role]) {
			admitted = append(admitted, member.ActorID)
		}
	}
	return admitted
}

// inviteGate checks visibility and every action required by the addresses. It also checks the parent for a subspace and whether
// the organization picker can offer a self address.
func inviteGate(ctx context.Context, res MembershipResource, guard Guard, actions []credential.Privilege, picker bool) (parentInvite, selfInvite bool, err error) {
	targets := []uuid.UUID{res.ID}
	privileges := append([]credential.Privilege{credential.PrivilegeRead()}, actions...)
	required := len(privileges)
	if res.ParentType == "space" {
		targets = append(targets, res.Parent)
	} else if picker && res.Type == "organization" {
		privileges = append(privileges, credential.PrivilegeAssign())
	}
	answers, err := guard.CheckPrivileges(ctx, VerdictActor(ctx), targets, privileges)
	switch {
	case err != nil:
		return false, false, err
	case !answers[0]:
		return false, false, fmt.Errorf("invite on %s: %w", res.ID, domain.ErrNotFound)
	case slices.Contains(answers[1:required], false):
		return false, false, fmt.Errorf("invite on %s: %w", res.ID, domain.ErrForbidden)
	}
	return len(targets) == 2 && answers[len(privileges)+1], len(privileges) > required && answers[required], nil
}
