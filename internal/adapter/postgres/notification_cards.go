package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/kind"
)

// NotificationCards reads a card inbox page and the faces of its first rows' references in the read's opening statement
// (#467), when the selection is inside the card envelope (cardFaces); it answers nil for any other selection. The faces'
// verdicts then decide in Go which fields each post shows, and the posts' content is read after it.
func (r *notificationRepo) NotificationCards(ctx context.Context, recipient uuid.UUID, query app.NotificationInboxQuery, selection app.SpaceSelection) (*app.NotificationCardPage, error) {
	// the keys are the page's references, which the statement finds itself: a keyed read with no root
	keyed := app.SubtreeQuery{Keyed: true, IDs: []uuid.UUID{}, Selection: selection}
	params, fields := r.s.fullPageParams(&keyed, nil, nil, 0)
	if !cardFaces(params) {
		return nil, nil
	}
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (*app.NotificationCardPage, error) {
		card := cardFacesParams(params)
		rows, err := bound.q.NotificationCards(ctx, sqlc.NotificationCardsParams{
			Recipient: recipient, InboxDays: bound.deployment.Inbox.Days, InboxCap: bound.deployment.Inbox.Cap, Privilege: sqlc.AuthzPrivilege(credential.PrivilegeRead().String()),
			ContactSource: kind.ContactNotificationSourceKind, PageLimit: query.Limit, Categories: query.Categories, States: query.States, Space: query.Space,
			AfterCreated: query.AfterCreated, AfterID: query.AfterID, WithMessageText: query.MessageText, WithMessageMediaKind: query.MessageMediaKind, WithPayload: query.Payload,
			Fields: card.Fields, Can: card.Can, ActorFields: card.ActorFields, Parents: card.Parents, CommentRooms: card.CommentRooms, ReferencePaths: card.ReferencePaths,
			MetaTiers: card.MetaTiers, MetaChoiceTypes: card.MetaChoiceTypes, MetaLinkTiers: card.MetaLinkTiers, MetaSections: card.MetaSections, MetaChoices: card.MetaChoices,
			MetaLinks: card.MetaLinks, MetaLinkFiles: card.MetaLinkFiles,
		})
		if err != nil {
			return nil, fmt.Errorf("notification cards: %w", mapErr(err))
		}
		page := &app.NotificationCardPage{}
		var faces []sqlc.ReadSubtreePageRow
		for i := range rows {
			r := &rows[i]
			if r.HasNotification {
				row, err := notificationRow(sqlc.NotificationInboxRow{ID: r.NotificationID, Type: r.NotificationType, Category: r.NotificationCategory,
					Payload: r.NotificationPayload, State: r.NotificationState, CreatedAt: r.NotifiedAt, ReadAt: r.NotificationReadAt, ContactBody: r.ContactBody,
					HasContact: r.HasContact, MessageText: r.MessageText, HasMessageText: r.HasMessageText, MessageMediaType: r.MessageMediaType, MessageFilename: r.MessageFilename})
				if err != nil {
					return nil, err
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
			}
		}
		// the selection as the face read projects it (fullPageParams adds the facets a post's content reads)
		if page.Listing, err = r.s.decodeSubtreePage(faces, fields, keyed.Selection); err != nil {
			return nil, err
		}
		registerStanding(ctx, page.Listing.Headers, keyed.Selection)
		return page, readPageExtras(ctx, bound, page.Listing.Headers, fields, keyed.Selection)
	})
}
