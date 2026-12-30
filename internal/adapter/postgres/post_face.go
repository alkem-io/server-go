package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
)

// PostFaces reads the admitted rows in one bound statement and folds their related rows in Core.
func (s *Store) PostFaces(ctx context.Context, rows []app.PostFaceRow, fields []string, readUsers *bool) (map[uuid.UUID]app.PostFaceValues, error) {
	params := make([]postFaceInput, 0, len(rows))
	groups := make(map[uuid.UUID]*postFaceGroup, len(rows))
	votes := slices.Contains(fields, "pollVotes")
	for _, row := range rows {
		input := postFaceInput{PostFaceRow: row}
		group := &postFaceGroup{source: row}
		if row.PollBallots != nil {
			readUsers = cmp.Or(readUsers, row.PollBallots.ReadUsers)
		} else if votes && slices.Contains(row.Allowed, "content") {
			input.PollOptions = postPollOptionIDs(row.Meta)
		}
		if slices.Contains(row.Allowed, "links") {
			group.loadedLinks, input.LoadedLinks = postMetaLinks(row.Meta)
		}
		params = append(params, input)
		groups[row.ID] = group
	}
	result, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ReadPostFaceRow, error) {
		return bound.readPostFaces(ctx, params, fields, readUsers)
	})
	if err != nil {
		return nil, err
	}
	for i := range result {
		row := &result[i]
		group := groups[row.ID]
		if group.items == nil {
			group.items = make(map[string][]*sqlc.ReadPostFaceRow)
		}
		group.items[row.ItemKind] = append(group.items[row.ItemKind], row)
	}
	values := make(map[uuid.UUID]app.PostFaceValues, len(rows))
	for id, group := range groups {
		if len(group.items) == 0 {
			continue
		}
		faces, err := assembleFaces(group.items["base"][0], group.source, group.items, group.loadedLinks)
		if err != nil {
			return nil, err
		}
		values[id] = faces
	}
	return values, nil
}

func (s *BoundStore) readPostFaces(ctx context.Context, rows []postFaceInput, fields []string, readUsers *bool) ([]sqlc.ReadPostFaceRow, error) {
	if cards := heldCardFaces(ctx); cards != nil {
		if held, served, err := cards.postFaces(rows, fields, readUsers); served {
			return held, err
		}
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(rows, func(row postFaceInput) bool {
		return slices.Contains(row.Allowed, "content") &&
			(row.ContentKind == "" || row.ContentKind == "contributors" || row.ContentKind == "spaces")
	}) {
		return s.q.ReadPostFace(ctx, sqlc.ReadPostFaceParams{Selection: raw, Fields: fields, ReadUsers: readUsers})
	}
	plain, err := s.q.ReadPlainPostFace(ctx, sqlc.ReadPlainPostFaceParams{Selection: raw, Fields: fields, ReadUsers: readUsers})
	result := make([]sqlc.ReadPostFaceRow, len(plain))
	for i, row := range plain {
		result[i] = sqlc.ReadPostFaceRow(row)
	}
	return result, err
}

type postFaceInput struct {
	app.PostFaceRow
	PollOptions []uuid.UUID `json:"poll_options,omitempty"`
	LoadedLinks []uuid.UUID `json:"loaded_links,omitempty"`
}

type postFaceGroup struct {
	source      app.PostFaceRow
	loadedLinks []app.ActorLink
	items       map[string][]*sqlc.ReadPostFaceRow
}

func assembleFaces(row *sqlc.ReadPostFaceRow, source app.PostFaceRow, items map[string][]*sqlc.ReadPostFaceRow, knownLinks []app.ActorLink) (app.PostFaceValues, error) {
	allowed := source.Allowed
	var faces app.PostFaceValues
	if row.ReadUsersKnown {
		faces.ReadUsers = &row.ReadUsers
	}
	if slices.Contains(allowed, "reactions") && row.HasPost {
		reactions := assemblePostReactions(items["reaction"])
		reactions.ReadActors = row.ReactionActors
		faces.Reactions = &reactions
	}
	if row.HasPost {
		var err error
		faces.Post, err = assemblePostFace(row, allowed, items)
		if err != nil {
			return faces, err
		}
		if slices.Contains(allowed, "links") {
			faces.Post.Links = foldPostLinks(knownLinks, items["link"])
		}
	}
	if row.ContentKind != "" && slices.Contains(allowed, "content") {
		var err error
		faces.Content, err = assemblePostContent(row, source, items)
		if err != nil {
			return faces, err
		}
	}
	return faces, nil
}

func postPollOptionIDs(meta *app.Meta) []uuid.UUID {
	var ids []uuid.UUID
	if poll := pollOptionSet(meta); poll != nil {
		for _, option := range poll.Values {
			if option.ID != nil {
				ids = append(ids, *option.ID)
			}
		}
	}
	return ids
}

func postMetaLinks(meta *app.Meta) ([]app.ActorLink, []uuid.UUID) {
	var links []app.ActorLink
	ids := []uuid.UUID{}
	if meta != nil {
		for _, facet := range meta.Facets {
			values, ok := facet.Value.(*[]app.ActorLink)
			if !ok || values == nil {
				continue
			}
			links = append(links, *values...)
			for _, link := range *values {
				ids = append(ids, link.ID)
			}
		}
	}
	return links, ids
}

// foldPostLinks starts with the admitted links already projected by ReadMeta.
func foldPostLinks(known []app.ActorLink, rows []*sqlc.ReadPostFaceRow) []app.ActorLink {
	links := append([]app.ActorLink{}, known...)
	for _, row := range rows {
		links = append(links, app.ActorLink{ID: *row.ItemID, Role: *row.ItemValue, URI: *row.ItemUri,
			Title: row.ItemTitle, Description: row.ItemDescription, SortOrder: int(*row.ItemSortOrder)})
	}
	slices.SortFunc(links, func(a, b app.ActorLink) int {
		return cmp.Or(cmp.Compare(a.SortOrder, b.SortOrder), compareFaceIDs(a.ID, b.ID))
	})
	return links
}

func assemblePostFace(row *sqlc.ReadPostFaceRow, allowed []string, items map[string][]*sqlc.ReadPostFaceRow) (*app.NodeDetails, error) {
	post := &app.NodeDetails{
		CommentsEnabled: faceField(allowed, "commentsEnabled", &row.CommentsEnabled),
		ParentPostID:    faceField(allowed, "parentPost", row.ParentPostID),
		PublishedAt:     faceField(allowed, "publishedAt", row.PublishedAt),
		UpdatedAt:       faceField(allowed, "updatedAt", &row.UpdatedAt),
	}
	if raw := faceField(allowed, "responsePolicy", json.RawMessage(row.ResponsePolicy)); raw != nil {
		post.ResponsePolicy = raw
		if read := kind.Post(row.ContentKind).Export(kind.ExportInput{ResponseReaders: row.ResponseReaders}).ResponseRead; read != "" {
			policy := make(map[string]any)
			if err := json.Unmarshal(raw, &policy); err != nil {
				return nil, err
			}
			policy["read"] = read
			post.ResponsePolicy = policy
		}
	}
	if raw := faceField(allowed, "responseDefaults", json.RawMessage(row.ResponseDefaults)); raw != nil {
		post.ResponseDefaults = raw
	}
	if row.ResponseKind.Valid {
		value := string(row.ResponseKind.AuthzEntityKind)
		post.ResponseKind = faceField(allowed, "responseKind", &value)
	}
	if row.PostStatus != "" {
		post.PostStatus = faceField(allowed, "status", &row.PostStatus)
	}
	if slices.Contains(allowed, "availableEvents") {
		post.AvailableEvents = faceItemValues(items["transition"])
	}
	if slices.Contains(allowed, "responseCount") {
		readable, _ := faceResponseCounts(items["response"], "")
		post.ResponseCount = &readable
	}
	return post, nil
}

func faceField[T any](allowed []string, field string, value T) T {
	if slices.Contains(allowed, field) {
		return value
	}
	var zero T
	return zero
}

// DocumentFaces reads selected values for the documents the page admitted.
func (s *Store) DocumentFaces(ctx context.Context, rows []app.PostFaceRow, read app.DocumentFaceRead) (map[uuid.UUID]*app.DocumentFace, error) {
	if len(rows) == 0 {
		return map[uuid.UUID]*app.DocumentFace{}, nil
	}
	input := make([]documentInput, 0, len(rows))
	for _, row := range rows {
		next := documentInput{PostFaceRow: row}
		if row.ContentDocument {
			next.Tiers = s.documentTiers(row.Allowed)
		}
		input = append(input, next)
	}
	result, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (documentFaceRead, error) {
		if cards := heldCardFaces(ctx); cards != nil {
			if held, served, err := cards.documentFaces(input, read); served {
				return held, err
			}
		}
		raw, err := json.Marshal(input)
		if err != nil {
			return documentFaceRead{}, err
		}
		return readDocumentFaces(ctx, bound, raw, read)
	})
	if err != nil {
		return nil, err
	}
	faces := make(map[uuid.UUID]*app.DocumentFace, len(result.faces))
	var invalid error // a stored preview setting that does not parse
	for _, row := range result.faces {
		face := &app.DocumentFace{StoredRole: row.Role, Engine: row.Engine, Parent: row.Parent,
			UpdatePolicy: row.UpdatePolicy, Writable: row.Writable, SigningEntitled: row.SigningEntitled, Privileges: row.Privileges}
		if row.Handle != "" {
			face.Handle = &row.Handle
		}
		face.CreatedBy = documentCreator(row.CreatedBy)
		settings, err := previewSettings(row.PreviewSettings)
		face.PreviewSettings, invalid = faceField(row.Allowed, "previewSettings", &settings), errors.Join(invalid, err)
		face.DocType = faceField(row.Allowed, "docType", row.DocType)
		face.Role = faceField(row.Allowed, "role", row.Role)
		if slices.Contains(row.Allowed, "about") {
			face.Role = row.Role
		}
		face.UpdatedAt = faceField(row.Allowed, "updatedAt", row.UpdatedAt)
		face.ContentVersion = faceField(row.Allowed, "contentVersion", row.ContentVersion)
		face.DraftExpiresAt = faceField(row.Allowed, "draftExpiresAt", row.DraftExpiresAt)
		if row.ContentFileID != nil {
			face.ContentFile = &app.DocumentFileFace{ID: *row.ContentFileID, MIME: faceValue(row.ContentFileMime), Size: faceValue(row.ContentFileSize)}
		}
		if row.PreviewID != nil {
			face.Preview = &app.DocumentFileFace{ID: *row.PreviewID, MIME: faceValue(row.PreviewMime), Size: faceValue(row.PreviewSize)}
		}
		if slices.Contains(row.Allowed, "versions") {
			face.Versions = []app.DocumentFileFace{}
			if row.Keep >= 0 {
				face.VersionsKeep = &row.Keep
			}
		}
		face.Attestations = faceField(row.Allowed, "attestations", append([]app.Attestation{}, result.attestations[row.ID]...))
		slices.Sort(face.Privileges)
		faces[row.ID] = face
	}
	return faces, invalid
}

type documentInput struct {
	app.PostFaceRow
	Tiers map[string]string `json:"tiers,omitempty"`
}

// documentTiers are a content document's selected fields with their declared tiers. The content child's own READ is always
// required, so the READ_META-only alternative cannot open a masked field.
func (s *Store) documentTiers(fields []string) map[string]string {
	policy := s.registry.fieldPolicy["document"]
	tiers := make(map[string]string, len(fields))
	for _, field := range fields {
		if tier, _ := policy.ReadFieldTiers(field); tier != "" {
			tiers[field] = tier
		}
	}
	return tiers
}

// documentCanPrivileges are the privileges a document batch decides for its selected can flags, and the signing privilege
// when can.sign is selected.
func documentCanPrivileges(read app.DocumentFaceRead) ([]string, *string) {
	var privileges []string
	if !slices.Contains(read.CanFields, "privileges") {
		// Read also supplies the document field guard, including when can.read was not selected.
		privileges = []string{app.DocumentCanPrivilege("read")}
		for _, field := range read.CanFields {
			if privilege := app.DocumentCanPrivilege(field); privilege != "" && !slices.Contains(privileges, privilege) {
				privileges = append(privileges, privilege)
			}
		}
	}
	if !slices.Contains(read.CanFields, "sign") {
		return privileges, nil
	}
	sign := app.DocumentCanPrivilege("sign")
	return privileges, &sign
}

func documentCreator(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

type documentFaceRead struct {
	faces        []sqlc.ReadDocumentFacesRow
	attestations map[uuid.UUID][]app.Attestation
}

// readDocumentFaces reads the faces and, for the documents whose attestations they allow, their valid ones, newest first.
func readDocumentFaces(ctx context.Context, bound *BoundStore, selection []byte, read app.DocumentFaceRead) (documentFaceRead, error) {
	params := sqlc.ReadDocumentFacesParams{Selection: selection, VersionsKeep: bound.deployment.Documents.VersionsKeep}
	params.CanPrivileges, params.SignPrivilege = documentCanPrivileges(read)
	faces, err := bound.q.ReadDocumentFaces(ctx, params)
	var attested []uuid.UUID
	for _, row := range faces {
		if slices.Contains(row.Allowed, "attestations") {
			attested = append(attested, row.ID)
		}
	}
	if err != nil || len(attested) == 0 {
		return documentFaceRead{faces: faces}, err
	}
	rows, err := bound.q.ReadDocumentAttestations(ctx, sqlc.ReadDocumentAttestationsParams{Subjects: attested, Payloads: read.Payloads})
	result := documentFaceRead{faces, map[uuid.UUID][]app.Attestation{}}
	for _, row := range rows {
		result.attestations[row.SubjectEntityID] = append(result.attestations[row.SubjectEntityID], attestation(row))
	}
	return result, err
}

func assemblePostContent(row *sqlc.ReadPostFaceRow, source app.PostFaceRow, items map[string][]*sqlc.ReadPostFaceRow) (any, error) {
	meta := source.Meta
	switch kind.PostContentProjection(row.ContentKind) {
	case kind.ContentLink:
		links, _ := meta.Facet("core", "link_role."+row.ContentLinkRole).(*[]app.ActorLink)
		if links != nil && len(*links) > 0 {
			return (*links)[0], nil
		}
	case kind.ContentGallery:
		return faceGallery(items["gallery"]), nil
	case kind.ContentPoll:
		if set := pollOptionSet(meta); set != nil {
			ballots, mayName := postPollBallots(source, items["poll_vote"], row.PollVoterActors)
			return facePoll(set, ballots, mayName).WithSettings()
		}
	case kind.ContentContributors:
		return faceContributors(row, source), nil
	case kind.ContentSpaces:
		return faceSpaces(row.PostSettings, row.SelectedIds, items["space"]), nil
	case kind.ContentForm:
		return faceForm(row.ResponseDefaults, items["response"], kind.PostFixedResponse(row.ContentKind))
	case kind.ContentFormAnswers:
		var response app.PostFormResponseContent
		if meta != nil {
			response.Answers = meta.Facet("core", "form_answers")
		}
		return response, nil
	case kind.ContentEvent:
		event := app.EventDocument{StartsAt: row.StartsAt, EndsAt: row.EndsAt, StartsOn: faceDate(row.StartsOn), EndsOn: faceDate(row.EndsOn),
			Timezone: row.Timezone, RollUp: row.RollUp, Title: row.EventTitle, Description: row.EventDescription}
		if item := firstFaceItem(items["event_type"]); item != nil {
			event.Type = item.ItemValue
		}
		event.Location = app.EventLocation(row.EventLocation)
		return event, nil
	}
	return nil, nil
}

func faceContributors(row *sqlc.ReadPostFaceRow, source app.PostFaceRow) app.PostContributorsContent {
	content := app.PostContributorsContent{Settings: row.PostSettings, SelectedIDs: row.SelectedIds, ReferencesOnly: source.ContributorRefsOnly}
	if slices.Contains(source.Allowed, "contributors") {
		content.Entries = make([]app.PostContributor, len(row.ContributorIds))
		for i, id := range row.ContributorIds {
			entry := app.PostContributor{ActorID: id, ActorType: row.ContributorActorTypes[i], Lead: row.ContributorLeads[i]}
			if joined := row.ContributorJoined[i]; joined.Valid {
				entry.JoinedDate = &joined.Time
			}
			content.Entries[i] = entry
		}
	}
	if slices.Contains(source.Allowed, "counts") {
		content.Counts = make([]app.PostContributorCount, len(row.ContributorTypes))
		for i, kind := range row.ContributorTypes {
			content.Counts[i] = app.PostContributorCount{Type: kind, Count: int(row.ContributorTotals[i])}
		}
	}
	return content
}

func assemblePostReactions(rows []*sqlc.ReadPostFaceRow) app.PostReactions {
	slices.SortFunc(rows, func(a, b *sqlc.ReadPostFaceRow) int {
		order := cmp.Or(cmp.Compare(faceValue(a.ItemSortOrder), faceValue(b.ItemSortOrder)),
			compareFaceIDs(faceValue(a.ItemID), faceValue(b.ItemID)))
		if order != 0 || a.ItemReactedAt == nil || b.ItemReactedAt == nil {
			return order
		}
		return cmp.Or(a.ItemReactedAt.Compare(*b.ItemReactedAt), compareFaceIDs(faceValue(a.ItemActor), faceValue(b.ItemActor)))
	})
	var summary app.PostReactions
	for _, row := range rows {
		value := *row.ItemValue
		if !slices.Contains(summary.Allowed, value) {
			summary.Allowed = append(summary.Allowed, value)
		}
		if row.ItemReactedAt != nil {
			summary.Total++
			if idx := slices.IndexFunc(summary.ByEmoji, func(emoji app.PostEmoji) bool { return emoji.Emoji == value }); idx >= 0 {
				summary.ByEmoji[idx].Count++
			} else {
				summary.ByEmoji = append(summary.ByEmoji, app.PostEmoji{Emoji: value, Count: 1})
			}
			if row.ItemActor != nil {
				summary.Actors = append(summary.Actors, app.PostReactor{Actor: *row.ItemActor, Emoji: value, At: *row.ItemReactedAt})
			}
		}
		if row.ItemMine {
			summary.Mine = row.ItemValue
		}
	}
	return summary
}

func faceForm(defaults json.RawMessage, responses []*sqlc.ReadPostFaceRow, responseKind string) (app.PostFormContent, error) {
	form := app.PostFormContent{Questions: json.RawMessage("[]")}
	if len(defaults) > 0 {
		if err := json.Unmarshal(defaults, &form); err != nil {
			return app.PostFormContent{}, err
		}
	}
	form.ResponseCount, form.MyCount = faceResponseCounts(responses, responseKind)
	return form, nil
}

func faceResponseCounts(responses []*sqlc.ReadPostFaceRow, kind string) (readable, own int) {
	for _, item := range responses {
		if kind != "" && faceValue(item.ItemValue) != kind {
			continue
		}
		if item.ItemReadable {
			readable++
		}
		if item.ItemMine {
			own++
		}
	}
	return readable, own
}

func pollOptionSet(meta *app.Meta) *app.MetaChoiceSetRef {
	for _, set := range meta.ChoiceSets("core", "poll_option") {
		if set.ChoiceSet != nil && set.ChoiceSet.InstanceName == "default" {
			return set.ChoiceSet
		}
	}
	return nil
}

func postPollBallots(source app.PostFaceRow, rows []*sqlc.ReadPostFaceRow, mayName bool) ([]app.PollBallot, bool) {
	if p := source.PollBallots; p != nil {
		return p.Votes, p.ReadUsers != nil && *p.ReadUsers
	}
	ballots := make([]app.PollBallot, 0, len(rows))
	for _, row := range rows {
		ballots = append(ballots, app.PollBallot{Option: faceValue(row.ItemID), Actor: row.ItemActor, Mine: row.ItemMine})
	}
	return ballots, mayName
}

func facePoll(set *app.MetaChoiceSetRef, votes []app.PollBallot, mayNameVoters bool) app.PollDocument {
	poll := app.PollDocument{Settings: set.Settings, Options: make([]app.PollChoice, 0, len(set.Values)), MyVotes: []uuid.UUID{}}
	tallies := make(map[uuid.UUID]int, len(set.Values))
	voters := make(map[uuid.UUID]struct{})
	named := make(map[uuid.UUID][]uuid.UUID)
	for _, vote := range votes {
		id := vote.Option
		tallies[id]++
		if vote.Actor != nil {
			voters[*vote.Actor] = struct{}{}
			if mayNameVoters {
				named[id] = append(named[id], *vote.Actor)
			}
		}
		if vote.Mine {
			poll.MyVotes = append(poll.MyVotes, id)
		}
	}
	for _, choice := range set.Values {
		id := faceValue(choice.ID)
		option := app.PollChoice{ID: id, Value: faceValue(choice.Value), SortOrder: faceValue(choice.SortOrder), Votes: tallies[id]}
		if mayNameVoters {
			option.VoterIDs = append([]uuid.UUID{}, named[id]...)
			slices.SortFunc(option.VoterIDs, compareFaceIDs)
		}
		poll.Options = append(poll.Options, option)
	}
	poll.Voters = len(voters)
	slices.SortFunc(poll.MyVotes, compareFaceIDs)
	return poll
}

func faceGallery(items []*sqlc.ReadPostFaceRow) []app.PostGalleryItem {
	slices.SortFunc(items, func(a, b *sqlc.ReadPostFaceRow) int {
		return cmp.Or(cmp.Compare(faceValue(a.ItemSortOrder), faceValue(b.ItemSortOrder)), compareFaceIDs(faceValue(a.ItemActor), faceValue(b.ItemActor)))
	})
	gallery := make([]app.PostGalleryItem, 0, len(items))
	for _, item := range items {
		gallery = append(gallery, app.PostGalleryItem{ID: faceValue(item.ItemID), Mime: faceValue(item.ItemValue),
			Size: faceValue(item.ItemFileSize), Alt: item.ItemDescription})
	}
	return gallery
}

func faceSpaces(settings json.RawMessage, selectedIDs []uuid.UUID, items []*sqlc.ReadPostFaceRow) app.PostSpacesContent {
	slices.SortFunc(items, func(a, b *sqlc.ReadPostFaceRow) int { return cmp.Compare(*a.ItemSortOrder, *b.ItemSortOrder) })
	content := app.PostSpacesContent{Settings: settings, SelectedIDs: selectedIDs, Spaces: []uuid.UUID{}}
	for _, item := range items {
		if item.ItemReadable {
			content.Spaces = append(content.Spaces, *item.ItemID)
		} else {
			content.HasHiddenSpaces = true
		}
	}
	return content
}

func firstFaceItem(items []*sqlc.ReadPostFaceRow) *sqlc.ReadPostFaceRow {
	if len(items) == 0 {
		return nil
	}
	item := slices.MinFunc(items, func(a, b *sqlc.ReadPostFaceRow) int {
		return compareFaceIDs(faceValue(a.ItemID), faceValue(b.ItemID))
	})
	return item
}

func compareFaceIDs(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) }

func faceItemValues(items []*sqlc.ReadPostFaceRow) []string {
	values := make([]string, 0, len(items))
	for _, item := range items {
		values = append(values, faceValue(item.ItemValue))
	}
	slices.Sort(values)
	return values
}

func faceDate(v pgtype.Date) *string {
	if !v.Valid {
		return nil
	}
	selectDate := v.Time.Format(time.DateOnly)
	return &selectDate
}

func faceValue[T any](pointer *T) T {
	if pointer == nil {
		var zero T
		return zero
	}
	return *pointer
}
