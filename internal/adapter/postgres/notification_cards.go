package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/kind"
)

// NotificationCards reads a card inbox page and every face its first rows' cards show in the read's opening statement
// (#467), when the selection is inside the card envelope (cardFaces); it answers nil for any other selection. The post and
// document faces the page's assembly then asks are served from the statement's rows (cardFaceRows), so the page runs no
// further statement.
func (r *notificationRepo) NotificationCards(ctx context.Context, recipient uuid.UUID, query app.NotificationInboxQuery, read app.NotificationCardRead) (*app.NotificationCardPage, error) {
	// the keys are the page's references, which the statement finds itself: a keyed read with no root
	keyed := app.SubtreeQuery{Keyed: true, IDs: []uuid.UUID{}, Selection: read.Selection}
	params, fields := r.s.fullPageParams(&keyed, nil, nil, 0)
	held, scoped := ctx.Value(cardFacesKey{}).(*cardFaceRows)
	if !cardFaces(params) {
		return nil, nil
	}
	if !scoped {
		return nil, fmt.Errorf("card faces outside a read scope: %w", domain.ErrUnavailable)
	}
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (*app.NotificationCardPage, error) {
		tiers, err := json.Marshal(r.s.documentTiers(read.DocumentFields))
		if err != nil {
			return nil, err
		}
		card := cardFacesParams(params)
		privileges, sign := documentCanPrivileges(read.Documents)
		rows, err := bound.q.NotificationCards(ctx, sqlc.NotificationCardsParams{
			Recipient: recipient, InboxDays: bound.deployment.Inbox.Days, InboxCap: bound.deployment.Inbox.Cap, Privilege: sqlc.AuthzPrivilege(credential.PrivilegeRead().String()),
			ContactSource: kind.ContactNotificationSourceKind, PageLimit: query.Limit, Categories: query.Categories, States: query.States, Space: query.Space,
			AfterCreated: query.AfterCreated, AfterID: query.AfterID, WithMessageText: query.MessageText, WithMessageMediaKind: query.MessageMediaKind, WithPayload: query.Payload,
			Fields: card.Fields, Can: card.Can, ActorFields: card.ActorFields, Parents: card.Parents, CommentRooms: card.CommentRooms, ReferencePaths: card.ReferencePaths,
			MetaTiers: card.MetaTiers, MetaChoiceTypes: card.MetaChoiceTypes, MetaLinkTiers: card.MetaLinkTiers, MetaSections: card.MetaSections, MetaChoices: card.MetaChoices,
			MetaLinks: card.MetaLinks, PostFields: read.PostFields, DocumentFields: read.DocumentFields, DocumentTiers: tiers, CanPrivileges: privileges, SignPrivilege: sign,
			VersionsKeep: bound.deployment.Documents.VersionsKeep,
		})
		if err != nil {
			return nil, fmt.Errorf("notification cards: %w", mapErr(err))
		}
		page, faces, err := held.hold(rows, read)
		if err != nil {
			return nil, err
		}
		// the selection as the face read projects it (fullPageParams adds the facets a post's content reads)
		if page.Listing, err = r.s.decodeSubtreePage(faces, fields, keyed.Selection); err != nil {
			return nil, err
		}
		registerStanding(ctx, page.Listing.Headers, keyed.Selection)
		return page, readPageExtras(ctx, bound, page.Listing.Headers, fields, keyed.Selection)
	})
}

type cardFacesKey struct{}

// cardFaceRows are the post and document faces a read scope's card statement read with its page: the posts the reader may
// READ, each with the selected face fields its tier allows and its sets' choices, and the content documents of those whose
// tier allows content. The scope's face reads are served from them and fail closed on a request they do not cover.
type cardFaceRows struct {
	mu        sync.Mutex
	read      *app.NotificationCardRead
	allowed   map[uuid.UUID][]string // each READ post's face fields as the statement read them
	posts     []sqlc.ReadPostFaceRow
	documents []sqlc.ReadDocumentFacesRow
}

// heldCardFaces is the read scope's card statement rows, once it has read them.
func heldCardFaces(ctx context.Context) *cardFaceRows {
	held, _ := ctx.Value(cardFacesKey{}).(*cardFaceRows)
	if held == nil {
		return nil
	}
	held.mu.Lock()
	defer held.mu.Unlock()
	if held.read == nil {
		return nil
	}
	return held
}

// hold splits the statement's paired rows into the page, its card faces and the post and document faces it keeps.
func (h *cardFaceRows) hold(rows []sqlc.NotificationCardsRow, read app.NotificationCardRead) (*app.NotificationCardPage, []sqlc.ReadSubtreePageRow, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	page := &app.NotificationCardPage{}
	var faces []sqlc.ReadSubtreePageRow
	h.read, h.allowed, h.posts, h.documents = &read, map[uuid.UUID][]string{}, nil, nil
	for i := range rows {
		r := &rows[i]
		if r.HasNotification {
			row, err := notificationRow(sqlc.NotificationInboxRow{ID: r.NotificationID, Type: r.NotificationType, Category: r.NotificationCategory,
				Payload: r.NotificationPayload, State: r.NotificationState, CreatedAt: r.NotifiedAt, ReadAt: r.NotificationReadAt, ContactBody: r.ContactBody,
				HasContact: r.HasContact, MessageText: r.MessageText, HasMessageText: r.HasMessageText, MessageMediaType: r.MessageMediaType, MessageFilename: r.MessageFilename})
			if err != nil {
				return nil, nil, err
			}
			page.Rows = append(page.Rows, row)
		}
		if r.HasFace {
			faces = append(faces, sqlc.ReadSubtreePageRow{FiltersValid: r.FiltersValid, CursorValid: r.CursorValid, RootVisible: r.RootVisible, Ended: r.Ended, OrderName: r.OrderName,
				Rank: r.Rank, ID: r.ID, Link: r.Link, Held: r.Held, EntityType: r.EntityType,
				Ref: r.Ref, Handle: r.Handle, CreatedAt: r.CreatedAt, DisplayName: r.DisplayName, Tagline: r.Tagline,
				ProfileDescription: r.ProfileDescription, ProfileLocation: r.ProfileLocation, AvatarFileID: r.AvatarFileID, AvatarAlt: r.AvatarAlt, BannerFileID: r.BannerFileID,
				BannerAlt: r.BannerAlt, BannerWideFileID: r.BannerWideFileID, BannerWideAlt: r.BannerWideAlt, CardFileID: r.CardFileID, CardAlt: r.CardAlt,
				BannerMetadata: r.BannerMetadata, Privileges: r.Privileges, AllowedFields: r.AllowedFields, CanKnown: r.CanKnown, CanTrue: r.CanTrue,
				Status: r.Status, Depth: r.Depth, IsContentPublic: r.IsContentPublic, Pinned: r.Pinned, SortOrder: r.SortOrder,
				MemberCount: r.MemberCount, OwnRoles: r.OwnRoles, LeadIds: r.LeadIds, UrlParts: r.UrlParts, UrlRoot: r.UrlRoot,
				LocatorDepth: r.LocatorDepth, Settings: r.Settings, HostID: r.HostID, Total: r.Total, UndeclaredFields: r.UndeclaredFields,
				MaskedLeaves: r.MaskedLeaves, HandlePolicy: r.HandlePolicy, TemplateReady: r.TemplateReady, MetaFlags: r.MetaFlags, HomeID: r.HomeID,
				AvatarLocator: r.AvatarLocator, FirstName: r.FirstName, LastName: r.LastName, Email: r.Email, Phone: r.Phone,
				ChildAdmitted: r.ChildAdmitted, TemplateKind: r.TemplateKind, BodyID: r.BodyID, ProviderID: r.ProviderID, ContentKind: r.ContentKind,
				StageID: r.StageID, StageName: r.StageName, ActivityScore: r.ActivityScore, Entitlements: r.Entitlements, VideoCallRoom: r.VideoCallRoom,
				VideoCallBase: r.VideoCallBase, AllowCallouts: r.AllowCallouts, AllowGuests: r.AllowGuests, AllowPlatformSupportAsAdmin: r.AllowPlatformSupportAsAdmin, AllowSubspaces: r.AllowSubspaces,
				InheritMembership: r.InheritMembership, MembershipPolicy: r.MembershipPolicy, SubspaceInvites: r.SubspaceInvites, Guidelines: r.Guidelines, ApplicationForm: r.ApplicationForm,
				ParentRightsPolicy: r.ParentRightsPolicy, LastParticipatedAt: r.LastParticipatedAt, MetaOwner: r.MetaOwner, MetaCarrier: r.MetaCarrier, MetaKey: r.MetaKey,
				MetaItem: r.MetaItem, MetaOrder: r.MetaOrder, MetaValue: r.MetaValue, MetaText: r.MetaText, MetaDetail: r.MetaDetail,
				MetaURI: r.MetaURI, MetaFileID: r.MetaFileID, MetaFileMime: r.MetaFileMime, MetaFileSize: r.MetaFileSize, RoomKind: r.RoomKind,
				RoomMessageCount: r.RoomMessageCount, RoomLastMessageAt: r.RoomLastMessageAt, Promote: r.Promote, Tags: r.Tags, ProfileNames: r.ProfileNames,
				ProfileValues: r.ProfileValues, Archived: r.Archived, SubspaceSidebarPhase: r.SubspaceSidebarPhase, SubspaceSidebar: r.SubspaceSidebar})
			if r.ID != nil && r.EntityType.AuthzEntityType == "post" && slices.Contains(r.Privileges, "READ") {
				h.allowed[*r.ID] = slices.DeleteFunc(slices.Clone(read.PostFields), func(field string) bool { return !slices.Contains(r.AllowedFields, field) })
			}
		}
		if r.HasPostFace {
			h.posts = append(h.posts, sqlc.ReadPostFaceRow{ID: r.PostID, HasPost: r.PostHasPost, ContentKind: r.PostContentKind, ResponseKind: r.PostResponseKind, ResponsePolicy: r.PostResponsePolicy,
				ResponseReaders: r.PostResponseReaders, ResponseDefaults: r.PostResponseDefaults, PostSettings: r.PostPostSettings, CommentsEnabled: r.PostCommentsEnabled, ParentPostID: r.PostParentPostID,
				PostStatus: r.PostPostStatus, PublishedAt: r.PostPublishedAt, UpdatedAt: r.PostUpdatedAt, ContentLinkRole: r.PostContentLinkRole, StartsAt: r.PostStartsAt,
				EndsAt: r.PostEndsAt, StartsOn: r.PostStartsOn, EndsOn: r.PostEndsOn, Timezone: r.PostTimezone, RollUp: r.PostRollUp,
				EventTitle: r.PostEventTitle, EventDescription: r.PostEventDescription, EventLocation: r.PostEventLocation, ReadUsers: r.PostReadUsers, ReadUsersKnown: r.PostReadUsersKnown,
				ItemKind: r.PostItemKind, ItemID: r.PostItemID, ItemActor: r.PostItemActor, ItemValue: r.PostItemValue, ItemDescription: r.PostItemDescription,
				ItemSortOrder: r.PostItemSortOrder, ItemUri: r.PostItemUri, ItemTitle: r.PostItemTitle, ItemFileSize: r.PostItemFileSize, ItemReadable: r.PostItemReadable,
				ItemMine: r.PostItemMine, ItemReactedAt: r.PostItemReactedAt, SelectedIds: r.PostSelectedIds, ContributorIds: r.PostContributorIds, ContributorActorTypes: r.PostContributorActorTypes,
				ContributorLeads: r.PostContributorLeads, ContributorJoined: r.PostContributorJoined, ContributorTypes: r.PostContributorTypes, ContributorTotals: r.PostContributorTotals, ReactionActors: r.PostReactionActors,
				PollVoterActors: r.PostPollVoterActors})
		}
		if r.HasDocumentFace {
			h.documents = append(h.documents, sqlc.ReadDocumentFacesRow{ID: r.DocumentID, Parent: r.DocumentParent, Handle: r.DocumentHandle, DocType: r.DocumentDocType, Role: r.DocumentRole,
				UpdatedAt: r.DocumentUpdatedAt, ContentVersion: r.DocumentContentVersion, DraftExpiresAt: r.DocumentDraftExpiresAt, Allowed: r.DocumentAllowed, CreatedBy: r.DocumentCreatedBy,
				PreviewSettings: r.DocumentPreviewSettings, Engine: r.DocumentEngine, UpdatePolicy: r.DocumentUpdatePolicy, Writable: r.DocumentWritable, SigningEntitled: r.DocumentSigningEntitled,
				Privileges: r.DocumentPrivileges, Keep: r.DocumentKeep, ContentFileID: r.DocumentContentFileID, ContentFileMime: r.DocumentContentFileMime, ContentFileSize: r.DocumentContentFileSize,
				PreviewID: r.DocumentPreviewID, PreviewMime: r.DocumentPreviewMime, PreviewSize: r.DocumentPreviewSize})
		}
	}
	return page, faces, nil
}

// postFaces serves a post face read of the posts the statement read: the same fields, and each post read with at least the
// fields the read asks. A read of posts the statement did not read (a later reference's) is not served, and one mixing both
// fails closed.
func (h *cardFaceRows) postFaces(rows []postFaceInput, fields []string, readUsers *bool) ([]sqlc.ReadPostFaceRow, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// the statement read each held post for the card read's fields, with no ballots, contributor types or loaded links
	asked, held := map[uuid.UUID]bool{}, false
	covered := slices.Equal(fields, h.read.PostFields) && readUsers == nil
	for _, row := range rows {
		allowed, read := h.allowed[row.ID]
		asked[row.ID], held = read, held || read
		covered = covered && read && row.PollBallots == nil && len(row.ContributorTypes)+len(row.LoadedLinks) == 0 &&
			!slices.ContainsFunc(row.Allowed, func(field string) bool { return !slices.Contains(allowed, field) })
	}
	if !held {
		return nil, false, nil
	}
	if !covered {
		return nil, true, fmt.Errorf("post faces outside the card read: %w", domain.ErrUnavailable)
	}
	var result []sqlc.ReadPostFaceRow
	for _, row := range h.posts {
		if asked[row.ID] {
			result = append(result, row)
		}
	}
	return result, true, nil
}

// documentFaces serves a content document read for posts the statement read: the card's document fields and can flags, for
// posts whose tier allows content. Like postFaces, a read of other posts is not served and a mixed one fails closed.
func (h *cardFaceRows) documentFaces(input []documentInput, read app.DocumentFaceRead) (documentFaceRead, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	held := 0
	for _, row := range input {
		if _, faced := h.allowed[row.ID]; faced {
			held++
		}
	}
	if held == 0 {
		return documentFaceRead{}, false, nil
	}
	owners := map[uuid.UUID]bool{}
	for _, row := range input {
		allowed, faced := h.allowed[row.ID]
		if !faced || !row.ContentDocument || !slices.Contains(allowed, "content") || !slices.Equal(row.Allowed, h.read.DocumentFields) ||
			!slices.Equal(read.CanFields, h.read.Documents.CanFields) || read.Payloads != h.read.Documents.Payloads || slices.Contains(row.Allowed, "attestations") {
			return documentFaceRead{}, true, fmt.Errorf("document face %s outside the card read: %w", row.ID, domain.ErrUnavailable)
		}
		owners[row.ID] = true
	}
	var faces []sqlc.ReadDocumentFacesRow
	for _, row := range h.documents {
		if row.Parent != nil && owners[*row.Parent] {
			faces = append(faces, row)
		}
	}
	return documentFaceRead{faces: faces}, true, nil
}
