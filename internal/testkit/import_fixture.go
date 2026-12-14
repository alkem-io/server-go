package testkit

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type PublicImportFixture struct {
	Source, Target, Kratos    *pgxpool.Pool
	Root, Dir, Binary, Output string
	KratosDSN                 string
	Users                     []ImportFixtureUser
	Spaces                    []uuid.UUID
	Catalog                   [][]string
}

type ImportFixtureUser struct {
	ID, AccountID uuid.UUID
	AuthID        *uuid.UUID
	Handle, Title string
}

func (f *PublicImportFixture) addSignedPreparation(t *testing.T) {
	t.Helper()
	for range 54 {
		f.Spaces = append(f.Spaces, uuid.New())
	}
	for i, id := range f.Spaces {
		level, parent, zero := 1, &f.Spaces[0], &f.Spaces[0]
		var account *uuid.UUID
		switch i {
		case 0:
			level, parent, zero, account = 0, nil, nil, &f.Users[len(f.Users)-1].AccountID
		case 1:
			parent = &f.Spaces[0]
		case 2:
			level, parent = 2, &f.Spaces[1]
		case 3:
			level, parent, zero, account = 0, &f.Spaces[1], nil, &f.Users[len(f.Users)-1].AccountID
		case 4, 5:
			parent, zero = &f.Spaces[3], &f.Spaces[3]
		case 6, 7:
			level, parent = 2, &f.Spaces[2]
		}
		minimal, profile, about, room, roleSet, community := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
		_, err := f.Source.Exec(t.Context(), `INSERT INTO profile(id,version,"displayName",tagline,description,type,"updatedDate")
 VALUES($1,1,'Minimal actor title',NULL,NULL,'space','2017-03-04T05:06:07Z'),
 ($2,1,$3,NULL,'Exact root description','space','2017-03-04T05:06:07Z')`, minimal, profile, fmt.Sprintf("Imported space %02d", i))
		require.NoError(t, err)
		_, err = f.Source.Exec(t.Context(), `INSERT INTO actor(id,version,type,"nameID","profileId","createdDate")
 VALUES($1,1,'space',$2,$3,'2011-02-03T04:05:06Z')`, id, fmt.Sprintf("source-space-%02d", i), minimal)
		require.NoError(t, err)
		_, err = f.Source.Exec(t.Context(), `INSERT INTO space_about(id,version,"profileId") VALUES($1,1,$2)`, about, profile)
		require.NoError(t, err)
		_, err = f.Source.Exec(t.Context(), `INSERT INTO storage_aggregator(id,version,type) VALUES($1,1,'space')`, room)
		require.NoError(t, err)
		_, err = f.Source.Exec(t.Context(), `INSERT INTO role_set(id,version,"entryRoleName",type) VALUES($1,1,'member','space')`, roleSet)
		require.NoError(t, err)
		_, err = f.Source.Exec(t.Context(), `INSERT INTO community(id,version,"parentID","roleSetId") VALUES($1,1,$2::uuid::text,$3)`, community, id, roleSet)
		require.NoError(t, err)
		_, err = f.Source.Exec(t.Context(), `INSERT INTO space(id,"rowId",level,"parentSpaceId","levelZeroSpaceID","accountId","aboutId","communityId","storageAggregatorId",visibility,settings,"platformRolesAccess")
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,'active','{
 "membership":{"policy":"open","allowSubspaceAdminsToInviteMembers":false},
 "collaboration":{"allowMembersToCreateSubspaces":false,"allowMembersToCreateCallouts":true,"inheritMembershipRights":false,
 "allowEventsFromSubspaces":false,"allowMembersToVideoCall":true,"allowGuestContributions":false},
 "privacy":{"mode":"private","allowPlatformSupportAsAdmin":false},"sortMode":"alphabetical"}','{}')`,
			id, i+1, level, parent, zero, account, about, community, room)
		require.NoError(t, err)
		_, err = f.Source.Exec(t.Context(), `INSERT INTO role(id,version,name,credential,"parentCredentials","requiresEntryRole","requiresSameRoleInParentRoleSet","userPolicy","organizationPolicy","virtualContributorPolicy","roleSetId")
 SELECT uuid_generate_v4(),1,name,jsonb_build_object('type','space-'||name,'resourceID',$2::uuid::text),'[]',false,false,'{}','{}','{}',$1
 FROM unnest(ARRAY['admin','member','lead']) name`, roleSet, uuid.New())
		require.NoError(t, err)
	}
}

func NewPublicImportFixture(t *testing.T, titles ...string) *PublicImportFixture {
	t.Helper()
	root, err := repoRoot()
	require.NoError(t, err)
	f := &PublicImportFixture{Source: EmptyDatabase(t), Target: EmptyDatabase(t), Kratos: EmptyDatabase(t), Root: root, Dir: t.TempDir()}
	_, err = f.Kratos.Exec(t.Context(), `CREATE TABLE identities (
 id uuid PRIMARY KEY, schema_id text, traits jsonb NOT NULL, created_at timestamp, updated_at timestamp NOT NULL);
 CREATE TABLE identity_verifiable_addresses (
 id uuid PRIMARY KEY, identity_id uuid REFERENCES identities(id) ON DELETE CASCADE,
 status text, via text, verified boolean, value text, created_at timestamp, updated_at timestamp)`)
	require.NoError(t, err)
	f.KratosDSN = importFixtureDSN(f.Kratos)
	ddl, err := os.ReadFile(filepath.Join(root, "cmd/importer/classify/testdata/f155-schema.sql")) // #nosec G304 -- repository root plus fixed tracked DDL path.
	require.NoError(t, err)
	conn, err := f.Source.Acquire(t.Context())
	require.NoError(t, err)
	_, err = conn.Exec(t.Context(), string(ddl))
	require.NoError(t, err)
	require.NoError(t, conn.Hijack().Close(t.Context()))
	_, err = f.Source.Exec(t.Context(), `INSERT INTO platform(id,version,settings,"wellKnownVirtualContributors")
 VALUES($1,1,'{"integration":{"iframeAllowedUrls":[],"notificationEmailBlacklist":[]}}','{}')`, uuid.New())
	require.NoError(t, err)
	catalog, err := os.ReadFile(filepath.Join(root, "db/notification-catalog.tsv")) // #nosec G304 -- repository root plus fixed tracked catalog path.
	require.NoError(t, err)
	reader := csv.NewReader(bytes.NewReader(catalog))
	reader.Comma = '\t'
	records, err := reader.ReadAll()
	require.NoError(t, err)
	f.Catalog = records[1:]
	for i, title := range titles {
		u := ImportFixtureUser{ID: uuid.New(), AccountID: uuid.New(), Handle: fmt.Sprintf("fixture-user-%d", i), Title: title}
		if i == 0 {
			auth := uuid.New()
			u.AuthID = &auth
		}
		profile, settings := uuid.New(), uuid.New()
		_, err = f.Source.Exec(t.Context(), `INSERT INTO profile(id,version,"displayName",type) VALUES($1,1,$2,'user')`, profile, title)
		require.NoError(t, err)
		notification := map[string]any{}
		for j, entry := range f.Catalog {
			parts := strings.Split(entry[0], ".")
			at := notification
			for _, key := range parts[:len(parts)-1] {
				if at[key] == nil {
					at[key] = map[string]any{}
				}
				at = at[key].(map[string]any)
			}
			if at[parts[len(parts)-1]] == nil {
				at[parts[len(parts)-1]] = map[string]bool{"email": (i+j)%2 == 0, "inApp": (i+j)%3 == 0, "push": (i+j)%5 == 0}
			}
		}
		encoded, err := json.Marshal(notification)
		require.NoError(t, err)
		_, err = f.Source.Exec(t.Context(), `INSERT INTO user_settings(id,version,communication,privacy,notification) VALUES($1,1,'{}','{}',$2)`, settings, string(encoded))
		require.NoError(t, err)
		_, err = f.Source.Exec(t.Context(), `INSERT INTO actor(id,version,type,"nameID","profileId","createdDate") VALUES($1,1,'user',$2,$3,'2020-01-02T03:04:05Z'),($4,1,'account',$5,NULL,now())`, u.ID, u.Handle, profile, u.AccountID, fmt.Sprintf("fixture-account-%d", i))
		require.NoError(t, err)
		_, err = f.Source.Exec(t.Context(), `INSERT INTO account(id,"baselineLicensePlan") VALUES($1,'{}')`, u.AccountID)
		require.NoError(t, err)
		_, err = f.Source.Exec(t.Context(), `INSERT INTO "user"(id,"accountID","rowId","firstName","lastName",email,"serviceProfile","settingsId","authenticationID") VALUES($1,$2,$3,'First','Last',$4,false,$5,$6)`, u.ID, u.AccountID, i+1, fmt.Sprintf("fixture%d@example.test", i), settings, u.AuthID)
		require.NoError(t, err)
		for _, grant := range []struct {
			kind     string
			resource *uuid.UUID
		}{{"user-self", &u.ID}, {"account-admin", &u.AccountID}, {"global-registered", nil}} {
			_, err = f.Source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId") VALUES($1,1,$2,COALESCE($3::uuid::text,''),$4)`, uuid.New(), grant.kind, grant.resource, u.ID)
			require.NoError(t, err)
		}
		f.Users = append(f.Users, u)
	}
	f.addSignedPreparation(t)
	// The whiteboard and memo preparation already ran and found no document; a test of the import's own run drops it.
	_, err = f.Source.Exec(t.Context(), `CREATE SCHEMA import_preparation;
 CREATE TABLE import_preparation.document_rewrite(source_table text,source_id uuid,snapshot bytea,assets jsonb NOT NULL,
  counts jsonb NOT NULL,refusal text,PRIMARY KEY(source_table,source_id))`)
	require.NoError(t, err)
	// <Dir>/blobs is the legacy volume (flat <name> files); <Dir>/targets/fixture is the one empty destination target.
	require.NoError(t, os.Mkdir(filepath.Join(f.Dir, "blobs"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(f.Dir, "targets", "fixture"), 0o700))
	storage, err := json.Marshal([]map[string]string{{"Name": "fixture", "Kind": "fs", "Endpoint": filepath.Join(f.Dir, "targets", "fixture")}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(f.Dir, "storage.json"), storage, 0o600))
	legacy, err := json.Marshal(map[string]any{"volume": filepath.Join(f.Dir, "blobs"), "replicas": []any{}, "ledger_dsn_file": ""})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(f.Dir, "legacy-storage.json"), legacy, 0o600))
	f.Binary, f.Output = importerBinary(t, root), filepath.Join(f.Dir, "import.json")
	return f
}

var importerBuild struct {
	once   sync.Once
	path   string
	output []byte
	err    error
}

// importerBinary builds cmd/importer/cmd once per test process. Every fixture names the binary and few tests start
// it, so a build per fixture was most of a fixture's cost. The file lives at one path per checkout, replaced by
// rename, so a second test process finds a whole binary and no run leaves another copy behind. The importer is built
// with the test binary's own vips tag: without it the importer has no image processor and imports no picture.
func importerBinary(t *testing.T, root string) string {
	t.Helper()
	importerBuild.once.Do(func() {
		checkout := sha256.Sum256([]byte(root))
		dir := filepath.Join(os.TempDir(), fmt.Sprintf("alkemio-importer-test-%x%s", checkout[:8], importerBuildTags))
		if importerBuild.err = os.MkdirAll(dir, 0o700); importerBuild.err != nil {
			return
		}
		built := filepath.Join(dir, fmt.Sprintf("importer.%d", os.Getpid()))
		build := exec.Command("go", "build", "-tags", importerBuildTags, "-o", built, "./cmd/importer/cmd") // #nosec G204 -- fixed source package; output under the temporary directory.
		build.Dir = root
		if importerBuild.output, importerBuild.err = build.CombinedOutput(); importerBuild.err != nil {
			return
		}
		importerBuild.path = filepath.Join(dir, "importer")
		importerBuild.err = os.Rename(built, importerBuild.path)
	})
	require.NoError(t, importerBuild.err, string(importerBuild.output))
	return importerBuild.path
}

func WriteImportFixtureDSN(t *testing.T, path string, pool *pgxpool.Pool) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(importFixtureDSN(pool)), 0o600))
}

func importFixtureDSN(pool *pgxpool.Pool) string {
	c := pool.Config().ConnConfig
	u := url.URL{Scheme: "postgres", User: url.UserPassword(c.User, c.Password), Host: fmt.Sprintf("%s:%d", c.Host, c.Port), Path: "/" + c.Database, RawQuery: "sslmode=disable"}
	return u.String()
}
