package app

import (
	"context"

	"github.com/google/uuid"
)

type Services struct {
	OrganizationVerification *OrganizationVerification

	APIKeys          *APIKeyService
	Subtree          *SubtreeService
	CoreServiceActor uuid.UUID
	Post             *PostService
	SpaceEvents      *SpaceEvents
	MyTasks          *MyTasks
	Document         *DocumentService
	Membership       *MembershipService
	Offers           *OfferService
	MembershipRoles  *MembershipRoleService
	SpaceWrites      *SpaceWriteService
	TemplateWrites   *TemplateWriteService
	References       *ReferenceService
	SpaceCreate      *Creation
	Upload           *UploadService
	// NeverAttachedFiles is core's 24-hour removal of uploads that never became content.
	NeverAttachedFiles *NeverAttachedFileService
	FileDelete         *FileDeleteService
	FileAttach         *FileAttachService
	FileStorage        *FileStorageService
	MatrixAccess       *MatrixAccessService
	Boot               *BootService
	Config             ConfigReader
	Live               LiveEvents
	Viewer             *ViewerService
	ActorAdmission     *ActorResolver
	Guard              *AuthzGuard
	Ops                *OpsService
	Search             *SearchService
	Plan               *PlanService
	Promotion          *PromotionService
	ContactMessage     *ContactMessageService
	Actor              *ActorService
	Notifications      *NotificationService
	Settings           *SettingsService
	Links              *LinkService
	ActivityRead       *ActivityRead
	SpaceTags          interface {
		ReadSpaceTags(context.Context, uuid.UUID, *uuid.UUID) ([]TagCount, error)
	}
	ActorAdmin        *ActorAdminService
	DeletePreflight   *DeletePreflightService
	ActorLifecycle    *ActorLifecycle
	SupportReset      *SecondFactorResetService
	AuditRead         *AuditReadService
	IdentityRead      *IdentityReadService
	EmailChange       *EmailChangeService
	ActorDirectory    *ActorDirectory
	Comments          *NativeCommentsService
	ConversationReset *ConversationResetService
}

type TagCount struct {
	Tag   string
	Count int
}
