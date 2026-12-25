package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/collab"
	"github.com/alkem-io/server-go/internal/adapter/geoapify"
	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/hydra"
	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/trust"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/bootstrap"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/devtoken"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/logging"
	"github.com/alkem-io/server-go/internal/reporting"
	"github.com/alkem-io/server-go/internal/search"
	"github.com/alkem-io/server-go/internal/secretbox"
)

type spacesServices struct {
	*app.Services
	actorLifecycle       *app.ActorLifecycleConsumer
	outbox               coreOutbox
	notificationDelivery *app.NotificationDeliveryWorker
	notificationOptions  json.RawMessage
	vcInvocations        app.VCInvocations
}

func buildSpacesServices(ctx context.Context, pool *pgxpool.Pool, store *postgres.Store, cfg *config.Config, logger *zap.Logger) (*spacesServices, error) {
	coreActor, err := coreServiceActor(ctx, store)
	if err != nil {
		return nil, err
	}
	provider := kratos.NewClient(cfg.Identity.KratosAdminURL, cfg.Identity.KratosPublicURL, cfg.Policy.Identity.OIDCProviders...)
	reports, err := contributionReporting(store, cfg.Reporting, coreActor)
	if err != nil {
		return nil, logging.Diagnostic("initialize contribution reporting").Annotate(err)
	}
	geocoding := &app.GeocodingConsumer{Actor: coreActor, Read: store.AboutLocationToGeocode, Store: store.StoreAboutCoordinates}
	if cfg.Geocoding != nil {
		geocoding.Find = (geoapify.Client{Endpoint: cfg.Geocoding.Endpoint, APIKey: cfg.Geocoding.APIKey,
			HTTP: &http.Client{Timeout: 5 * time.Second}}).Geocode
	}
	vcStore := &postgres.VCInvocationStore{Store: store, OpenSecret: config.OpenPersonaSecret}
	vcInvocations := app.VCInvocations{Repository: vcStore, Actor: coreActor}
	issuer := hydra.NewClient(cfg.Identity.HydraAdminURL, cfg.Identity.OIDC.IssuerURL)
	lifecycle := &app.ActorLifecycleConsumer{
		CoreServiceActor: coreActor, Repository: store, Provider: provider, Hydra: issuer,
	}
	ops := &app.OpsService{Store: store, Access: store.Credentials(), GeocodingEnabled: geocoding.Find != nil,
		LookupIdentityBinding: store.IdentityCaptureBinding, DeleteIdentity: lifecycle.DeleteProviderIdentity}
	handlers := map[string]app.ConsumerHandler{
		app.GeocodingCapability:        geocoding,
		app.VCInvocationHandler:        vcInvocations,
		reporting.Capability:           reports,
		app.ActivityHandlerName:        app.NewActivityConsumer(store, coreActor, logger),
		app.InvitationClaimHandlerName: &app.InvitationClaimConsumer{Repo: store, Actor: coreActor},
		app.ActorLifecycleHandlerName:  lifecycle,
		app.MatrixRevocationHandler:    &app.OIDCProvider{Hydra: issuer, Devices: store.DeviceGrants(), Logger: logger},
		app.NotificationHandlerName: &app.NotificationConsumer{
			Apply: store.MaterializeNotification, Actor: coreActor, Logger: logger, Origin: cfg.Identity.PublicBaseURL,
		},
	}
	registryContext := app.WithActor(ctx, app.ActorContext{Requester: coreActor, Effective: coreActor})
	query, indexing, err := searchServices(registryContext, store, cfg, logger)
	if err != nil {
		return nil, err
	}
	handlers[search.ProjectionCapability], handlers[search.ReindexCapability] = indexing, indexing
	registry, err := postgres.LoadRegistry(ctx, pgscope.New(pool), kind.GeneratedMirror(), handlers)
	if err != nil {
		return nil, logging.Diagnostic("registry").Wrap(err)
	}
	if err := registry.ValidateMentionableActorKinds(cfg.Policy.Matrix.MentionableActorKinds); err != nil {
		return nil, logging.Diagnostic("validate Matrix mentionable actor kinds").Wrap(err)
	}
	var disabled []string
	if cfg.Reporting == nil {
		disabled = append(disabled, reporting.Capability)
	}
	if cfg.Notifications.Disabled {
		disabled = append(disabled, app.NotificationCapability)
	}
	if indexing == nil {
		disabled = append(disabled, search.ProjectionCapability, search.ReindexCapability)
	}
	registry.DisableOutboxBindings(disabled...)
	store.SetRegistry(registry)
	logger.Info("registry loaded", zap.Int("bindings", len(registry.Bindings)))
	viewer := &app.ViewerService{Reader: store, Accounts: store}
	var matrixAccess *app.MatrixAccessService
	if cfg.Matrix.ServerName != "" {
		ids := matrixclient.MatrixIDs{Server: cfg.Matrix.ServerName, System: coreActor}
		vcStore.Renderer = matrixclient.Envelopes{IDs: ids}
		matrixAccess = &app.MatrixAccessService{UserID: ids.User, SessionBaseURL: cfg.MatrixSessionBaseURL()}
		viewer.MatrixAccess = matrixAccess
	}
	reader := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	viewer.Subtree = reader
	documents, err := documentService(store, cfg.DocumentOpen, cfg.Identity.PublicBaseURL, logger)
	if err != nil {
		return nil, logging.Diagnostic("initialize document services").Wrap(err)
	}
	attachments := &app.FileAttachService{Repository: store}
	ops.AvatarRepairTarget, ops.AvatarAttachments = store.AvatarRepairTarget, attachments
	ops.AvatarPicture, ops.AvatarFiles = provider.AvatarPicture, documents.Files
	ops.RepairFileReferences = func(ctx context.Context) (map[string]app.FileReferenceRepairCount, error) {
		return store.RepairFileReferences(ctx, documents.Files)
	}
	documents.Identities = provider
	upload, err := uploadService(store, cfg)
	if err != nil {
		return nil, logging.Diagnostic("initialize file upload signing").Wrap(err)
	}
	editSchemas, err := store.CompilePostEditSchemas(registryContext)
	if err != nil {
		return nil, logging.Diagnostic("post edit declarations").Wrap(err)
	}
	boot := &app.BootService{Reader: reader, Repository: store, Domain: cfg.Public.Domain, Documents: documents}
	query.Boot = boot
	documents.Page = boot.DocumentPage // where a signing return lands
	posts := &app.PostService{Repository: store, Boot: boot, Tx: store, Schemas: registry.Schemas, EditSchemas: editSchemas}
	reader.Posts = posts
	vcInvocations.Posts = posts
	mac := hmac.New(sha256.New, devtoken.DecodeKey(cfg.Identity.Session.SigningKey))
	_, _ = mac.Write([]byte("alkemio/notification-preview/continuation/v1"))
	previewKey, err := secretbox.NewKey(app.MCPCursorKeyVersion, mac.Sum(nil))
	if err != nil {
		return nil, logging.Diagnostic("initialize notification preview continuation").Wrap(err)
	}
	services := &app.Services{
		ConversationReset:        &app.ConversationResetService{Repository: store},
		OrganizationVerification: &app.OrganizationVerification{Write: store.WithOrganizationVerification},

		APIKeys:  &app.APIKeyService{List: store.ListAPIKeys, Lookup: store.LookupLiveAPIKey, Write: store.WithAPIKey, Resolve: &app.ActorResolver{Actors: store}},
		Post:     posts,
		Document: documents,
		Upload:   upload,
		NeverAttachedFiles: &app.NeverAttachedFileService{Repository: store, Interval: cfg.Policy.Shared.FileCache.ReconcileInterval,
			Logger: logger},
		FileDelete:       &app.FileDeleteService{Repository: store},
		FileAttach:       attachments,
		FileStorage:      &app.FileStorageService{Repository: store},
		CoreServiceActor: coreActor,
		Subtree:          reader,
		ActivityRead:     &app.ActivityRead{Repo: store, Reader: reader},
		SpaceTags:        store,
		Boot:             boot,
		Viewer:           viewer,
		ActorAdmission:   &app.ActorResolver{Actors: store},
		Notifications:    &app.NotificationService{Repo: store.Notifications(), Origin: cfg.Identity.PublicBaseURL, PreviewCursorKey: previewKey},
		MatrixAccess:     matrixAccess,
		SpaceCreate:      &app.Creation{Repo: store, Documents: documents, SealSecret: config.SealPersonaSecret},
		ActorDirectory:   &app.ActorDirectory{Repo: store, Reader: store, MentionRooms: store},
		DeletePreflight:  &app.DeletePreflightService{Repo: store, Reader: store},
		ActorLifecycle:   &app.ActorLifecycle{Repository: store},
		ActorAdmin:       &app.ActorAdminService{Repo: store},
		Ops:              ops,
		Search:           query,
		AuditRead:        &app.AuditReadService{Repo: store, Reader: store},
		IdentityRead:     &app.IdentityReadService{Access: store.Credentials(), Provider: provider},
		Plan:             &app.PlanService{Repo: store.Plans(), Guard: &app.AuthzGuard{Access: store.Credentials(), Logger: logger}},
		Promotion:        &app.PromotionService{Write: store.WithPromotion},
		ContactMessage:   &app.ContactMessageService{Tx: store, Acting: store},
		Guard:            &app.AuthzGuard{Access: store.Credentials(), Logger: logger},
		Offers:           &app.OfferService{Repository: store, CoreServiceActor: coreActor},
		MembershipRoles:  &app.MembershipRoleService{Tx: store, Candidates: store, Reader: store},
		Membership: &app.MembershipService{Repository: store, Repo: store, Reader: store, Boot: &app.BootService{Reader: reader, Repository: store, Domain: cfg.Public.Domain, Documents: documents},
			Guard: &app.AuthzGuard{Access: store.Credentials(), Logger: logger}},
		TemplateWrites: &app.TemplateWriteService{Tx: store, Snapshot: store, Documents: documents},
		SpaceWrites:    &app.SpaceWriteService{Tx: store},
		Settings:       &app.SettingsService{Tx: store},
		Links:          &app.LinkService{Tx: store},
		References:     &app.ReferenceService{Tx: store},
		SpaceEvents:    &app.SpaceEvents{Repo: store, Reader: reader},
		MyTasks:        &app.MyTasks{Repo: store, Reader: reader},
	}
	services.Actor = &app.ActorService{Repo: store.Actors(), Guard: services.Guard, Attributes: store, Settings: services.Settings}
	ops.Guard = services.Guard
	ops.SearchEnabled = indexing != nil
	return &spacesServices{Services: services, actorLifecycle: lifecycle, vcInvocations: vcInvocations, notificationOptions: registry.TypeOption("platform", "notifications"), outbox: coreOutbox{
		bindings: registry.Bindings, handlers: handlers, deadLetters: store,
		backoff: cfg.CapabilityConsumerBackoff, search: indexing, vcCompletion: vcInvocations.Complete,
	}}, nil
}

func (s *spacesServices) bootstrap(ctx context.Context, store *postgres.Store, cfg *config.Config, logger *zap.Logger) error {
	if err := bootstrap.Run(ctx, store, cfg.Bootstrap, s.CoreServiceActor, logger); err != nil {
		return logging.Diagnostic("database bootstrap").Wrap(err)
	}
	// A temporary repair must not keep Core from starting: it runs again at the next start.
	if err := store.RepairImportedGroupAdmins(ctx, s.CoreServiceActor, logger); err != nil {
		logger.Error("imported group admin sweep failed", zap.Error(err))
	}
	return s.loadPublicConfig(ctx, store, cfg)
}

func (s *spacesServices) loadPublicConfig(ctx context.Context, store *postgres.Store, cfg *config.Config) error {
	var matrix app.ConfigMatrix
	if cfg.Matrix.ServerName != "" {
		matrix = app.ConfigMatrix{
			HomeserverURL: cfg.Matrix.PublicHomeserverURL, ServerName: cfg.Matrix.ServerName, SessionBaseURL: cfg.MatrixSessionBaseURL(),
		}
	}
	publicConfig, err := app.NewPublicConfig(ctx, store, app.ConfigOptions{
		Matrix:         matrix,
		Authentication: app.ConfigAuthentication{KratosPublicURL: cfg.Public.KratosPublicBaseURL, Issuer: cfg.Identity.OIDC.IssuerURL},
		AuthProviders:  cfg.Public.Boot.AuthProviders,
		VAPIDPublicKey: cfg.Public.Boot.VAPIDPublicKey,
		Links:          cfg.Public.Boot.Links,
		Telemetry:      cfg.Public.Boot.Telemetry,
		Geo:            cfg.Public.Boot.Geo,
		Versions:       cfg.Public.Boot.Versions,
	})
	if err != nil {
		return logging.Diagnostic("public configuration").Wrap(err)
	}
	delivery, err := notificationDeliveryWorker(ctx, store, s.outbox.bindings, cfg.Notifications, cfg.Public.Boot.VAPIDPublicKey, cfg.Identity.PublicBaseURL, publicConfig.BlocksNotificationEmail)
	if err != nil {
		return logging.Diagnostic("notification transports").Wrap(err)
	}
	if delivery != nil {
		policy := &delivery.Policy
		if err := json.Unmarshal(s.notificationOptions, policy); err != nil || policy.Attempts <= 0 || policy.MaxAgeSeconds <= 0 {
			return logging.Diagnostic("notification delivery requires positive attempts and delivery_max_age_seconds")
		}
	}
	s.Config = publicConfig
	s.notificationDelivery = delivery
	return nil
}

// documentService composes openDocument and the document faces: the file container's moved wopi-service for WOPI documents
// and core's collab session signer, each answering UNAVAILABLE while unconfigured.
func documentService(store *postgres.Store, settings config.DocumentOpen, origin string, logger *zap.Logger) (*app.DocumentService, error) {
	documents := &app.DocumentService{FileOrigin: origin, Tx: store, Sessions: store, Signing: store, Guard: &app.AuthzGuard{Access: store.Credentials(), Logger: logger}}
	if settings.CollabEditURL != "" {
		documents.CollabContent = collab.NewWhiteboardEditor(settings.CollabEditURL)
	}
	if settings.FileInternalURL != "" {
		editor := httpadapter.NewWOPIEditorClient(settings.FileInternalURL)
		documents.WOPI = editor
		documents.Preview = func(ctx context.Context, id uuid.UUID) {
			if err := editor.SchedulePreview(ctx, id); err != nil {
				logger.Warn("could not schedule Office preview", zap.Stringer("document_id", id), zap.Error(err))
			}
		}
		documents.Files = httpadapter.NewFileIngestClient(settings.FileInternalURL)
		documents.Trust = trust.New(settings.FileInternalURL) // the gateway cmd/file mounts beside it
	} else {
		logger.Warn("FILE_INTERNAL_URL is not set: WOPI documents cannot be opened or created blank")
	}
	if settings.Collab != nil {
		signer, err := httpadapter.NewCollabTokenSigner(settings.Collab.KeyID, settings.Collab.PrivateKey, settings.Collab.TTL)
		if err != nil {
			return nil, err
		}
		documents.Collab = &collab.Sessions{PublicBase: settings.Collab.PublicBase, TTL: settings.Collab.TTL, Signer: signer}
	} else {
		logger.Warn("COLLAB_PUBLIC_BASE_URL is not set: collaborative documents cannot be opened")
	}
	return documents, nil
}

// uploadService signs requestUpload's tokens with the dedicated upload key; core does not start without it.
func uploadService(store *postgres.Store, cfg *config.Config) (*app.UploadService, error) {
	kid, key, err := config.UploadSigningKey()
	if err != nil {
		return nil, err
	}
	signer, err := httpadapter.NewUploadTokenSigner(kid, key)
	if err != nil {
		return nil, err
	}
	return &app.UploadService{Repository: store, Signer: signer, MaxFileSize: cfg.Public.Boot.Storage.MaxFileSize}, nil
}
