package resolver

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestBootActorPreferencesUseIndependentStampedFieldVerdicts(t *testing.T) {
	handle := "owner"
	n := &app.NodeHeader{ID: uuid.New(), Type: "user", Handle: &handle, Privileges: []string{"READ"},
		Details: app.NodeDetails{Settings: map[string]any{"language": "bg"}, NotificationPrefs: map[string]any{"email": false}}}
	for _, tc := range []struct{ settings, prefs bool }{{true, false}, {false, true}, {false, false}} {
		n.Details.ReadFieldVerdicts = map[string]bool{"settings": tc.settings, "notificationPrefs": tc.prefs}
		actor := bootActor(n, app.BootDocument{n.ID: n}).(*model.User)
		if tc.settings {
			require.Equal(t, n.Details.Settings, actor.Settings)
		} else {
			require.Nil(t, actor.Settings)
		}
		if tc.prefs {
			require.Equal(t, n.Details.NotificationPrefs, actor.NotificationPrefs)
		} else {
			require.Nil(t, actor.NotificationPrefs)
		}
	}
}

// bootActor is the one mapping behind node, MembershipRequest.resource, updateActor and every host or provider
// field. Whatever path builds the actor, an organization copies a field beyond its face only under the privilege
// its declaration names, and a field without a declaration is not copied.
func TestBootActorCopiesOnlyWhatItsDeclaredTierAllows(t *testing.T) {
	text := func(s string) *string { return &s }
	organization := func(declared map[string]string, privileges ...string) *model.Organization {
		n := &app.NodeHeader{
			ID: uuid.New(), Type: "organization", Handle: text("acme"), DisplayName: text("Acme"), Tags: []string{"ngo"}, Privileges: privileges,
			Details: app.NodeDetails{ReadFieldPrivileges: declared, Actor: &app.ActorDetails{
				Capabilities: []string{"consulting"}, Links: []app.ActorLink{{URI: "https://acme.example", Role: "reference"}},
				Identity: &app.ActorIdentity{Kind: "organization", LegalName: text("Acme Inc"), Domain: text("acme.example"), Website: text("https://acme.example"), ContactEmail: text("hi@acme.example"), Verification: text("verified")},
			}},
		}
		return bootActor(n, map[uuid.UUID]*app.NodeHeader{n.ID: n}).(*model.Organization)
	}
	declared := map[string]string{"contactEmail": "REGISTERED_TIER", "domain": "REGISTERED_TIER", "website": "REGISTERED_TIER", "verification": "REGISTERED_TIER",
		"tags": "REGISTERED_TIER", "links": "REGISTERED_TIER", "capabilities": "REGISTERED_TIER", "location": "REGISTERED_TIER", "legalName": "UPDATE", "settings": "UPDATE"}

	face := organization(declared, "READ_META")
	require.Equal(t, "Acme", *face.About.DisplayName)
	require.Equal(t, "acme", face.Handle)
	require.Nil(t, face.LegalName)
	require.Nil(t, face.Domain)
	require.Nil(t, face.Website)
	require.Nil(t, face.Verification)
	require.Empty(t, face.Tags)
	require.Empty(t, face.Capabilities)
	require.Empty(t, face.Links)

	registered := organization(declared, "READ", "REGISTERED_TIER")
	require.Equal(t, "acme.example", *registered.Domain)
	require.Equal(t, model.VerificationStateVerified, *registered.Verification)
	require.Equal(t, []string{"ngo"}, registered.Tags)
	require.Equal(t, []string{"consulting"}, registered.Capabilities)
	require.Len(t, registered.Links, 1)
	require.Nil(t, registered.LegalName, "READ and the registered tier do not reach the UPDATE tier")

	require.Equal(t, "Acme Inc", *organization(declared, "READ", "REGISTERED_TIER", "UPDATE").LegalName)

	// READ alone is not the registered tier once the tier is a declared privilege of its own.
	require.Nil(t, organization(declared, "READ").Domain)
	// No declaration at all: nothing beyond the face is copied, whatever the caller holds.
	bare := organization(nil, "READ", "REGISTERED_TIER", "UPDATE")
	require.Nil(t, bare.LegalName)
	require.Nil(t, bare.Domain)
	require.Nil(t, bare.Verification)
	require.Empty(t, bare.Capabilities, "without a declaration capabilities are not served, whatever the caller holds")
	require.Empty(t, bare.Links)
}

// Users and virtual contributors are gated exactly like organizations: by their declaration, with no READ fallback.
func TestBootUserAndAgentFieldsFollowTheirDeclarations(t *testing.T) {
	text := func(s string) *string { return &s }
	declared := map[string]string{"firstName": "READ", "lastName": "READ", "skills": "READ", "keywords": "READ", "links": "READ", "location": "READ",
		"email": "READ_USER_PII", "identityEmail": "READ_USER_PII", "phone": "READ_USER_PII"}
	user := func(declaration map[string]string, privileges ...string) *model.User {
		n := &app.NodeHeader{ID: uuid.New(), Type: "user", Handle: text("ann"), DisplayName: text("Ann"), Privileges: privileges,
			Details: app.NodeDetails{ReadFieldPrivileges: declaration, Actor: &app.ActorDetails{
				Skills: []string{"go"}, Keywords: []string{"sql"}, Links: []app.ActorLink{{URI: "https://ann.example", Role: "reference"}},
				Identity: &app.ActorIdentity{Kind: "user", FirstName: text("Ann"), LastName: text("Lee"), Email: text("ann@example.test"), Phone: text("+359")},
			}},
		}
		return bootActor(n, map[uuid.UUID]*app.NodeHeader{n.ID: n}).(*model.User)
	}

	reader := user(declared, "READ")
	require.Equal(t, "Ann", *reader.FirstName)
	require.Equal(t, "Lee", *reader.LastName)
	require.Equal(t, []string{"go"}, reader.Skills)
	require.Equal(t, []string{"sql"}, reader.Keywords)
	require.Len(t, reader.Links, 1)

	face := user(declared, "READ_META")
	require.Nil(t, face.FirstName)
	require.Empty(t, face.Skills)
	require.Empty(t, face.Links)

	// No declaration: the face only, whatever the caller holds, the PII privilege included.
	bare := user(nil, "READ", "READ_USER_PII", "UPDATE")
	require.Nil(t, bare.FirstName)
	require.Empty(t, bare.Skills)

	// About.location is ReadMeta's, decided by the row's tiers in the adapter (read_meta_test.go)
}

func typedRouteSpaceHeader() *app.NodeHeader {
	handle, name, kind, status, order := "workspace", "Workspace", "space", "active", int32(0)
	platform := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	return &app.NodeHeader{ID: uuid.New(), Type: "space", ParentID: &platform, Handle: &handle,
		DisplayName: &name, Kind: &kind, Status: &status, SortOrder: &order,
		URLParts: []string{handle}, URLRoot: true, Privileges: []string{"READ", "READ_META"},
		Details: app.NodeDetails{BootSupported: true, Depth: new(0)}}
}

func TestBootNodeTemplateRetainsItsTypedCatalogURL(t *testing.T) {
	for _, catalogKind := range []string{"pack", "space"} {
		t.Run(catalogKind, func(t *testing.T) {
			catalog := typedRouteSpaceHeader()
			catalog.Kind = &catalogKind
			handle, name, kind := "plan", "Reusable plan", "post"
			parts, expected := []string{"settings", "templates", handle}, "/workspace/settings/templates/plan"
			if catalogKind == "pack" {
				catalog.URLParts = []string{"innovation-packs", "workspace"}
				parts, expected = []string{handle}, "/innovation-packs/workspace/plan"
			}
			header := &app.NodeHeader{ID: uuid.New(), Type: "template", ParentID: &catalog.ID, Handle: &handle,
				DisplayName: &name, URLParts: parts, Privileges: []string{"READ"},
				Details: app.NodeDetails{BootSupported: true, TemplateKind: &kind}}
			headers := app.BootDocument{catalog.ID: catalog, header.ID: header}
			node, err := bootNode(header, headers)
			require.NoError(t, err)
			result := node.(*model.Template)
			require.Equal(t, header.ID, result.ID)
			require.Equal(t, catalog.ID, result.ScopeID)
			require.Equal(t, model.TemplateKindPost, result.Kind)
			require.Equal(t, name, *result.About.DisplayName)
			require.Equal(t, &expected, result.URL, "catalog templates must keep the projected typed grammar")
		})
	}
}

func TestBootNodeDocumentURLRequiresReadAndSupportedAncestry(t *testing.T) {
	for _, test := range []struct {
		name                            string
		readable, headerOnly, supported bool
	}{
		{"readable header", true, true, true},
		{"readable face", true, false, true},
		{"unsupported header ancestry", true, true, false},
		{"unsupported face ancestry", true, false, false},
		{"unreadable header", false, true, true},
		{"unreadable face", false, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := typedRouteSpaceHeader()
			handle, name := "notes", "Notes"
			header := &app.NodeHeader{ID: uuid.New(), Type: "document", ParentID: &parent.ID, Handle: &handle,
				DisplayName: &name, URLParts: []string{"memos", handle}, HeaderOnly: test.headerOnly,
				Details: app.NodeDetails{BootSupported: true}}
			if !test.supported {
				// Account documents are valid nodes but have no declared canonical route.
				parent = &app.NodeHeader{ID: parent.ID, Type: "account"}
				header.URLParts = nil
			}
			if test.readable {
				header.Privileges = []string{"READ"}
				if !test.headerOnly {
					header.Document = &app.DocumentFace{DocType: "richtext", Engine: "yjs", Role: "standalone",
						UpdatePolicy: "contributors", ContentVersion: 7,
						UpdatedAt: time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC), Privileges: []string{"READ"}}
				}
			}
			node, err := bootNode(header, app.BootDocument{parent.ID: parent, header.ID: header})
			require.NoError(t, err)
			result := node.(*model.Document)
			require.Equal(t, header.ID, result.ID)
			require.Equal(t, test.readable, result.Can.Read)
			if test.readable && test.supported {
				require.Equal(t, "/workspace/memos/notes", *result.URL)
			} else {
				require.Nil(t, result.URL, "unreadable or unaddressable documents must not acquire a guessed URI")
			}
			if test.readable && !test.headerOnly {
				require.Same(t, header.Document, result.Face)
				require.Equal(t, 7, result.ContentVersion)
				require.Equal(t, name, *result.About.DisplayName)
			} else {
				require.Nil(t, result.Face)
			}
		})
	}
}

func TestBootNodeHeaderOnlyPostKeepsTypedURLAndReadRefusal(t *testing.T) {
	space := typedRouteSpaceHeader()
	handle := "planning"
	header := &app.NodeHeader{ID: uuid.New(), Type: "post", ParentID: &space.ID, Handle: &handle,
		URLParts: []string{"collaboration", handle}, HeaderOnly: true, Privileges: []string{"READ"},
		Details: app.NodeDetails{BootSupported: true}}
	headers := app.BootDocument{space.ID: space, header.ID: header}
	node, err := bootNode(header, headers)
	require.NoError(t, err)
	result := node.(*model.Post)
	require.Equal(t, header.ID, result.ID)
	require.Equal(t, handle, result.Handle)
	require.Equal(t, "/workspace/collaboration/planning", *result.URL)
	require.Nil(t, result.Space, "a header-only post must not require hydrated post content")
	delete(headers, space.ID)
	node, err = bootNode(header, headers)
	require.NoError(t, err)
	require.Nil(t, node.(*model.Post).URL, "missing ancestry must not become a partial URL")
	header.Privileges = nil
	node, err = bootNode(header, headers)
	require.NoError(t, err)
	require.Nil(t, node, "an unreadable post must not disclose even a header-only identity")
}

func TestBootNodeHydratedPostRequiresReadableContainingSpace(t *testing.T) {
	space := typedRouteSpaceHeader()
	handle, name := "planning", "Planning"
	created := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	header := &app.NodeHeader{ID: uuid.New(), Type: "post", ParentID: &space.ID, Handle: &handle,
		DisplayName: &name, URLParts: []string{"collaboration", handle}, Privileges: []string{"READ"},
		Details: app.NodeDetails{BootSupported: true}}
	header.Post = &app.PostDocument{ID: header.ID, Parent: space.ID, Space: space.ID, ContentKind: "text",
		Status: "published", CreatedAt: created, UpdatedAt: created.Add(time.Minute), SortOrder: 4,
		ResponseCount: 2, CommentsEnabled: true, Privileges: []string{"READ"}}
	headers := app.BootDocument{space.ID: space, header.ID: header}
	node, err := bootNode(header, headers)
	require.NoError(t, err)
	result := node.(*model.Post)
	require.Equal(t, header.ID, result.ID)
	require.Equal(t, "/workspace/collaboration/planning", *result.URL)
	require.Equal(t, name, *result.About.DisplayName)
	require.Equal(t, "text", result.ContentKind)
	require.Equal(t, model.PostStatusPublished, result.Status)
	require.Equal(t, created, result.CreatedAt)
	require.Equal(t, header.Post.UpdatedAt, result.UpdatedAt)
	require.Equal(t, 2, result.ResponseCount)
	require.True(t, result.Can.Read)
	require.False(t, result.Can.Update, "hydration must retain the actual projected privileges")
	require.Equal(t, space.ID, result.Space.ID)
	require.Equal(t, "/workspace", *result.Space.URL)
	require.Same(t, space, result.Space.Can.Header)
	space.Privileges = nil
	node, err = bootNode(header, headers)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.Nil(t, node, "a post's READ does not replace the containing space's READ")
	delete(headers, space.ID)
	node, err = bootNode(header, headers)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.Nil(t, node)
	header.Privileges = nil
	node, err = bootNode(header, headers)
	require.NoError(t, err)
	require.Nil(t, node)
}

func TestServedActorsOmitUnproducedPIIOutputs(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	for _, field := range []struct{ owner, name string }{{"User", "identityEmail"}, {"ActorCan", "readPII"}} {
		require.Nil(t, schema.Types[field.owner].Fields.ForName(field.name), field.owner+"."+field.name)
	}
	// produced since the user settings reads: the phone goes to READ_USER_PII holders
	require.NotNil(t, schema.Types["User"].Fields.ForName("phone"), "User.phone")
	require.NotNil(t, schema.Types["ActorFilter"].Fields.ForName("email"), "existing produced directory input is retained")
}
