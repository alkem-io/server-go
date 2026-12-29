package app

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type FoundationViewer struct {
	Actor     *NodeHeader
	Headers   BootDocument
	Language  *string
	HomeSpace *NodeHeader
}

type ViewerCredentials struct {
	CredentialTypes, OIDCProviders []string
}

type userCredentialReader interface {
	ReadViewerCredentials(context.Context, uuid.UUID) (ViewerCredentials, error)
}

func isUserCredentialField(field string) bool {
	return field == "credentialTypes" || field == "oidcProviders"
}

func (n *NodeHeader) canReadUserCredential(field string) bool {
	return isUserCredentialField(field) && n.Details.ReadFieldVerdicts[field]
}

func (n *NodeHeader) withUserCredentials(ctx context.Context, fields []string, reader userCredentialReader) (*NodeHeader, error) {
	if !n.FaceVisible() || n.Type != "user" || !slices.ContainsFunc(fields, isUserCredentialField) {
		return n, nil
	}
	face := *n // Keep the projection on the point face when the same User also appears as a nested face.
	var credentials ViewerCredentials
	var err error
	if slices.ContainsFunc(fields, n.canReadUserCredential) {
		credentials, err = reader.ReadViewerCredentials(ctx, n.ID)
	}
	if !n.canReadUserCredential("credentialTypes") {
		credentials.CredentialTypes = nil
	}
	if !n.canReadUserCredential("oidcProviders") {
		credentials.OIDCProviders = nil
	}
	face.Details.ViewerCredentials = &credentials
	return &face, err
}

type ViewerRecentSelection struct {
	First int
	SpaceSelection
}

type ViewerDocument struct {
	ID       uuid.UUID
	Identity *FoundationViewer
	Recent   *SubtreePage
	Session  SessionInfo
	Account  *ViewerAccount // Viewer.account when selected and readable
	// Viewer.platformRoles and platformPrivileges when selected; anonymous holds no credential and no platform grant admits
	// the anonymous audience, so it reads none
	PlatformRoles, PlatformPrivileges []string
	Matrix                            *MatrixAccess
}

type ViewerService struct {
	Reader   SubtreeRepository
	Subtree  *SubtreeService
	Accounts interface {
		ReadActorAccounts(ctx context.Context, actors, hosted []uuid.UUID, details bool) (map[uuid.UUID]*ViewerAccount, error)
		ReadViewerPlatform(ctx context.Context, actor uuid.UUID, face *NodeHeader, settingsSelected bool) (roles, privileges []string, err error)
		userCredentialReader
		BatchSpacePlanAssignments(context.Context, []uuid.UUID) (map[uuid.UUID][]SpacePlanAssignment, error)
		PlatformFieldReader
	}
	MatrixAccess *MatrixAccessService
}

// IncludesActorSettingFacts excludes the stored language and home-space helper reads.
func (s SpaceSelection) IncludesActorSettingFacts() bool {
	return !s.ActorSettingsInternal && slices.Contains(s.ActorFields, "settings")
}

// Viewer reads the selected viewer, home and recent faces in one read scope.
func (s *ViewerService) Viewer(ctx context.Context, selection SpaceSelection, recent *ViewerRecentSelection) (*ViewerDocument, error) {
	return s.ViewerWithPage(ctx, selection, recent, nil)
}

// ViewerWithPage combines a result's selected faces with the Viewer in the same read scope.
func (s *ViewerService) ViewerWithPage(ctx context.Context, selection SpaceSelection, recent *ViewerRecentSelection, prepare func(context.Context, *SubtreeQuery) error) (*ViewerDocument, error) {
	actor := ActorFrom(ctx)
	if actor.Anonymous {
		return &ViewerDocument{ID: uuid.Nil, Identity: &FoundationViewer{}, Session: actor.Authentication, PlatformRoles: []string{}, PlatformPrivileges: []string{}}, nil
	}
	document := &ViewerDocument{ID: actor.Effective, Identity: &FoundationViewer{}, Session: actor.Authentication, PlatformRoles: []string{}, PlatformPrivileges: []string{}}
	document.Matrix, _ = s.MatrixAccess.Metadata(ctx) // absent verified session metadata leaves the nullable Matrix access empty
	if prepare == nil && selection.ActorFields == nil && !selection.Account && !selection.Platform && recent == nil {
		return document, nil
	}
	// Bind the actor once for every selected face, list, account and platform read.
	err := s.Reader.WithReadScope(ctx, func(ctx context.Context) error {
		headers, public, err := s.readViewerPage(ctx, document, selection, recent, prepare)
		if err != nil {
			return err
		}
		document.Identity.Headers = headers
		face := headers.Actor(actor.Effective)
		if selection.Platform {
			var err error
			if document.PlatformRoles, document.PlatformPrivileges, err = s.Accounts.ReadViewerPlatform(ctx, actor.Effective, face, selection.IncludesActorSettingFacts()); err != nil {
				return err
			}
		}
		if selection.ActorFields != nil {
			var err error
			if document.Identity, err = s.foundationViewer(ctx, face, headers, public, selection); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err // never a half-read viewer
	}
	return document, nil
}

// readViewerPage is the viewer's one page: its relation rows and account rows first, then its face, its listed
// cards and its account's hosted rows in one statement; the viewer's own account is read whether or not its face is.
func (s *ViewerService) readViewerPage(ctx context.Context, document *ViewerDocument, selection SpaceSelection, recent *ViewerRecentSelection, prepare func(context.Context, *SubtreeQuery) error) (BootDocument, *PublicActor, error) {
	roots := []uuid.UUID{document.ID}
	query := SubtreeQuery{Selection: selection, Viewer: prepare == nil && recent == nil}
	if selection.ActorFields != nil {
		query.Actors = roots
	}
	public, listed, err := relationQuery(ctx, s.Accounts, &query, selection.PlatformFields)
	if err != nil {
		return nil, nil, err
	}
	accounts, err := accountRows(ctx, s.Accounts, roots, listed, &query, selection)
	if err != nil {
		return nil, nil, err
	}
	if prepare != nil {
		if err := prepare(ctx, &query); err != nil {
			return nil, nil, err
		}
	}
	headers, err := s.viewerFacePage(ctx, document, query, recent)
	if err != nil {
		return nil, nil, err
	}
	document.Account = accounts.accounts[document.ID]
	err = accounts.place(ctx, s.Accounts, headers, query.Selection, func(ctx context.Context, late SubtreeQuery) (BootDocument, error) {
		return readNamedFaces(ctx, s.Reader, late) // as the viewer reads its page
	})
	return headers, public[document.ID], err
}

func (s *ViewerService) viewerFacePage(ctx context.Context, document *ViewerDocument, query SubtreeQuery, recent *ViewerRecentSelection) (BootDocument, error) {
	if recent != nil {
		list := SubtreeQuery{List: &SpaceList{FilterKeys: []string{"recent"}, Recent: true}, Selection: recent.SpaceSelection}
		// The recent limit applies to list rows alone. Explicit result IDs
		// keep their own key batch in the same read scope.
		if len(query.IDs) == 0 {
			list.Actors = query.Actors
			fields := MergeSelections(query.Selection, list.Selection)
			list.Selection.Fields, list.Selection.Facets = fields.Fields, fields.Facets
			list.Selection.ActorFields, list.Selection.ActorFacets = fields.ActorFields, fields.ActorFacets
			cardSettings := recent.IncludesActorSettingFacts()
			list.Selection.ActorSettingsInternal = !query.Selection.IncludesActorSettingFacts() && !cardSettings
			list.Selection.Platform = query.Selection.Platform && !cardSettings
		}
		var err error
		document.Recent, err = s.Subtree.Page(ctx, list, recent.First, RecentSpacesLimit, nil)
		if err != nil {
			return nil, err
		}
		if len(query.IDs) == 0 {
			return document.Recent.Headers, nil
		}
	}
	return readNamedFaces(ctx, s.Reader, query)
}

// foundationViewer: refused settings answer no language and no home; allowed ones without a stored value refuse.
func (s *ViewerService) foundationViewer(ctx context.Context, header *NodeHeader, headers BootDocument, public *PublicActor, selection SpaceSelection) (*FoundationViewer, error) {
	if !header.FaceVisible() {
		return nil, domain.ErrUnavailable
	}
	result := &FoundationViewer{Headers: headers}
	settingsSelected := slices.Contains(selection.ActorFields, "settings")
	if !settingsSelected || header.Details.ReadFieldVerdicts["settings"] {
		if settingsSelected && header.Details.Settings == nil {
			return nil, domain.ErrUnavailable
		}
		if value, present := header.Details.Settings["language"]; present && value != nil {
			language, ok := value.(string)
			if !ok {
				return nil, domain.ErrUnavailable
			}
			result.Language = &language
		}
		if id := header.Details.HomeSpaceID; id != nil && headers[*id].Has("READ") {
			result.HomeSpace = headers[*id]
		}
	}
	header.Details.PublicActor = public
	actor, err := header.withUserCredentials(ctx, selection.ActorFields, s.Accounts)
	if err != nil {
		return nil, err
	}
	result.Actor = actor
	return result, nil
}
