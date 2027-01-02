package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/kind"
)

var ErrUnsupportedNodeType = errors.New("unsupported node type")

// PagePrivilegeSet selects the shared page evaluator’s affirmative verdict set.
const PagePrivilegeSet = "can.privileges"

// ForumPrivilegeSet selects the full verdict set for forums and categories.
const ForumPrivilegeSet = "forum.can.privileges"

// PostPrivilegeSet selects the full verdict set for post cards.
const PostPrivilegeSet = "post.can.privileges"

type BootDocument map[uuid.UUID]*NodeHeader

// Place keeps one header per id: an id answered both as a page node and as an actor face keeps the page node in its
// slot, carrying the actor face (Actor); a node of a type with no page face yields to the actor face.
func (d BootDocument) Place(id uuid.UUID, header *NodeHeader) {
	existing := d[id]
	if existing == nil || existing.Details.IsActor == header.Details.IsActor {
		d[id] = header
		return
	}
	node, actor := existing, header
	if !header.Details.IsActor {
		node, actor = header, existing
	}
	if !node.Details.BootSupported {
		d[id] = actor
		return
	}
	node.Details.ActorFace = actor
	d[id] = node
}

// Actor is id's actor face: the header itself when the page read it as an actor, else the actor face its node header
// carries when the same id was asked both ways (a space acting as itself, an organization as actor and as resource).
func (d BootDocument) Actor(id uuid.UUID) *NodeHeader {
	header := d[id]
	if header == nil || header.Details.IsActor {
		return header
	}
	return header.Details.ActorFace
}

type NodeHeader struct {
	ValueFields   map[string]bool `json:"-"`
	QueryPosition *int64          `json:"-"`
	Document      *DocumentFace
	Template      *TemplateFace
	StageDefaults map[uuid.UUID]uuid.UUID
	Post          *PostDocument
	PostExtras    *PostDocument
	ResponsePages map[string]*PostPage `json:"-"`
	OwnIdentity   bool
	ChildIDs      []uuid.UUID
	ID            uuid.UUID
	Type          string
	ParentID      *uuid.UUID
	Handle        *string
	CreatedAt     time.Time
	DisplayName   *string
	Tagline       *string
	Description   *string
	Privileges    []string
	Kind          *string
	Status        *string
	Pinned        *bool
	Archived      bool `json:"-"` // its archived fact (a forum category the forum no longer lists)
	Promote       *bool
	Listed        *bool   `json:"-"` // the discovery pair of an agent, pack or hub (013 R4), where its field tier allows
	Discovery     *string `json:"-"`
	SortOrder     *int32
	Tags          []string
	Details       NodeDetails
	// Populated by loadSpaceExtras after headers are loaded.
	SpaceEntitlements    []SpaceEntitlement
	SpacePlanAssignments []SpacePlanAssignment
	HeaderOnly           bool
	URLParts             []string
	URLRoot              bool

	TemplateDocuments []TemplateDocument
}

type NodeDetails struct {
	PollBallots                 *PollBallots
	HubSelection                *CatalogueSelection
	CanJoinActor, CanApplyActor bool
	// Ref is how the page reached the face: its own page, a row beneath it, an actor, or the chain of ancestors above it.
	Ref                string                `json:"-"`
	SelectedReferences map[string]*uuid.UUID `json:"-"` // nil value is a projected but masked identity
	PageMembership     *PageMembership       `json:"-"`
	// ActorFace is the id's actor face when the page read it as a node and as an actor (BootDocument.Actor)
	ActorFace *NodeHeader `json:"-"`
	// AccountRead marks a root actor whose root read the accounts (D0 step 2); Account is its account, nil when unreadable
	AccountRead          bool              `json:"-"`
	Account              *ViewerAccount    `json:"-"`
	RouteAncestors       []uuid.UUID       `json:"routeAncestors"`
	RouteClosestReadable []uuid.UUID       `json:"routeClosestReadable"`
	RouteSpaceID         *uuid.UUID        `json:"routeSpaceID"`
	RouteHomepageID      *uuid.UUID        `json:"routeHomepageID"`
	Depth                *int              `json:"depth"`
	HomeSpaceID          *uuid.UUID        `json:"homeSpaceID"`
	UndeclaredFields     []string          `json:"-"` // selected attribute fields without a read declaration
	ValueFields          map[string]bool   `json:"-"`
	ParkedFrom           string            `json:"parkedFrom"`
	ChildrenFirst        *int              `json:"childrenFirst"`
	OwnIdentity          bool              `json:"ownIdentity"`
	HandlePolicy         string            `json:"handlePolicy"`
	BootSupported        bool              `json:"bootSupported"`
	RequiresProfile      bool              `json:"requiresProfile"`
	HostAccountOwner     bool              `json:"hostAccountOwner"`
	IsActor              bool              `json:"isActor"`
	ReadFieldPrivileges  map[string]string `json:"readFieldPrivileges"`
	ReadMetaFields       []string          `json:"readMetaFields"`
	Audience             string            `json:"audience"`
	IsContentPublic      bool              `json:"isContentPublic"`
	VideoCallURL         *string           `json:"videoCallUrl"`
	Settings             map[string]any    `json:"settings"`
	Guidelines           any               `json:"guidelines"`
	ApplicationForm      any               `json:"applicationForm"`
	NotificationPrefs    map[string]any    `json:"notificationPrefs"`
	TemplateKind         *string           `json:"templateKind"`
	BodyID               *uuid.UUID        `json:"bodyId"`     // a template's body, its one direct child space
	ProviderID           *uuid.UUID        `json:"providerId"` // a pack template's provider, its pack's hosting account owner
	ContentKind          *string           `json:"contentKind"`
	ResponseKind         *string           `json:"responseKind"`
	ResponsePolicy       any               `json:"responsePolicy"`
	ResponseDefaults     any               `json:"responseDefaults"`
	CommentsEnabled      *bool             `json:"commentsEnabled"`
	Links                []ActorLink       `json:"links"`
	Meta                 *Meta             `json:"meta"` // ReadMeta: the row's meta, typed by its type's declarations; nil when not requested
	ParentPostID         *uuid.UUID        `json:"parentPostId"`
	Content              any               `json:"-"`
	PostStatus           *string           `json:"postStatus"`
	PublishedAt          *time.Time        `json:"publishedAt"`
	UpdatedAt            *time.Time        `json:"updatedAt"`
	AvailableEvents      []string          `json:"availableEvents"`
	ResponseCount        *int              `json:"responseCount"`
	Room                 *NativeRoom       `json:"room"`
	Stage                *PostStage        `json:"stage"`  // a post's stage as the subtree reads it (name only)
	Stages               []PostStage       `json:"stages"` // a space's stages, its core.stage choices
	StagePolicy          *StagePolicy      `json:"-"`
	MemberCount          int               `json:"memberCount"`
	ActivityScore        *int              `json:"activityScore"`
	LastActivityAt       *time.Time        `json:"lastActivityAt"`     // a space's newest event its feed shows the reader, at any age
	LastParticipatedAt   *time.Time        `json:"lastParticipatedAt"` // a recent list's row: the actor's latest activity there
	Roles                []string          `json:"roles"`
	HostID               *uuid.UUID        `json:"hostId"`
	TemplateCount        *int              `json:"templateCount"` // a pack's templates the caller may READ
	LeadIDs              []uuid.UUID       `json:"leadIds"`
	Subdomain            *string           `json:"subdomain"`
	CuratedConfigured    bool              `json:"curatedConfigured"`
	Curated              []BootReference   `json:"curated"`
	AvatarLocatorID      *uuid.UUID        `json:"avatarLocatorId,omitempty"`
	Actor                *ActorDetails     `json:"actor"`
	PublicActor          *PublicActor      `json:"publicActor"`
	ReadFieldVerdicts    map[string]bool   `json:"readFieldVerdicts"`

	Storage           *UploadAuthorization `json:"-"`
	ViewerCredentials *ViewerCredentials   `json:"-"`
}

type StagePolicy struct {
	Min            int  `json:"min"`
	Max            *int `json:"max"`
	ProtectedFirst int  `json:"protected_first"`
}

// DecodeStagePolicy applies owner defaults, then schema defaults, to the stored stage-set settings.
func DecodeStagePolicy(schemas *kind.Schemas, settings, ownerDefaults json.RawMessage) (StagePolicy, error) {
	var policy StagePolicy
	var values map[string]json.RawMessage
	if err := json.Unmarshal(ownerDefaults, &values); err != nil {
		return policy, err
	}
	if err := json.Unmarshal(settings, &values); err != nil {
		return policy, err
	}
	merged, err := json.Marshal(values)
	if err != nil {
		return policy, err
	}
	normalized, err := schemas.Normalize("attribute_type_settings", "core/stage", merged)
	if err != nil {
		return policy, err
	}
	if err := json.Unmarshal(normalized, &policy); err != nil {
		return policy, err
	}
	if policy.Max != nil && *policy.Max < policy.Min {
		return policy, domain.ErrInvalid
	}
	return policy, nil
}

type BootReference struct {
	TargetID  uuid.UUID `json:"targetId"`
	Role      string    `json:"role"`
	SortOrder int       `json:"sortOrder"`
}

// ActorDetails carries the full actor profile projection, computed only
// when the request selects an actor-detail field (BootFields.Actor); nil otherwise.
type ActorDetails struct {
	Identity     *ActorIdentity `json:"identity"`
	Skills       []string       `json:"skills"`
	Keywords     []string       `json:"keywords"`
	Capabilities []string       `json:"capabilities"`
	Links        []ActorLink    `json:"links"`
}

// ActorIdentity is the user OR organization row, discriminated by Kind.
type ActorIdentity struct {
	Kind         string  `json:"kind"`
	FirstName    *string `json:"firstName"`
	LastName     *string `json:"lastName"`
	Email        *string `json:"email"`
	Phone        *string `json:"phone"`
	LegalName    *string `json:"legalName"`
	Domain       *string `json:"domain"`
	Website      *string `json:"website"`
	ContactEmail *string `json:"contactEmail"`
	Verification *string `json:"verification"`
}

type ActorLink struct {
	ID          uuid.UUID      `json:"id"`
	Role        string         `json:"role"`
	URI         string         `json:"uri"`
	Title       *string        `json:"title"`
	Description *string        `json:"description"`
	SortOrder   int            `json:"sortOrder"`
	File        *ActorLinkFile `json:"file"`
}

type ActorLinkFile struct {
	ID   uuid.UUID `json:"id"`
	Mime string    `json:"mime"`
	Size int64     `json:"size"`
}

func (n *NodeHeader) Has(privilege string) bool {
	return n != nil && slices.Contains(n.Privileges, privilege)
}

type BootRepository interface {
	ReadScope
	userCredentialReader
	ReadAgentKnowledge(context.Context, uuid.UUID) (AgentKnowledge, error)
	ReadAgentProfile(context.Context, uuid.UUID, bool, bool, bool) (PublicAgent, error)
	Credentials() credential.Repository
	ReadAgentPersona(context.Context, uuid.UUID) (AgentPersona, error)
	ReadTemplates(context.Context, TemplateQuery) (*TemplateSet, error)
	ReadLibraryCatalogue(context.Context, LibraryCatalogueQuery) (int, []LibraryItem, bool, error)
	// BatchSpaceEntitlements loads space_entitlements for a set of space IDs in one query.
	BatchSpaceEntitlements(context.Context, []uuid.UUID) (map[uuid.UUID][]SpaceEntitlement, error)
	// BatchSpacePlanAssignments loads plan_assignment rows for a set of space IDs in one query.
	BatchSpacePlanAssignments(context.Context, []uuid.UUID) (map[uuid.UUID][]SpacePlanAssignment, error)
	PlatformFieldReader
}

// PlatformRow is one row of an actor field declared at the platform: a listed space, the actor's live roles there and
// when it first joined.
type PlatformRow struct {
	Target   uuid.UUID  `json:"target"`
	Roles    []string   `json:"roles"`
	JoinedAt *time.Time `json:"joinedAt"`
}

// PlatformSelection is what a root asks of its actors' relation fields: their names, the relation fields
// selected on the actors they list (riding the same statement), and the selection of the listed spaces and actor faces.
type PlatformSelection struct {
	Fields, TargetFields []string
	AccountFields        []string // the relation fields whose listed faces select Actor.account
	Targets              SpaceSelection
}

type PlatformField struct {
	Allowed bool
	Rows    []PlatformRow
	Values  []string // a detail field's values
	Count   int
}

// ActorDetailFields are the actor detail fields the relation statement reads as values under their declared
// privileges (the relation fields' statement, no page column), by their GraphQL names.
var ActorDetailFields = []string{"legalName", "domain", "website", "contactEmail", "verification", "capabilities", "assistantCapabilities"}

// detailReadFields names the declared read field of a detail field whose GraphQL name differs: the user's enabled
// assistant capabilities are the read field assistant_capabilities, as the label set core.assistant_capabilities.
var detailReadFields = map[string]string{"assistantCapabilities": "assistant_capabilities"}

// DetailReadField is the declared read field a selected detail field asks of the relation statement.
func DetailReadField(name string) string {
	if field, ok := detailReadFields[name]; ok {
		return field
	}
	return name
}

// PlatformFieldReader reads, per actor, its relation fields under their declared verdicts, with the targets they list.
// PlatformFieldReader reads D0's per-root rows: the actors' relation rows (step 1), their accounts (step 2) with the plan
// assignments a path selects (step 4), and in one batch the plans a path selects of an account read before it.
type PlatformFieldReader interface {
	ReadActorPlatformFields(ctx context.Context, actors []uuid.UUID, fields, targetFields []string) (map[uuid.UUID]map[string]*PlatformField, error)
	ReadActorAccounts(ctx context.Context, actors, hosted, plans []uuid.UUID, details bool) (map[uuid.UUID]*ViewerAccount, error)
	BatchSpacePlanAssignments(context.Context, []uuid.UUID) (map[uuid.UUID][]SpacePlanAssignment, error)
}

func (p *PublicActor) set(name string, field *PlatformField) []uuid.UUID {
	targets := make([]uuid.UUID, 0, len(field.Rows))
	for _, row := range field.Rows {
		targets = append(targets, row.Target)
		switch name {
		case "memberships":
			p.Memberships = append(p.Memberships, ActorMembership{Space: row.Target, Roles: row.Roles, JoinedAt: row.JoinedAt})
		case "organizations":
			p.Organizations = append(p.Organizations, ActorOrganization{Organization: row.Target, Roles: row.Roles})
		}
	}
	listed := targets
	if !field.Allowed {
		listed = nil
	}
	switch name {
	case "spacesLed":
		p.SpacesLed = targets
	case "spacesMemberOf":
		p.SpacesMemberOf = targets
	case "associates", "admins", "owners":
		fields := map[string]*[]uuid.UUID{"associates": &p.Associates, "admins": &p.Admins, "owners": &p.Owners}
		*fields[name] = listed
	case "associateCount":
		if field.Allowed {
			p.AssociateCount = &field.Count
		}
		return nil // An aggregate selects no associate faces.
	case "hosted": // each row's role is its kind; null when refused
		if field.Allowed {
			p.Hosted = &ViewerHosted{}
			lists := map[string]*[]uuid.UUID{"space": &p.Hosted.Spaces, "agent": &p.Hosted.Agents, "innovation_pack": &p.Hosted.Packs, "innovation_hub": &p.Hosted.Homepages}
			for _, row := range field.Rows {
				*lists[row.Roles[0]] = append(*lists[row.Roles[0]], row.Target)
			}
		}
	default: // a detail field: its values, absent when refused
		if field.Allowed {
			if p.Values == nil {
				p.Values = map[string][]string{}
			}
			p.Values[name] = field.Values
		}
	}
	return targets
}

// relationQuery is D0 step 1 for a root keyed by actor ids: their relation rows in one statement whatever their type,
// and the root's one face page widened by the spaces and actors they list; it returns the listed actors
// whose relation field selects their account (D0 step 2's relation owners).
func relationQuery(ctx context.Context, platform PlatformFieldReader, query *SubtreeQuery, selection *PlatformSelection) (map[uuid.UUID]*PublicActor, []uuid.UUID, error) {
	if selection == nil || len(query.Actors) == 0 {
		return nil, nil, nil
	}
	// each relation field under its own verdict (a refused non-null list answers [], a refused nullable one null)
	read, err := platform.ReadActorPlatformFields(ctx, query.Actors, selection.Fields, selection.TargetFields)
	if err != nil {
		return nil, nil, err
	}
	public, spaces, listed, owners := map[uuid.UUID]*PublicActor{}, []uuid.UUID{}, []uuid.UUID{}, []uuid.UUID{}
	for _, actor := range query.Actors { // every root actor was read, a type declaring none of the fields included
		public[actor] = &PublicActor{}
	}
	for actor, fields := range read {
		if public[actor] == nil {
			public[actor] = &PublicActor{}
		}
		for name, field := range fields {
			targets := public[actor].set(name, field)
			if h := public[actor].Hosted; name == "hosted" && h != nil { // the hosted items join the page by id, its agents as faces
				spaces = append(append(append(spaces, h.Spaces...), h.Packs...), h.Homepages...)
				listed = append(listed, h.Agents...)
				continue
			}
			if name == "memberships" || name == "spacesLed" || name == "spacesMemberOf" {
				spaces = append(spaces, targets...)
				continue
			}
			listed = append(listed, targets...)
			if slices.Contains(selection.AccountFields, name) && slices.Contains(query.Actors, actor) { // a root's relation
				owners = append(owners, targets...)
			}
		}
	}
	query.IDs, query.Actors = append(slices.Clip(query.IDs), spaces...), append(slices.Clip(query.Actors), listed...)
	targets := MergeSelections(query.Selection, selection.Targets)
	query.Selection.Fields, query.Selection.Facets, query.Selection.Parents = targets.Fields, targets.Facets, targets.Parents
	query.Selection.ActorFields, query.Selection.ActorFacets, query.Selection.Can = targets.ActorFields, targets.ActorFacets, targets.Can
	// the listed spaces' actor fields and their accounts as the targets select them (Space.host, leads)
	query.Selection.Host, query.Selection.Leads, query.Selection.ReferencePaths = targets.Host, targets.Leads, targets.ReferencePaths
	query.Selection.HubCurated = targets.HubCurated
	query.Selection.OwnerAccounts = targets.OwnerAccounts
	return public, owners, nil
}

// forumListRows bounds a forum document's unpaginated lists far beyond any forum; past it the read is refused, never cut.
const forumListRows = 1 << 20

// accountRows is D0 step 2, one schedule per root before its one face page: one statement for
// the accounts of the root's actors whose face selects Actor.account and of the relation batch's targets whose faces do;
// their hosted ids join the root's page under the merged selection.
func accountRows(ctx context.Context, rows PlatformFieldReader, roots, targets []uuid.UUID, query *SubtreeQuery, selection SpaceSelection) (*accountReads, error) {
	reads := &accountReads{}
	reads.demand(roots, selection) // the root's faces: Actor.account, Viewer.actor and Viewer.account, aliases, host fields
	if p := selection.PlatformFields; p != nil {
		reads.demand(targets, p.Targets) // the actors the relation batch listed
	}
	if reads.hosted != nil { // the page faces what hosted selects
		query.Selection.MergeFaces(*reads.hosted)
	}
	return reads, reads.read(ctx, rows, query)
}

// accountReads is D0 step 2's one collector: every owner whose account any path selects with the union of what the
// paths select of it, nothing subtracted or overwritten, and each owner's account row read once (nil: none readable).
type accountReads struct {
	requested map[uuid.UUID]struct{ plans, host, details, hosted bool }
	accounts  map[uuid.UUID]*ViewerAccount
	carried   map[uuid.UUID]struct{ details, hosted, plans bool } // what each owner's fetched row holds; a row none may read holds all
	hosted    *SpaceSelection                                     // what the paths select of hosted
	idOnly    []uuid.UUID                                         // owners whose account's id alone is selected, demanded after the page where unanswered
	late      SubtreeQuery                                        // the hosted rows and hosts the accounts read after the page name, faced by the next round's shared read
}

func (r *accountReads) demand(owners []uuid.UUID, selection SpaceSelection) {
	if selection.AccountID && !selection.Account {
		r.idOnly = append(r.idOnly, owners...)
	}
	if selection.Account {
		r.hosted = MergeOptional(r.hosted, selection.Hosted)
		for _, id := range owners {
			r.want(id, selection)
		}
	}
}

func (r *accountReads) want(id uuid.UUID, selection SpaceSelection) {
	if r.requested == nil {
		r.requested = make(map[uuid.UUID]struct{ plans, host, details, hosted bool })
		r.accounts = make(map[uuid.UUID]*ViewerAccount)
		r.carried = make(map[uuid.UUID]struct{ details, hosted, plans bool })
	}
	wanted := r.requested[id]
	if account := r.accounts[id]; selection.AccountHost && !wanted.host && account != nil && account.HostID != nil { // read without its host
		r.late.Actors = append(r.late.Actors, *account.HostID)
	}
	wanted.plans = wanted.plans || selection.AccountPlans
	wanted.host = wanted.host || selection.AccountHost
	wanted.details = wanted.details || selection.AccountDetails
	wanted.hosted = wanted.hosted || selection.Hosted != nil
	r.requested[id] = wanted
}

// read fetches, in one statement, the demanded owners' rows not yet read and the rows read without the hosted a later path
// selects, with hosted when any path selects it: before the page (query) its ids join the page, after it they wait in late
// for one shared face read.
func (r *accountReads) read(ctx context.Context, rows PlatformFieldReader, query *SubtreeQuery) error {
	missing := r.unread()
	if len(missing) == 0 {
		return nil
	}
	var hosted, plans []uuid.UUID // the owners a path selects hosted (plans) of and whose row lacks it: a co-read owner reads none
	for _, id := range missing {
		if r.requested[id].hosted && !r.carried[id].hosted {
			hosted = append(hosted, id)
		}
		if r.requested[id].plans && !r.carried[id].plans {
			plans = append(plans, id)
		}
	}
	// A pre-page read can serve later paths of these same accounts. Plans come with the details they are one of.
	details := query != nil || len(plans) != 0 || slices.ContainsFunc(missing, func(id uuid.UUID) bool { return r.requested[id].details && !r.carried[id].details })
	accounts, err := rows.ReadActorAccounts(ctx, missing, hosted, plans, details)
	if err == nil {
		r.record(missing, accounts, hosted, plans, details, query)
	}
	return err
}

// unread is the demanded owners whose rows are not read yet, or lack the hosted or the details a path selects:
// deduplication is the row fetch's alone, never a demand's.
func (r *accountReads) unread() []uuid.UUID {
	var missing []uuid.UUID
	for id, wanted := range r.requested {
		if got, read := r.carried[id]; !read || wanted.hosted && !got.hosted || wanted.details && !got.details {
			missing = append(missing, id)
		}
	}
	return missing
}

// record keeps each fetched owner's row (nil: none readable), completing a row read before with the hosted and the
// details this read carries, and queues the ids a row brings first: its hosted, before the page on the page's query, after
// it on late, and on its first read its host.
func (r *accountReads) record(missing []uuid.UUID, accounts map[uuid.UUID]*ViewerAccount, hosted, plans []uuid.UUID, details bool, query *SubtreeQuery) {
	ids := &r.late
	if query != nil { // clipped: an append never writes into the caller's arrays
		ids, query.IDs, query.Actors = query, slices.Clip(query.IDs), slices.Clip(query.Actors)
	}
	for _, id := range missing {
		account, before := accounts[id], r.accounts[id]
		got, again := r.carried[id]
		withHosted, withPlans := slices.Contains(hosted, id), slices.Contains(plans, id)
		switch {
		case account == nil: // none readable, or a refused re-read keeping the row read first: nothing to complete
			r.accounts[id], r.carried[id] = before, struct{ details, hosted, plans bool }{true, true, true}
			continue
		case again && details:
			account = completed(before, account, withHosted, withPlans)
		case again: // read again for hosted alone (a refused hosted holds nil slices)
			before.Hosted, account = account.Hosted, before
		default:
			r.accounts[id] = account
		}
		r.carried[id] = struct{ details, hosted, plans bool }{got.details || details, got.hosted || withHosted, got.plans || withPlans}
		if withHosted {
			ids.IDs = append(append(append(ids.IDs, account.Hosted.Spaces...), account.Hosted.Packs...), account.Hosted.Homepages...)
			ids.Actors = append(ids.Actors, account.Hosted.Agents...)
		}
		if !again && r.requested[id].host && account.HostID != nil && *account.HostID != id {
			ids.Actors = append(ids.Actors, *account.HostID)
		}
	}
}

// completed is the row read before, taking a later read's whole row and keeping the hosted and plans that read lacks.
func completed(before, account *ViewerAccount, withHosted, withPlans bool) *ViewerAccount {
	kept, keptPlans := before.Hosted, before.Assignments
	if *before = *account; !withHosted {
		before.Hosted = kept
	}
	if !withPlans {
		before.Assignments = keptPlans
	}
	return before
}

// place finishes D0 step 2 after the page, for the page and then each round of late rows: each round's actor-field demands
// join the collector once its faces are read, its unread owners are one more statement; the rounds
// end when the accounts read name no unfaced row or past the depth hosted nests in the query, which bounds them, never the
// data; a selected plan rides its account's read (step 4), those a path selects of a row already read are one batch, and
// each account goes on its face.
func (r *accountReads) place(ctx context.Context, rows PlatformFieldReader, headers BootDocument, selection SpaceSelection, load lateFaces) error {
	r.referenced(headers, r.idOnly, SpaceSelection{})
	for late, round := (SubtreeQuery{}), 0; ; round++ {
		if err := r.faceAndRead(ctx, rows, headers, selection, load, late); err != nil {
			return err
		}
		nested := 0 // the late rows of round k answer the query only while hosted nests k deep below the first accounts
		if r.hosted != nil {
			nested = r.hosted.HostedDepth
		}
		if late = r.lateRows(headers, selection); len(late.IDs)+len(late.Actors) == 0 || round > nested {
			break
		}
	}
	if planned := r.planned(); len(planned) > 0 { // plans a path selects after their row was read, as one batch
		assigned, err := rows.BatchSpacePlanAssignments(ctx, slices.Collect(maps.Keys(planned)))
		if err != nil {
			return err
		}
		for id, accounts := range planned {
			for _, account := range accounts {
				account.Assignments = orEmptyPA(assigned[id])
			}
		}
	}
	r.placeOn(headers)
	return nil
}

// faceAndRead reads rows, then the hosts the document's packs and hubs name, as the root reads its page, and the accounts
// their actor fields demand that are still unread.
func (r *accountReads) faceAndRead(ctx context.Context, rows PlatformFieldReader, headers BootDocument, selection SpaceSelection, load lateFaces, late SubtreeQuery) error {
	if err := faceInto(ctx, headers, late, load); err != nil {
		return err
	}
	hosts := SubtreeQuery{Actors: catalogueHosts(headers, selection), Selection: SpaceSelection{ActorFields: selection.ActorFields, ActorFacets: selection.ActorFacets}}
	if err := faceInto(ctx, headers, hosts, load); err != nil {
		return err
	}
	r.fromPage(headers, selection.OwnerAccounts)
	return r.read(ctx, rows, nil)
}

// faceInto reads query's rows with the root's face loader into the document, which keeps the rows it already holds.
func faceInto(ctx context.Context, headers BootDocument, query SubtreeQuery, load lateFaces) error {
	if len(query.IDs)+len(query.Actors) == 0 {
		return nil
	}
	late, err := load(ctx, query)
	for id, header := range late {
		if headers[id] == nil || header.Details.IsActor && headers.Actor(id) == nil {
			headers.Place(id, header)
		}
	}
	return err
}

// lateRows takes the hosts and hosted rows the accounts read since the last round name that the document does not hold:
// read as the root reads its page, in its read scope, each answers every selected field as it would on the page.
func (r *accountReads) lateRows(headers BootDocument, selection SpaceSelection) SubtreeQuery {
	query := SubtreeQuery{Selection: SpaceSelection{ActorFields: selection.ActorFields, ActorFacets: selection.ActorFacets}}
	if r.hosted != nil {
		query.Selection = MergeSelections(query.Selection, *r.hosted)
	}
	ids, actors := map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
	for _, id := range r.late.IDs {
		ids[id] = headers[id] == nil
	}
	for _, id := range r.late.Actors {
		actors[id] = headers.Actor(id) == nil
	}
	r.late = SubtreeQuery{}
	for id, absent := range ids {
		if absent {
			query.IDs = append(query.IDs, id)
		}
	}
	for id, absent := range actors {
		if absent {
			query.Actors = append(query.Actors, id)
		}
	}
	return query
}

// lateFaces reads the faces a root's late rows name as the root reads its own page.
type lateFaces func(context.Context, SubtreeQuery) (BootDocument, error)

// fromPage adds each actor field's demand on the faces it references on the page (its header column).
func (r *accountReads) fromPage(headers BootDocument, owners map[string]*SpaceSelection) {
	for _, header := range headers {
		for field, s := range owners {
			r.referenced(headers, header.actorReferences(field), *s)
		}
	}
}

// referenced demands the accounts of the faces whose account field they may read; the id alone is the page's declared
// reference where there is one.
func (r *accountReads) referenced(headers BootDocument, ids []uuid.UUID, s SpaceSelection) {
	for _, id := range ids {
		if face := headers.face(id); face != nil && face.CanReadField("account") {
			if _, answered := face.Details.SelectedReferences["account"]; s.Account || !answered {
				r.hosted = MergeOptional(r.hosted, s.Hosted)
				r.want(id, s)
			}
		}
	}
}

// planned is the owners' rows, by account id, whose readable plan assignments a path selects that their row was read
// without: owners sharing an account (its agents, an organization and its agent) each hold their own row.
func (r *accountReads) planned() map[uuid.UUID][]*ViewerAccount {
	planned := map[uuid.UUID][]*ViewerAccount{}
	for id, wanted := range r.requested {
		if account := r.accounts[id]; account != nil && wanted.plans && !r.carried[id].plans && account.AssignmentsAllowed {
			planned[account.ID] = append(planned[account.ID], account)
		}
	}
	return planned
}

// placeOn puts every demanded owner's account (nil: none readable) on its face.
func (r *accountReads) placeOn(headers BootDocument) {
	for id := range r.requested {
		if face := headers.face(id); face != nil {
			face.Details.AccountRead, face.Details.Account = true, r.accounts[id]
		}
	}
}

// face is id's actor face, or its page row when the page listed the actor itself (a subtree's organizations).
func (d BootDocument) face(id uuid.UUID) *NodeHeader {
	if face := d.Actor(id); face != nil {
		return face
	}
	return d[id]
}

// actorReferences is the actor ids a header's actor field names, the column the field's resolver reads.
func (n *NodeHeader) actorReferences(field string) []uuid.UUID {
	d := n.Details
	id := d.SelectedReferences[field] // Post.author, publishedBy: the declared reference
	if field == "host" {
		id = d.HostID
	}
	if id != nil {
		return []uuid.UUID{*id}
	}
	if field == "createdBy" {
		if n.Document != nil && n.Document.CreatedBy != nil {
			return []uuid.UUID{*n.Document.CreatedBy}
		}
		if d.PageMembership != nil && d.PageMembership.Request != nil {
			return []uuid.UUID{d.PageMembership.Request.CreatedBy}
		}
	}
	if field == "leads" {
		return d.LeadIDs
	}
	if field == "curated" {
		ids := make([]uuid.UUID, len(d.Curated))
		for i, entry := range d.Curated {
			ids[i] = entry.TargetID
		}
		return ids
	}
	return nil
}

func placeRelations(headers BootDocument, public map[uuid.UUID]*PublicActor) {
	for id, p := range public {
		if face := headers.Actor(id); face != nil {
			face.Details.PublicActor = p
		}
	}
}

type BootService struct {
	Reader     *SubtreeService
	Documents  *DocumentService
	Posts      *PostService
	Repository BootRepository
	Domain     string
}

type BootResolution struct {
	MatchedPrefix   *string
	Remainder       []string
	State           string
	Node            *NodeHeader
	Ancestors       []*NodeHeader
	ClosestReadable *NodeHeader
	Space           *NodeHeader
	Homepage        *NodeHeader
	Headers         map[uuid.UUID]*NodeHeader
}

// ActorFaceFields are the Actor fields an actor face answers; for account the face carries the field's verdict and
// Actor.account reads the account itself; the viewer's memberships are read under their own verdict.
var ActorFaceFields = []string{"id", "entityType", "actorType", "handle", "url", "about", "displayName", "tagline", "description", "facets", "tags", "settings", "notificationPrefs", "account", "apiKeys", "firstName", "lastName", "email", "phone", "location", "memberships", "skills", "keywords", "listed", "searchVisibility",
	"privileges", "join", "apply", "message", "read", "update", "delete", "invite", "membership", "membership.status", "applicationForm", "promote", "knowledgeKind", "knowledge",
	"engine", "knowledgeContentsVisible", "knowledgeDescription", "modelCard", "config",
	// the relation fields, each read by its root's one relation statement
	"organizations", "associateCount", "associates", "admins", "owners", "spacesLed", "spacesMemberOf", "hosted",
	"legalName", "domain", "website", "contactEmail", "verification", "capabilities", "assistantCapabilities"}

// CheckActorFace checks a face's concrete-type fields: beyond the face is the reader-2 placeholder, undeclared refuses.
func CheckActorFace(n *NodeHeader, fields []string) error {
	if n == nil || !n.Details.IsActor {
		return nil
	}
	for _, field := range fields {
		switch {
		case (field == "links" || field == "links.file") && n.Details.Meta != nil && n.Details.Meta.Links != nil:
			// The shared metadata read already checked the declared field and role tiers.
		case n.Details.ViewerCredentials != nil && isUserCredentialField(field):
			// The point read carries the credential projection and its field verdicts.
		case !slices.Contains(ActorFaceFields, field):
			return &RemovedReadPathError{Site: "reader-2", Refusal: domain.ErrUnavailable}
		case slices.Contains(ActorDetailFields, field) && n.Details.PublicActor == nil: // no relation read covered this face
			return &RemovedReadPathError{Site: "actor-relations", Refusal: domain.ErrUnavailable}
		case slices.Contains(n.Details.UndeclaredFields, field):
			return fmt.Errorf("actor attribute declaration unavailable: %w", domain.ErrUnavailable)
		}
	}
	return nil
}

// Node reads a page node (every type declaring its face fields; a post too) or an actor face at
// depth 0: a hidden or unknown node is null; the caller checks an actor face's fields (CheckActorFace).
func (s *BootService) Node(ctx context.Context, id uuid.UUID, selection SpaceSelection) (*NodeHeader, map[uuid.UUID]*NodeHeader, error) {
	return s.node(ctx, id, selection, nil)
}

func (s *BootService) node(ctx context.Context, id uuid.UUID, selection SpaceSelection, hub *hubPageDetails) (*NodeHeader, map[uuid.UUID]*NodeHeader, error) {
	if s.Reader == nil {
		return nil, nil, domain.ErrUnavailable
	}
	var page *SubtreePage
	var point *NodeHeader
	err := s.Reader.Repository.WithReadScope(ctx, func(ctx context.Context) error { // the node and its relations in one session
		// D0: the relation rows first, so the node's one page faces the node and everything they list; the page admits
		// every listed id (first), and a node that is no actor reads no rows
		relations := SubtreeQuery{Actors: []uuid.UUID{id}, Selection: selection}
		public, listed, err := relationQuery(ctx, s.Repository, &relations, selection.PlatformFields)
		if err != nil {
			return err
		}
		accounts, err := accountRows(ctx, s.Repository, []uuid.UUID{id}, listed, &relations, selection)
		if err != nil {
			return err
		}
		query := SubtreeQuery{Root: id, IncludeRoot: true, Selection: relations.Selection, IDs: relations.IDs}
		if len(selection.ChildDepths) > 0 { // the document selects a forum's lists
			query.ListFirst = forumListRows
		}
		if len(relations.Actors) > 1 {
			query.Actors = relations.Actors[1:]
		}
		if hub != nil {
			nodes, actors := hubTargets(hub.rows)
			query.IDs = append(query.IDs, nodes...)
			query.Actors = append(query.Actors, actors...)
			query.hub = hub
		}
		// the walk is the node alone (depth 0) over a keyed set of listed ids, their number the statement's bound; a node of a
		// type whose lists the document selects walks them instead, complete to ListFirst, unpaginated (010 R42, R45)
		if page, err = s.Reader.page(ctx, query, max(1, len(query.IDs)), subtreeScope(ctx, query), nil, accounts); err == nil && page != nil {
			if page.HasNext && query.bound(page.Headers, 0) > 0 { // walked lists are complete or refused, never cut
				return fmt.Errorf("forum lists of %s hold more than forumListRows = %d rows: %w", id, forumListRows, domain.ErrUnavailable)
			}
			placeRelations(page.Headers, public)
			point, err = page.Headers[id].withUserCredentials(ctx, selection.UserCredentialFields, s.Repository)
			if err == nil {
				err = s.readAgentDetails(ctx, point, page.Headers, selection)
			}
		}
		return err
	})
	if err != nil || page == nil || len(page.Rows) == 0 {
		return nil, nil, err // a hidden or unknown node is null
	}
	return point, page.Headers, nil
}

func bootAddress(raw, domainName string) ([]string, string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https" || u.User != nil {
		return nil, "", domain.ErrInvalid
	}
	host := strings.ToLower(u.Hostname())
	base := strings.ToLower(strings.Split(domainName, ":")[0])
	if host == base {
		host = ""
	} else if base != "" && strings.HasSuffix(host, "."+base) {
		host = strings.TrimSuffix(host, "."+base)
	}
	path := strings.Trim(u.Path, "/")
	handles := []string{}
	if path != "" {
		handles = strings.Split(path, "/")
	}
	for _, h := range handles {
		if h == "" || h == "." || h == ".." {
			return nil, "", domain.ErrInvalid
		}
	}
	return handles, host, nil
}

// URL assembles already projected static grammar parts; unsupported structural parents have no URL.
func (n *NodeHeader) URL(headers map[uuid.UUID]*NodeHeader) *string {
	parts := [][]string{}
	for current := n; current != nil; {
		if len(current.URLParts) == 0 {
			return nil
		}
		parts = append(parts, current.URLParts)
		if current.URLRoot {
			segments := []string{}
			for i := len(parts) - 1; i >= 0; i-- {
				for _, part := range parts[i] {
					segments = append(segments, url.PathEscape(part))
				}
			}
			value := "/" + strings.Join(segments, "/")
			return &value
		}
		if current.ParentID == nil || *current.ParentID == current.ID { // stop where parent_id = id
			return nil
		}
		current = headers[*current.ParentID]
	}
	return nil
}

func (n *NodeHeader) IsBootNode() bool {
	return n != nil && (n.Details.IsActor || n.Details.BootSupported)
}

// FaceVisible is the one predicate of existence disclosure for every consumer of a boot header: READ or
// READ_META (the declared face). A caller with neither privilege gets the answer for an id that does not exist, and only a
// caller with the face can be told FORBIDDEN by an operation that additionally needs READ.
func (n *NodeHeader) FaceVisible() bool {
	return n.Has("READ") || n.Has("READ_META")
}

// Masked reports a selected field whose declared tier refuses it; an unselected field is never masked.
func (n *NodeHeader) Masked(field string) bool {
	allowed, asked := n.Details.ReadFieldVerdicts[field]
	return asked && !allowed
}

// CanReadField decides one gated field of a node, for every kind alike. A field with a declared
// read_field_privileges entry needs exactly that privilege. A kind that declares read_meta_fields (spaces) serves
// its undeclared fields to READ, and the allowlisted ones to READ_META. For every other kind an undeclared field is
// denied, so a field gated by declaration stays gated when the declaration is absent: there is no READ fallback.
func (n *NodeHeader) CanReadField(field string) bool {
	if allowed, declared := n.Details.ReadFieldVerdicts[field]; declared {
		return allowed
	}
	full, meta := n.Details.ReadFieldTiers(field)
	return full != "" && n.Has(full) || meta != "" && n.Has(meta)
}

// ReadFieldTiers selects the declared tier for a field before applying any
// verdicts. An empty first tier means the type does not expose the field.
func (d *NodeDetails) ReadFieldTiers(field string) (full, meta string) {
	if privilege, declared := d.ReadFieldPrivileges[field]; declared {
		return privilege, ""
	}
	if d.ReadMetaFields == nil {
		return "", ""
	}
	if slices.Contains(d.ReadMetaFields, field) {
		return "READ", "READ_META"
	}
	return "READ", ""
}
