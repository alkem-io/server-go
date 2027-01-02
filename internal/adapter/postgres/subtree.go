package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

// spaceMapperFields supply a Space's handle and About name. The status field uses its own selected value.
var spaceMapperFields = []string{"handle", "displayName"}

const (
	actorSkillsLabel   = "skills"
	actorKeywordsLabel = "keywords"
)

func (s *Store) ReadSubtreePage(ctx context.Context, query app.SubtreeQuery, after *uuid.UUID, order *string, first int) (*app.SubtreeListing, error) {
	if query.Keyed && len(query.Handles) != 0 && routeFieldsOnly(query.Selection) {
		return s.readRouteResolution(ctx, query)
	}
	if viewerFaceQuery(query, after, app.VerdictActor(ctx)) {
		return s.readViewerFace(ctx, query.Selection)
	}
	navigation := spaceNavigationOnly(query)
	if query.Root == entity.PlatformID && slices.Equal(query.Types, []string{"space"}) && !slices.Contains(query.StopAt, "tombstones") {
		// Live platform space walks skip the branch that holds deleted spaces.
		query.StopAt = append(slices.Clone(query.StopAt), "tombstones")
	}
	if navigation {
		return s.readSpaceNavigation(ctx, query, after, first)
	}
	if after == nil && order == nil && first == 1 && forumPageOnly(query) {
		return s.readForumPage(ctx, query)
	}
	return s.readFullPage(ctx, query, after, order, first)
}

func (s *Store) readFullPage(ctx context.Context, query app.SubtreeQuery, after *uuid.UUID, order *string, first int) (*app.SubtreeListing, error) {
	params, fields := s.fullPageParams(&query, after, order, first)
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (*app.SubtreeListing, error) {
		membership, err := pageMembershipRows(ctx, bound, query, &params)
		if err != nil {
			return nil, err
		}
		var rows []sqlc.ReadSubtreePageRow
		switch {
		case query.Keyed && cardFaces(params):
			var cards []sqlc.ReadCardFacesRow
			cards, err = bound.q.ReadCardFaces(ctx, cardFacesParams(params))
			rows = make([]sqlc.ReadSubtreePageRow, len(cards))
			for i, row := range cards {
				rows[i] = sqlc.ReadSubtreePageRow(row)
			}
		case query.Keyed:
			var keyed []sqlc.ReadKeyedFacesRow
			keyed, err = bound.q.ReadKeyedFaces(ctx, sqlc.ReadKeyedFacesParams(params))
			rows = make([]sqlc.ReadSubtreePageRow, len(keyed))
			for i, row := range keyed {
				rows[i] = sqlc.ReadSubtreePageRow(row)
			}
		case query.Root != uuid.Nil && query.Selection.PostFields.PollVoters && query.Selection.PostFields.Content:
			var polls []sqlc.ReadPollPageRow
			polls, err = bound.q.ReadPollPage(ctx, sqlc.ReadPollPageParams(params))
			rows = make([]sqlc.ReadSubtreePageRow, len(polls))
			for i, row := range polls {
				rows[i] = sqlc.ReadSubtreePageRow(row)
			}
		default:
			rows, err = bound.q.ReadSubtreePage(ctx, params)
		}
		if err != nil {
			return nil, fmt.Errorf("subtree page: %w", mapErr(err))
		}
		listing, err := s.decodeSubtreePage(rows, fields, query.Selection)
		if err != nil {
			return nil, err
		}
		membership.apply(listing.Headers)                       // the standing the page read before its statement: a point page's request, the actor faces
		registerStanding(ctx, listing.Headers, query.Selection) // the rest is read with the document's other faces, when its read scope ends
		return listing, readPageExtras(ctx, bound, listing.Headers, fields, query.Selection)
	})
}

// The card envelope: the fields, actor fields and capabilities the #419 card inbox selects (notificationCardsDocument).
var (
	cardFields      = []string{"about", "can", "content", "contentKind", "displayName", "docType", "engine", "facets", "handle", "id", "room", "url"}
	cardActorFields = []string{"id"}
	cardCan         = []string{"edit", "read"}
	noPageParams, _ = json.Marshal(sqlc.ReadSubtreePageParams{})
)

// cardFaces reports a keyed read inside the card envelope: its selection is within the card inbox's own lists and it sets
// no parameter beyond those a card read sets (its keys, row bound, selection and the registry's meta and reference
// declarations). ReadCardFaces is ReadKeyedFaces' template without the arms such a read cannot fill, so its plan is sized for
// a card page (#451); any other read, including one that sets a parameter or selects a field added later, stays on
// ReadKeyedFaces.
func cardFaces(p sqlc.ReadSubtreePageParams) bool {
	within := func(have, allowed []string) bool {
		return !slices.ContainsFunc(have, func(name string) bool { return !slices.Contains(allowed, name) })
	}
	if !within(p.Fields, cardFields) || !within(p.ActorFields, cardActorFields) || !within(p.Can, cardCan) {
		return false
	}
	rest := p
	rest.Ids, rest.First, rest.Fields, rest.ActorFields, rest.Can, rest.Parents, rest.CommentRooms = nil, 0, nil, nil, nil, false, false
	rest.ReferencePaths, rest.MetaTiers, rest.MetaChoiceTypes, rest.MetaLinkTiers = nil, nil, nil, nil
	rest.MetaSections, rest.MetaChoices, rest.MetaLinks, rest.MetaLinkFiles, rest.VideoCallBaseUrl = nil, nil, nil, nil, ""
	set, err := json.Marshal(rest)
	return err == nil && string(set) == string(noPageParams)
}

// cardFacesParams are a card read's parameters: the ones cardFaces lets a read inside the envelope set. Every other
// parameter of a card read is zero.
func cardFacesParams(p sqlc.ReadSubtreePageParams) sqlc.ReadCardFacesParams {
	return sqlc.ReadCardFacesParams{Fields: p.Fields, Can: p.Can, ActorFields: p.ActorFields, Parents: p.Parents,
		CommentRooms: p.CommentRooms, ReferencePaths: p.ReferencePaths, MetaTiers: p.MetaTiers, MetaChoiceTypes: p.MetaChoiceTypes,
		MetaLinkTiers: p.MetaLinkTiers, MetaSections: p.MetaSections, MetaChoices: p.MetaChoices, MetaLinks: p.MetaLinks, MetaLinkFiles: p.MetaLinkFiles,
		Ids: p.Ids, First: p.First}
}

func viewerFaceQuery(query app.SubtreeQuery, after *uuid.UUID, actor uuid.UUID) bool {
	return query.Viewer && query.Root == uuid.Nil && query.Handles == nil && query.List == nil && after == nil &&
		len(query.IDs) == 0 && len(query.Actors) == 1 && query.Actors[0] == actor && viewerFieldsOnly(query.Selection)
}

func (s *Store) fullPageParams(query *app.SubtreeQuery, after *uuid.UUID, order *string, first int) (sqlc.ReadSubtreePageParams, []string) {
	if query.Selection.PostFields.Content {
		core := "core"
		query.Selection.ProjectedFacets = append(slices.Clone(query.Selection.ProjectedFacets), app.FacetFilter{
			Namespace: &core, Names: []string{"poll_option", "form_answers"},
		})
		if s.meta != nil {
			query.Selection.ProjectedFacets = append(query.Selection.ProjectedFacets, s.meta.linkFacets["post"]...)
		}
	}
	if query.Selection.PostFields.Columns {
		core := "core"
		query.Selection.ProjectedFacets = append(slices.Clone(query.Selection.ProjectedFacets), app.FacetFilter{
			Namespace: &core, Names: []string{"stage"},
		})
	}
	fields := append(slices.Clone(query.Selection.FieldsWithFaceDependencies()), spaceMapperFields...)
	roomSummary := len(query.Selection.SummaryFields["room"]) != 0
	if room := query.Selection.CommentRoom; room != nil {
		fields = append(append(fields, "room"), room.Fields...)
		query.Selection.Can = slices.Concat(query.Selection.Can, room.Can)
		roomSummary = roomSummary || len(room.SummaryFields["room"]) != 0
	}
	metaFields, metaFacets := query.Selection.MetaSelection()
	if len(query.Selection.ProjectedFacets) != 0 {
		for _, field := range [...]string{"about", "facets"} {
			if !slices.Contains(fields, field) {
				fields = append(fields, field)
			}
		}
	}
	params := s.subtreePageParams(*query, fields, after, order, first)
	for _, name := range [...]string{actorSkillsLabel, actorKeywordsLabel} {
		if slices.Contains(query.Selection.ActorFields, name) {
			params.ProfileLabelNames = append(params.ProfileLabelNames, name)
		}
	}
	s.registry.bindPageReferenceSources(fields, &params)
	params.Leads, params.Actors, params.Ids = query.Selection.Leads, query.Actors, query.IDs
	params.CommentRooms = query.Selection.CommentRoom != nil
	params.RoomSummary = roomSummary
	postFields := query.Selection.PostFields
	params.SpacesContent = postFields.Spaces
	if postFields.Tasks {
		params.ChildOwnerKinds = []string{"task_board"}
		params.ChildFaces = postFields.TasksNeedHeaders()
	}
	if s.meta != nil { // a requested meta demands the tiers its definitions map, the set its scan holds them by
		params.MetaTiers, params.MetaChoiceTypes, params.MetaLinkTiers = s.meta.demand, s.meta.choiceTypes, s.meta.linkPolicy
		faces := s.meta.selectFacets(metaFields, metaFacets)
		params.BannerMeta, params.MetaSections, params.MetaChoices, params.MetaLinks = faces.banner, faces.sections, faces.choices, faces.links
		actors := s.meta.selectFacets(query.Selection.ActorFields, query.Selection.ActorFacets)
		params.ActorBannerMeta, params.ActorMetaSections, params.ActorMetaChoices, params.ActorMetaLinks = actors.banner, actors.sections, actors.choices, actors.links
		if !query.Selection.ShowsLinkFiles() { // a post content link without its file reads no file
			params.MetaLinkFiles = new(bool)
		}
	}
	return params, fields
}

func routeFieldsOnly(selection app.SpaceSelection) bool {
	return len(selection.Can) == 0 && len(selection.SummaryFields) == 0 && len(selection.ProjectedFacets) == 0 &&
		fieldsCovered(selection.Fields, "id", "__typename", "entityType", "actorType", "handle", "url", "kind", "status", "depth", "createdAt",
			"ancestors", "closestReadable", "space", "settings", "stages", "sortOrder", "about", "displayName", "tagline", "facets", "contentKind", "parentPost") &&
		fieldsCovered(selection.ActorFields, "id", "__typename", "entityType", "actorType", "handle", "url", "kind", "status", "depth", "createdAt") &&
		profileFacetsCovered(selection.Fields, selection.Facets, "avatar", "banner", "card")
}

func (s *Store) readRouteResolution(ctx context.Context, query app.SubtreeQuery) (*app.SubtreeListing, error) {
	selection := query.Selection
	fields := append(slices.Clone(selection.Fields), spaceMapperFields...)
	params := sqlc.ReadRouteResolutionParams{Handles: query.Handles, Fields: fields, ActorFields: selection.ActorFields, Parents: selection.Parents}
	if s.meta != nil {
		params.MetaTiers, params.MetaLinkTiers = s.meta.demand, s.meta.linkPolicy
		params.BannerMeta = s.meta.selectFacets(fields, selection.Facets).banner
	}
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (*app.SubtreeListing, error) {
		rows, err := bound.q.ReadRouteResolution(ctx, params)
		if err != nil {
			return nil, fmt.Errorf("route resolution: %w", mapErr(err))
		}
		listing := &app.SubtreeListing{Headers: make(app.BootDocument, len(rows))}
		for i := range rows {
			r := &rows[i]
			listing.FiltersValid, listing.CursorValid, listing.Ended, listing.RootVisible = true, true, true, true
			listing.Order, listing.LocatorDepth = "preorder", int(r.LocatorDepth)
			header := &app.NodeHeader{ID: r.ID, Type: string(r.EntityType), ParentID: &r.Link}
			if r.Terminal {
				listing.Rows = append(listing.Rows, r.ID)
				header.Privileges = r.Privileges
			}
			if r.Ref != "" {
				header.CreatedAt, header.Privileges = r.CreatedAt, r.Privileges
				header.Details.TemplateKind = shown(r.TemplateKind != "", &r.TemplateKind)
				header.Details.ContentKind = shown(r.ContentKind != "", &r.ContentKind)
				actor := r.Ref == "actor"
				setFaceFields(header, faceFieldsFor(actor, fields, selection.ActorFields), r.AllowedFields, actor)
				setFaceLabels(header, r.AllowedFields, r.Handle, shown(r.HasProfile, &r.DisplayName), r.Tagline, r.UrlParts, r.UrlRoot)
				setSpaceFaceFields(header, shown(r.Status != "", &r.Status), nil, shown(r.HasSortOrder, &r.SortOrder),
					shown(r.Depth >= 0, &r.Depth), false)
				if actor {
					header.Details.HandlePolicy = r.HandlePolicy
					header.Details.Actor = &app.ActorDetails{Identity: &app.ActorIdentity{}}
					err = decodeActorSettings(header, r.Settings, subspaceSidebar{r.SubspaceSidebarPhase, r.SubspaceSidebar}, nil, r.AllowedFields, s.schemas)
				} else {
					err = decodeSpaceSettings(header, r.Settings, subspaceSidebar{r.SubspaceSidebarPhase, r.SubspaceSidebar}, app.SpaceFacts{AllowCallouts: r.AllowCallouts, AllowGuests: r.AllowGuests,
						AllowPlatformSupportAsAdmin: r.AllowPlatformSupportAsAdmin, AllowSubspaces: r.AllowSubspaces,
						InheritMembership: r.InheritMembership, MembershipPolicy: shown(r.MembershipPolicy != "", &r.MembershipPolicy),
						SubspaceInvites: r.SubspaceInvites})
				}
				if err != nil {
					return nil, err
				}
				profile := sqlc.Profile{AvatarFileID: r.AvatarFileID, AvatarAlt: r.AvatarAlt, BannerFileID: r.BannerFileID,
					BannerAlt: r.BannerAlt, CardFileID: r.CardFileID, CardAlt: r.CardAlt}
				if err := s.decodeFaceAbout(header, selection, profile, r.BannerMetadata, nil); err != nil {
					return nil, err
				}
			}
			listing.Headers.Place(r.ID, header)
		}
		return listing, readSpaceStages(ctx, bound, listing.Headers, fields)
	})
}

func readPageExtras(ctx context.Context, bound *BoundStore, headers app.BootDocument, fields []string, selection app.SpaceSelection) error {
	if slices.Contains(selection.ActorFields, "listed") || slices.Contains(selection.ActorFields, "searchVisibility") {
		if err := readAgentListingFields(ctx, bound, headers); err != nil {
			return err
		}
	}
	if !selection.Platform && selection.IncludesActorSettingFacts() {
		var params sqlc.ReadActorSettingFactsParams
		for id := range headers {
			appendActorSettingOwner(&params, headers.Actor(id))
		}
		if _, err := readActorSettingFacts(ctx, bound, headers, params); err != nil {
			return err
		}
	}
	if err := readSpaceStages(ctx, bound, headers, fields); err != nil {
		return err
	}
	if slices.Contains(fields, "lastActivityAt") {
		if err := readSpaceLastActivity(ctx, bound, headers); err != nil {
			return err
		}
	}
	if err := readSpaceChildren(ctx, bound, headers, fields); err != nil {
		return err
	}
	return readSpaceStorage(ctx, bound, headers, fields)
}

// readSpaceLastActivity answers Space.lastActivityAt for the page spaces it admits: the newest event of a space's own
// scope that the feed would show the reader (ReadLastVisibleActivity). A space whose candidates were all unreadable, with
// older events left, is asked again below them and without their subjects, so no round reads what an earlier one read.
// Each round takes twice the candidates of the one before (8, 16, 32 ...): a space with E unreadable events in front of its
// newest readable one takes at most 1+log2(E/8+1) rounds.
func readSpaceLastActivity(ctx context.Context, bound *BoundStore, headers app.BootDocument) error {
	var spaces, unreadable []uuid.UUID
	var before []time.Time // empty on the first round: every space reads from now
	for id, h := range headers {
		if h.Type == "space" && h.CanReadField("lastActivityAt") {
			spaces = append(spaces, id)
		}
	}
	for take := int32(8); len(spaces) != 0; take *= 2 {
		rows, err := bound.q.ReadLastVisibleActivity(ctx, sqlc.ReadLastVisibleActivityParams{Spaces: spaces, Before: before,
			Unreadable: unreadable, Take: take})
		if err != nil {
			return mapErr(err)
		}
		spaces, before = spaces[:0], before[:0]
		for _, row := range rows {
			switch {
			case row.Found:
				headers[row.SpaceID].Details.LastActivityAt = &row.LastActivityAt
			case row.More:
				spaces, before = append(spaces, row.SpaceID), append(before, row.ResumeBefore)
				unreadable = append(unreadable, row.Unreadable...)
			}
		}
	}
	return nil
}

// readSpaceChildren lists Space.subspaces' child ids, in order, for every space on the page that admits the field: the first
// visible ones, as many as the largest first the operation asks of a subspaces list, read in the page rule's rounds so a child
// the reader cannot see never takes a slot.
func readSpaceChildren(ctx context.Context, bound *BoundStore, headers app.BootDocument, fields []string) error {
	if !slices.Contains(fields, "subspaces") {
		return nil
	}
	var parents []uuid.UUID
	for id, header := range headers {
		if header.Type == "space" && header.CanReadField("subspaces") {
			parents = append(parents, id)
		}
	}
	var perParent int64
	for _, path := range app.BootFieldsFrom(ctx).SubspacePaths {
		perParent = max(perParent, int64(path[len(path)-1].First))
	}
	if len(parents) == 0 || perParent == 0 {
		return nil
	}
	after := make(map[uuid.UUID]int64, len(parents)) // the rank each parent's scan stands at, inside the round
	pages, err := app.CollectPages(ctx, int(perParent), parents, func(ctx context.Context, span int, reading []uuid.UUID) (map[uuid.UUID]app.RoundRead[uuid.UUID], error) {
		afters := make([]int64, len(reading))
		for i, parent := range reading {
			afters[i] = after[parent]
		}
		rows, err := bound.q.ReadSpaceChildren(ctx, sqlc.ReadSpaceChildrenParams{Parents: reading, Afters: afters, Span: int64(span)})
		if err != nil {
			return nil, mapErr(err)
		}
		byParent := make(map[uuid.UUID][]sqlc.ReadSpaceChildrenRow, len(reading))
		for _, row := range rows {
			byParent[row.Parent] = append(byParent[row.Parent], row)
		}
		reads := make(map[uuid.UUID]app.RoundRead[uuid.UUID], len(byParent))
		for parent, rows := range byParent {
			reads[parent] = app.SpanRead(rows, func(row sqlc.ReadSpaceChildrenRow) bool { return row.Visible },
				func(row sqlc.ReadSpaceChildrenRow) uuid.UUID { return row.Child },
				func(row sqlc.ReadSpaceChildrenRow) { after[parent] = row.N })
		}
		return reads, nil
	})
	if err != nil {
		return fmt.Errorf("read space children: %w", err)
	}
	for parent, page := range pages {
		headers[parent].ChildIDs = page.Page
	}
	return nil
}

// The page already admits these two fields. Read their stored values only for selected, admitted VCs.
func readAgentListingFields(ctx context.Context, bound *BoundStore, headers app.BootDocument) error {
	var ids []uuid.UUID
	for id := range headers {
		if actor := headers.Actor(id); actor != nil && (actor.Details.ReadFieldVerdicts["listed"] || actor.Details.ReadFieldVerdicts["searchVisibility"]) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := bound.q.ReadAgentListingFields(ctx, ids)
	if err != nil {
		return mapErr(err)
	}
	for _, row := range rows {
		actor := headers.Actor(row.ID)
		if actor.Details.ReadFieldVerdicts["listed"] {
			actor.Listed = &row.Listed
		}
		if actor.Details.ReadFieldVerdicts["searchVisibility"] {
			scope := string(row.DiscoveryScope)
			actor.Discovery = &scope
		}
	}
	return nil
}

func appendActorSettingOwner(params *sqlc.ReadActorSettingFactsParams, header *app.NodeHeader) {
	if header == nil || !header.Details.ReadFieldVerdicts["settings"] {
		return
	}
	params.Owners = append(params.Owners, header.ID)
	params.Privileges = append(params.Privileges, strings.Join(header.Privileges, ","))
}

// readActorSettingFacts folds raw declared values and carries the optional Viewer platform row.
func readActorSettingFacts(ctx context.Context, bound *BoundStore, headers app.BootDocument, params sqlc.ReadActorSettingFactsParams) (sqlc.ReadActorSettingFactsRow, error) {
	var platform sqlc.ReadActorSettingFactsRow
	if len(params.Owners) == 0 && params.PlatformActor == nil {
		return platform, nil
	}
	rows, err := bound.q.ReadActorSettingFacts(ctx, params)
	if err != nil {
		return platform, fmt.Errorf("read actor settings and platform access: %w", mapErr(err))
	}
	for _, row := range rows {
		if len(row.Path) == 0 {
			platform = row
			continue
		}
		scalar, ok := factScalar(row.ValueKind, factCells{row.StoredKind, row.StoredBoolean, row.StoredNumber, row.StoredText},
			factCells{row.DefaultKind, row.DefaultBoolean, row.DefaultNumber, row.DefaultText})
		if !ok {
			continue
		}
		details := &headers.Actor(row.Owner).Details
		if details.Settings == nil {
			details.Settings = map[string]any{}
		}
		settings, path := details.Settings, row.Path[1:]
		for _, segment := range path[:len(path)-1] {
			next, _ := settings[segment].(map[string]any)
			if next == nil {
				next = map[string]any{}
				settings[segment] = next
			}
			settings = next
		}
		settings[path[len(path)-1]] = scalar
	}
	return platform, nil
}

// factCells are one fact value's typed columns as a settings read returns them.
type factCells struct {
	Kind         string
	Boolean      bool
	Number, Text string
}

// factScalar is a fact-backed setting's value: the stored fact, else the fact type's default, when it has the declared kind.
func factScalar(kind sqlc.AuthzValueKind, stored, fallback factCells) (any, bool) {
	if stored.Kind == "" {
		stored = fallback
	}
	if stored.Kind != string(kind) {
		return nil, false
	}
	switch kind {
	case sqlc.AuthzValueKindBoolean:
		return stored.Boolean, true
	case sqlc.AuthzValueKindNumber:
		return json.Number(stored.Number), true
	}
	return stored.Text, true
}

func readSpaceStorage(ctx context.Context, bound *BoundStore, headers app.BootDocument, fields []string) error {
	if !slices.Contains(fields, "storage") {
		return nil
	}
	var ids []uuid.UUID
	for id, header := range headers {
		if header.Type == "space" && header.CanReadField("storage") {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	policies, err := bound.q.ReadUploadAuthorization(ctx, sqlc.ReadUploadAuthorizationParams{Owners: ids, WritePrivilege: sqlc.AuthzPrivilegeFILEUPLOAD})
	if err != nil {
		return fmt.Errorf("space storage: %w", mapErr(err))
	}
	anonymous := app.ActorFrom(ctx).Anonymous
	for _, row := range policies {
		if row.Readable {
			policy := uploadAuthorization(row)
			policy.Writable = policy.Writable && !anonymous
			headers[row.Owner].Details.Storage = &policy
		}
	}
	return nil
}

func addSubtreeRow(listing *app.SubtreeListing, row *sqlc.ReadSubtreePageRow, values map[uuid.UUID][]metaValue) bool {
	if row.MetaCarrier != "" {
		owner := uuid.UUID(row.MetaOwner.Bytes)
		values[owner] = append(values[owner], subtreeMetaValue(row))
		if row.ID == nil {
			return true
		}
	}
	listing.FiltersValid, listing.CursorValid = *row.FiltersValid, row.CursorValid != nil && *row.CursorValid
	listing.Ended = row.Ended != nil && *row.Ended
	listing.RootVisible, listing.LocatorDepth = row.RootVisible, int(row.LocatorDepth)
	listing.Order = row.OrderName
	if row.Total != nil {
		total := int(*row.Total)
		listing.Total = &total
	}
	if row.Rank != nil {
		listing.Rows = append(listing.Rows, *row.ID)
	}
	return row.ID == nil
}

func (s *Store) decodeSubtreePage(rows []sqlc.ReadSubtreePageRow, fields []string, selection app.SpaceSelection) (*app.SubtreeListing, error) {
	listing := &app.SubtreeListing{Headers: app.BootDocument{}}
	values := map[uuid.UUID][]metaValue{}
	selectedFields, selectedFacets := selection.MetaSelection()
	type faceMeta struct {
		header *app.NodeHeader
		row    *sqlc.ReadSubtreePageRow
		links  bool
	}
	var pending []faceMeta
	for i := range rows {
		row := &rows[i]
		if addSubtreeRow(listing, row, values) {
			continue
		}
		header, err := rowHeader(*row, fields, selection.ActorFields, s.schemas)
		if err != nil {
			return nil, err
		}
		listing.Headers.Place(*row.ID, header)
		fields := metaFields(header, selectedFields, selection.ActorFields)
		links := s.meta.hasTypedLinks(header, fields)
		if row.Ref != nil && (links || slices.Contains(fields, "about")) {
			pending = append(pending, faceMeta{header: header, row: row, links: links})
		}
	}
	for _, face := range pending {
		header, row := face.header, face.row
		if s.meta == nil {
			return nil, errors.New("meta definitions not loaded")
		}
		fields := metaFields(header, selectedFields, selection.ActorFields)
		filters := selectedFacets
		if header.Details.IsActor {
			filters = selection.ActorFacets
		}
		profile := sqlc.Profile{Description: row.ProfileDescription, Location: row.ProfileLocation,
			AvatarFileID: row.AvatarFileID, AvatarAlt: row.AvatarAlt, BannerFileID: row.BannerFileID, BannerAlt: row.BannerAlt,
			BannerWideFileID: row.BannerWideFileID, BannerWideAlt: row.BannerWideAlt, CardFileID: row.CardFileID, CardAlt: row.CardAlt}
		meta, err := s.meta.scan(header, profile, row.BannerMetadata, values[header.ID], fields, filters, face.links)
		if err != nil {
			return nil, err
		}
		header.Details.Meta = meta
		header.Details.Links = meta.Links
		if actor := header.Details.Actor; actor != nil {
			actor.Links = meta.Links
		}
	}
	for _, header := range listing.Headers {
		rows := values[header.ID]
		if err := foldPollBallots(header, rows); err != nil {
			return nil, err
		}
		s.foldPageFields(header, rows, listing.Headers)
		s.foldBoardPage(header, rows, selection.PostFields)
		foldCatalogue(header, rows, values, fields)
	}
	return listing, nil
}

func foldPollBallots(header *app.NodeHeader, rows []metaValue) error {
	var ballots app.PollBallots
	loaded := false
	for _, row := range rows {
		switch {
		case row.carrier == "choice_set" && len(row.flags) == 2:
			loaded = true
			if row.flags[1] {
				ballots.ReadUsers = &row.flags[0]
			}
		case row.carrier == "poll_ballot":
			option, err := uuid.Parse(row.key)
			if err != nil {
				return fmt.Errorf("poll ballot option: %w", err)
			}
			ballots.Votes = append(ballots.Votes, app.PollBallot{Option: option, Actor: row.item, Mine: row.flags[0]})
		}
	}
	if loaded {
		header.Details.PollBallots = &ballots
	}
	return nil
}

// foldCatalogue sets a pack's or hub's catalogue fields from its carriers, the host from its account's, each only when
// selected and admitted.
func foldCatalogue(header *app.NodeHeader, own []metaValue, values map[uuid.UUID][]metaValue, selected []string) {
	if header.Type != "innovation_pack" && header.Type != "innovation_hub" {
		return
	}
	var face app.CatalogueFace
	var account []metaValue
	if header.ParentID != nil {
		account = values[*header.ParentID]
	}
	for _, value := range slices.Concat(own, account) {
		switch value.carrier {
		case "catalogue_host":
			face.Host = *value.item
		case "catalogue":
			face.DiscoveryScope, face.Subdomain, face.Listed = value.text, value.detail, &value.flags[0]
		case "catalogue_templates":
			face.Templates = int(*value.order)
		}
	}
	face.Apply(header, selected)
}

// foldBoardPage uses the admitted child references and the same choice rows as ReadMeta.
func (s *Store) foldBoardPage(header *app.NodeHeader, rows []metaValue, fields app.PostReadFields) {
	switch {
	case !fields.NeedsBoard(), header.Details.ContentKind == nil, !kind.PostOwnsColumns(*header.Details.ContentKind), !header.Has("READ"):
		return
	}
	board := &app.PostDocument{ID: header.ID, ContentKind: *header.Details.ContentKind}
	header.PostExtras = board
	var set *uuid.UUID
	if fields.Columns && s.meta != nil {
		for _, row := range rows {
			if row.carrier == "choice_set" && s.meta.attributes[row.key].key == "core.stage" && row.text != nil && *row.text == "default" {
				set = row.item
				ownerType := app.AuthorizationEntityType(header.Type)
				board.BoardColumns = &app.TaskColumnSet{Set: app.StageWriteSet{ID: *set, Owner: header.ID, OwnerType: ownerType,
					Settings: row.raw, OwnerDefaults: s.registry.TypeOption(ownerType, "stage_settings")}}
				break
			}
		}
	}
	for _, row := range rows {
		switch row.carrier {
		case "collection_child":
			board.BoardTasks = append(board.BoardTasks, &app.PostDocument{ID: *row.item, SortOrder: int(*row.order),
				ReferenceOnly: !fields.TasksNeedHeaders()})
		case "choice":
			if set != nil && row.key == set.String() {
				board.BoardColumns.Columns = append(board.BoardColumns.Columns, app.ChoiceWriteValue{ID: *row.item,
					ChoiceInput: app.ChoiceInput{Value: *row.text, Description: row.detail, SortOrder: *row.order, Settings: row.raw}})
			}
		}
	}
	slices.SortFunc(board.BoardTasks, func(a, b *app.PostDocument) int {
		return cmp.Or(cmp.Compare(a.SortOrder, b.SortOrder), slices.Compare(a.ID[:], b.ID[:]))
	})
	if board.BoardColumns != nil {
		slices.SortFunc(board.BoardColumns.Columns, func(a, b app.ChoiceWriteValue) int {
			return cmp.Or(cmp.Compare(a.SortOrder, b.SortOrder), slices.Compare(a.ID[:], b.ID[:]))
		})
	}
}

func (s *Store) foldPageFields(header *app.NodeHeader, values []metaValue, headers app.BootDocument) {
	overrides := make(map[uuid.UUID][]bool)
	for _, value := range values {
		switch value.carrier {
		case "curated":
			target := headers[*value.item]
			if header.Details.CuratedConfigured && target.FaceVisible() {
				header.Details.Curated = append(header.Details.Curated, app.BootReference{TargetID: *value.item, Role: value.key, SortOrder: int(*value.order)})
			}
		case "selected_reference":
			if header.Details.SelectedReferences == nil {
				header.Details.SelectedReferences = map[string]*uuid.UUID{}
			}
			header.Details.SelectedReferences[value.key] = value.item
			if actor := header.Details.ActorFace; actor != nil {
				actor.Details.SelectedReferences = header.Details.SelectedReferences
			}
		case "notification_preference":
			overrides[*value.item] = value.flags
		}
	}
	slices.SortFunc(header.Details.Curated, func(a, b app.BootReference) int {
		return cmp.Or(cmp.Compare(a.Role, b.Role), cmp.Compare(a.SortOrder, b.SortOrder), slices.Compare(a.TargetID[:], b.TargetID[:]))
	})
	// the preferences belong to the actor face: the header itself, or the one its node face carries when the page reached
	// the id both ways (BootDocument.Place)
	actor := headers.Actor(header.ID)
	if actor == nil || !actor.Details.ReadFieldVerdicts["notificationPrefs"] {
		return
	}
	for _, purpose := range s.registry.notificationPurposes {
		var channels map[string]*bool
		if flags := overrides[purpose.ID]; len(flags) == 3 {
			channels = map[string]*bool{"inapp": &flags[0], "email": &flags[1], "push": &flags[2]}
		}
		if effective := purpose.EffectiveChannels(channels); len(effective) != 0 {
			if actor.Details.NotificationPrefs == nil {
				actor.Details.NotificationPrefs = map[string]any{}
			}
			actor.Details.NotificationPrefs[purpose.Name] = effective
		}
	}
}

// rowHeader maps one row: an actor face with its actor fields and own settings, a space with Space.settings.
func rowHeader(row sqlc.ReadSubtreePageRow, fields, actorFields []string, schemas *kind.Schemas) (*app.NodeHeader, error) {
	requested := fields
	if row.Ref != nil && *row.Ref == "actor" {
		requested = actorFields
	}
	header, err := subtreeHeader(row, requested, schemas)
	if err != nil {
		return header, err
	}
	if header.Details.IsActor {
		return header, spaceValues(header, row)
	}
	if row.Ref != nil && *row.Ref == "child" && header.Type == "post" && header.Has("READ") {
		header.PostExtras = &app.PostDocument{ID: header.ID, BoardChild: true}
		if header.Details.ContentKind != nil {
			header.PostExtras.ContentKind = *header.Details.ContentKind
		}
	}
	setFaceRoom(header, row.RoomKind, row.RoomMessageCount, row.RoomLastMessageAt)
	return header, pageFacts(header, row)
}

// HubHostID finds the independent hub for the declared host in resolve(url).
func (s *Store) HubHostID(ctx context.Context, host string) (*uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (*uuid.UUID, error) {
		id, err := bound.q.HubHostID(ctx, host)
		err = mapErr(err)
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil
		}
		return &id, err
	})
}

// pageReferenceSourceSlots lists the physical slots implemented by reference_keys in subtree.sql.
var pageReferenceSourceSlots = [][2]string{
	{"entity", "created_by"},
	{"post", "published_by"},
}

func (r RegistryData) bindPageReferenceSources(fields []string, params *sqlc.ReadSubtreePageParams) {
	for _, field := range fields {
		for _, source := range r.referenceSources[field] {
			params.RefOwnerTypes = append(params.RefOwnerTypes, source.entityType)
			params.RefFields = append(params.RefFields, field)
			params.RefTables = append(params.RefTables, source.table)
			params.RefColumns = append(params.RefColumns, source.column)
		}
	}
}

// subtreePageParams binds one page: a walk under the root (resolve: under the URL's handles), or a spaces list of the
// root's children (the top level without a root).
func (s *Store) subtreePageParams(query app.SubtreeQuery, fields []string, after *uuid.UUID, order *string, first int) sqlc.ReadSubtreePageParams {
	params := sqlc.ReadSubtreePageParams{VideoCallBaseUrl: s.deployment.Public.VideoCallBaseURL, MetaOnly: query.MetaOnly, Root: &query.Root, Handles: query.Handles, RequireRoot: query.RequireRoot, MaxDepth: query.MaxDepth,
		IncludeRoot: query.IncludeRoot, Types: query.Types, Kinds: query.Kinds, StopAt: query.StopAt, After: after, First: int64(first), Fields: fields,
		Can: query.Selection.Can, ActorFields: query.Selection.ActorFields, Parents: query.Selection.Parents, OrderName: order,
		Host: query.Selection.Host, Total: query.Selection.Total, WelcomeOnly: query.WelcomeOnly, ReferencePaths: query.Selection.ReferencePaths}
	if query.KindTypes != nil {
		params.KindTypes = *query.KindTypes
	}
	if query.ListFirst > 0 { // a node read's lists, walked below a root of their declaring type
		params.ListFirst = int64(query.ListFirst)
		for entityType, depth := range query.Selection.ChildDepths {
			params.DepthTypes, params.Depths = append(params.DepthTypes, entityType), append(params.Depths, depth)
		}
	}
	if query.Handles != nil || query.Root == uuid.Nil && (query.List != nil || query.IDs != nil) {
		params.Root = nil
	}
	if query.List != nil {
		params.List, params.Statuses, params.FilterKeys = true, query.List.Statuses, query.List.FilterKeys
		params.ListPublic, params.ListAccount, params.ListAccountOf = query.List.Public, query.List.Account, query.List.AccountOf
		if params.ListAccountOf != nil {
			params.HostRule = s.registry.accountHostRule
		}
		params.Membership, params.Recent, params.Newest = query.List.Membership, query.List.Recent, query.List.Newest
		params.IncludeChildren = query.List.IncludeChildren
		if days := query.List.MostActiveDays; days != nil { // at least 1, refused otherwise by the root's preflight
			n := int64(*days)
			params.MostActiveDays = &n
		}
	}
	return params
}

// pageFacts gives a row its facts: can.saveAsTemplate is the row's one gate and, beside it, the containing
// space's save-as-template entitlement and a live (non-authoring) source, which the statement
// returns for every space and post row whenever the flag is asked; can.createSubspace is its verdict and the max_depth row;
// Space.settings is the core.space_settings value where the tier allows it.
func pageFacts(header *app.NodeHeader, row sqlc.ReadSubtreePageRow) error {
	if allowed, asked := header.Details.ReadFieldVerdicts["can.saveAsTemplate"]; asked {
		header.Details.ReadFieldVerdicts["can.saveAsTemplate"] = allowed && row.TemplateReady != nil && *row.TemplateReady
	}
	if allowed, asked := header.Details.ReadFieldVerdicts["can.createSubspace"]; asked {
		header.Details.ReadFieldVerdicts["can.createSubspace"] = allowed && row.ChildAdmitted
	}
	if err := spaceValues(header, row); err != nil {
		return err
	}
	return decodeSpaceSettings(header, row.Settings, pageSidebar(row), app.SpaceFacts{AllowCallouts: row.AllowCallouts, AllowGuests: row.AllowGuests,
		AllowPlatformSupportAsAdmin: row.AllowPlatformSupportAsAdmin, AllowSubspaces: row.AllowSubspaces,
		InheritMembership: row.InheritMembership, MembershipPolicy: row.MembershipPolicy, SubspaceInvites: row.SubspaceInvites})
}

func decodeSpaceSettings(header *app.NodeHeader, settings []byte, sidebar subspaceSidebar, facts app.SpaceFacts) error {
	if settings == nil || !header.Details.ReadFieldVerdicts["settings"] {
		return nil
	}
	if err := json.Unmarshal(settings, &header.Details.Settings); err != nil {
		return fmt.Errorf("space settings: %w", err)
	}
	if err := sidebar.apply(header.Details.Settings); err != nil {
		return err
	}
	return facts.MergeInto(header.Details.Settings)
}

// spaceValues gives a page space the settings tab's values its tier allows: the audience, the curated references (each
// target later kept only on its own face, ReadSubtreePage), the guidelines and the application form.
func spaceValues(header *app.NodeHeader, row sqlc.ReadSubtreePageRow) error {
	if row.ParentRightsPolicy != nil && header.Details.ReadFieldVerdicts["audience"] {
		header.Details.Audience = spaceAudience[*row.ParentRightsPolicy]
	}
	header.Details.CuratedConfigured = header.Details.Depth != nil && header.Details.ReadFieldVerdicts["curated"]
	for field, value := range map[string]struct {
		raw    []byte
		target *any
	}{"guidelines": {row.Guidelines, &header.Details.Guidelines}, "applicationForm": {row.ApplicationForm, &header.Details.ApplicationForm}} {
		if value.raw != nil && header.Details.ReadFieldVerdicts[field] {
			if err := json.Unmarshal(value.raw, value.target); err != nil {
				return fmt.Errorf("space %s: %w", field, err)
			}
		}
	}
	return nil
}

// subtreeHeader copies the allowed face values. A listed non-space row carries its identity only.
func subtreeHeader(row sqlc.ReadSubtreePageRow, requested []string, schemas *kind.Schemas) (*app.NodeHeader, error) {
	h := &app.NodeHeader{ID: *row.ID, Type: string(row.EntityType.AuthzEntityType), ParentID: row.Link, Privileges: row.Held, Archived: row.Archived}
	if row.Ref == nil {
		return h, nil
	}
	allowed := row.AllowedFields
	actor := *row.Ref == "actor"
	h.Details.Ref = *row.Ref
	h.CreatedAt, h.Privileges = *row.CreatedAt, row.Privileges
	h.Promote = row.Promote
	h.Details.LeadIDs, h.Details.HostID, h.Details.Roles = row.LeadIds, row.HostID, row.OwnRoles
	h.Details.AvatarLocatorID = row.AvatarLocator
	setFaceFields(h, requested, allowed, actor)
	setFaceCan(h, row.CanKnown, row.CanTrue)
	setSpaceFaceFields(h, row.Status, row.Pinned, row.SortOrder, row.Depth, row.IsContentPublic != nil && *row.IsContentPublic)
	setFaceLabels(h, allowed, row.Handle, row.DisplayName, row.Tagline, row.UrlParts, row.UrlRoot != nil && *row.UrlRoot)
	setFaceTags(h, allowed, row.Tags)
	if row.MemberCount != nil {
		h.Details.MemberCount = int(*row.MemberCount)
	}
	typedValues(h, row)
	if !actor {
		return h, nil
	}
	return h, actorValues(h, row, allowed, schemas)
}

// typedValues copies the associated template, post and space values the row's tier allows.
func typedValues(h *app.NodeHeader, row sqlc.ReadSubtreePageRow) {
	h.Details.TemplateKind, h.Details.BodyID, h.Details.ProviderID = row.TemplateKind, row.BodyID, row.ProviderID
	h.Details.ContentKind = row.ContentKind
	if row.StageID != nil && row.StageName != nil {
		h.Details.Stage = &app.PostStage{ID: *row.StageID, Name: *row.StageName}
	}
	if row.ActivityScore != nil {
		score := int(*row.ActivityScore)
		h.Details.ActivityScore = &score
	}
	h.Details.LastParticipatedAt = row.LastParticipatedAt
	for _, name := range row.Entitlements {
		h.SpaceEntitlements = append(h.SpaceEntitlements, app.SpaceEntitlement{Name: name})
	}
	if row.VideoCallBase != nil && row.VideoCallRoom != nil && row.Handle != nil { // the legacy client's meeting identifier
		address := *row.VideoCallBase + uriComponent(*row.Handle) + "-" + uriComponent(*row.VideoCallRoom)
		h.Details.VideoCallURL = &address
	}
}

func readSpaceStages(ctx context.Context, bound *BoundStore, headers app.BootDocument, fields []string) error {
	params := selectedSpaceStageOwners(headers, fields)
	if len(params.Owners) == 0 {
		return nil
	}
	rows, err := bound.q.ReadSpaceStages(ctx, params)
	if err != nil {
		return fmt.Errorf("read space stages: %w", mapErr(err))
	}
	for _, row := range rows {
		header := headers[row.Owner]
		details := &header.Details
		if row.ID == nil {
			defaults := bound.registry.TypeOption(app.AuthorizationEntityType(header.Type), "stage_settings")
			policy, err := app.DecodeStagePolicy(bound.Schemas(), row.PolicySettings, defaults)
			if err != nil {
				return fmt.Errorf("read stage policy: %w", err)
			}
			details.StagePolicy = &policy
			continue
		}
		details.Stages = append(details.Stages, app.PostStage{ID: *row.ID, Name: *row.Value,
			Description: row.Description, SortOrder: int(*row.SortOrder), Settings: row.Settings, Current: row.Current})
	}
	for _, owner := range params.ListOwners {
		slices.SortFunc(headers[owner].Details.Stages, func(a, b app.PostStage) int {
			return cmp.Or(cmp.Compare(a.SortOrder, b.SortOrder), slices.Compare(a.ID[:], b.ID[:]))
		})
	}
	return nil
}

func selectedSpaceStageOwners(headers app.BootDocument, fields []string) sqlc.ReadSpaceStagesParams {
	list := slices.Contains(fields, "stages")
	current := slices.Contains(fields, "currentStage")
	policy := slices.Contains(fields, "stagePolicy")
	var params sqlc.ReadSpaceStagesParams
	if !list && !current && !policy {
		return params
	}
	for id, header := range headers {
		if header.Type != "space" {
			continue
		}
		readList := list && header.CanReadField("stages")
		readCurrent := current && header.CanReadField("currentStage")
		readPolicy := policy && header.CanReadField("stagePolicy")
		if readList || readCurrent || readPolicy {
			params.Owners = append(params.Owners, id)
		}
		if readList {
			params.ListOwners = append(params.ListOwners, id)
		}
		if readCurrent {
			params.CurrentOwners = append(params.CurrentOwners, id)
		}
		if readPolicy {
			params.PolicyOwners = append(params.PolicyOwners, id)
		}
	}
	return params
}

// uriComponent escapes as encodeURIComponent does (legacy client urlBuilders.ts buildVideoCallUrl).
func uriComponent(value string) string {
	var b strings.Builder
	for _, c := range []byte(value) {
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// actorValues copies the admitted face and applies setting defaults before masking reference leaves.
func actorValues(h *app.NodeHeader, row sqlc.ReadSubtreePageRow, allowed []string, schemas *kind.Schemas) error {
	h.Details.UndeclaredFields = row.UndeclaredFields
	if row.HandlePolicy != nil {
		h.Details.HandlePolicy = *row.HandlePolicy
	}
	if slices.Contains(allowed, "settings.home_space.id") {
		h.Details.HomeSpaceID = row.HomeID
	}
	actor := &app.ActorDetails{Identity: &app.ActorIdentity{FirstName: row.FirstName, LastName: row.LastName, Email: row.Email, Phone: row.Phone}}
	h.Details.Actor = actor
	for i, name := range row.ProfileNames {
		switch name {
		case actorSkillsLabel:
			actor.Skills = append(actor.Skills, row.ProfileValues[i])
		case actorKeywordsLabel:
			actor.Keywords = append(actor.Keywords, row.ProfileValues[i])
		}
	}
	return decodeActorSettings(h, row.Settings, pageSidebar(row), row.MaskedLeaves, allowed, schemas)
}

// subspaceSidebar is a shown subspace's first-phase sidebar beside the settings its space row stores: the phase is the one
// place the sidebar is kept, and a statement returns it as its own columns rather than merging JSON in the query.
type subspaceSidebar struct {
	phase bool   // a first phase applies to these settings
	value []byte // that phase's stored sidebar, when it is an array
}

func pageSidebar(row sqlc.ReadSubtreePageRow) subspaceSidebar {
	return subspaceSidebar{row.SubspaceSidebarPhase != nil && *row.SubspaceSidebarPhase, row.SubspaceSidebar}
}

// apply serves the sidebar as settings.subspace_sidebar on the decoded settings, or drops the key when the first phase
// has none.
func (s subspaceSidebar) apply(settings map[string]any) error {
	if !s.phase || settings == nil {
		return nil
	}
	if s.value == nil {
		delete(settings, "subspace_sidebar")
		return nil
	}
	var sidebar any
	if err := json.Unmarshal(s.value, &sidebar); err != nil {
		return fmt.Errorf("subspace sidebar: %w", err)
	}
	settings["subspace_sidebar"] = sidebar
	return nil
}

func decodeActorSettings(h *app.NodeHeader, value []byte, sidebar subspaceSidebar, masked, allowed []string, schemas *kind.Schemas) error {
	selected, canApply := slices.Contains(allowed, "settings"), h.Details.ReadFieldVerdicts["can.apply"]
	if !selected && !canApply {
		return nil
	}
	switch h.Type {
	case "user", "organization":
		name := "user_settings"
		if h.Type == "organization" {
			name = "org_settings"
		}
		if len(value) == 0 {
			value = json.RawMessage("{}")
		}
		normalized, err := schemas.Normalize("core", name, app.WithoutNullOrganizationSecurity("core", name, value))
		if err != nil {
			return fmt.Errorf("actor settings: %w", err)
		}
		value = normalized
	}
	if len(value) == 0 {
		return nil
	}
	var settings map[string]any
	if err := json.Unmarshal(value, &settings); err != nil {
		return fmt.Errorf("actor settings: %w", err)
	}
	if err := sidebar.apply(settings); err != nil {
		return err
	}
	enabled, _ := settings["allow_applications"].(bool)
	h.Details.CanApplyActor = canApply && enabled
	if selected {
		h.Details.Settings = settings
		for _, leaf := range masked {
			dropLeaf(settings, strings.Split(leaf, "."))
		}
	}
	return nil
}

// dropLeaf removes one masked leaf from a settings value; a path the value does not hold has nothing to remove.
func dropLeaf(value map[string]any, path []string) {
	for _, key := range path[:len(path)-1] {
		next, ok := value[key].(map[string]any)
		if !ok {
			return
		}
		value = next
	}
	delete(value, path[len(path)-1])
}

func shown[T any](allowed bool, value *T) *T {
	if allowed {
		return value
	}
	return nil
}

// spaceAudience reads the parent rights policy as the API audience, the inverse of spaceWrites.SetAudience.
var spaceAudience = map[string]string{"inherit": "PUBLIC", "registered": "REGISTERED", "closed": "RESTRICTED"}

func subtreeMetaValue(row *sqlc.ReadSubtreePageRow) metaValue {
	value := metaValue{carrier: row.MetaCarrier, key: *row.MetaKey, raw: row.MetaValue, text: row.MetaText,
		detail: row.MetaDetail, uri: row.MetaURI, flags: row.MetaFlags}
	if row.MetaItem.Valid {
		value.item = (*uuid.UUID)(&row.MetaItem.Bytes)
	}
	if row.MetaOrder.Valid {
		value.order = &row.MetaOrder.Int32
	}
	if row.MetaFileID != nil {
		value.file = &app.ActorLinkFile{ID: *row.MetaFileID, Mime: *row.MetaFileMime, Size: *row.MetaFileSize}
	}
	return value
}

func metaFields(header *app.NodeHeader, fields, actorFields []string) []string {
	if header.Details.IsActor {
		return actorFields
	}
	return fields
}
