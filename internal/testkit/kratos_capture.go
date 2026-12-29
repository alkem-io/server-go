package testkit

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/identity"
)

type KratosCaptureFixture struct {
	Owner       *pgx.Conn
	AdminURL    string
	PublicURL   string
	MailURL     string
	SMTPAddress string
	CaptureDSN  string
	installer   string
}

func (f *KratosCaptureFixture) Install(ctx context.Context) error {
	command := exec.CommandContext(ctx, f.installer, "install") // #nosec G204 -- executable is built from this repo into the private fixture directory; fixed argument, no shell.
	command.Env = append(os.Environ(), "KRATOS_DATABASE_URL="+f.Owner.Config().ConnString())
	raw, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("capture installer: %w: %s", err, raw)
	}
	return nil
}

func KratosCapture(t *testing.T) *KratosCaptureFixture {
	t.Helper()
	return kratosCapture(t, false, "", false)
}

func KratosCaptureWithMail(t *testing.T) *KratosCaptureFixture {
	t.Helper()
	return kratosCapture(t, true, "", false)
}

func KratosCaptureWithPasswordReset(t *testing.T, resetOrigin string) *KratosCaptureFixture {
	t.Helper()
	return kratosCapture(t, false, resetOrigin, false)
}

// KratosCaptureWithSecondFactors enables TOTP and recovery codes, so the second-factor paths run through real flows.
func KratosCaptureWithSecondFactors(t *testing.T) *KratosCaptureFixture {
	t.Helper()
	return kratosCapture(t, false, "", true)
}

func kratosCapture(t *testing.T, withMail bool, hookOrigin string, withSecondFactors bool) *KratosCaptureFixture {
	t.Helper()
	ctx := t.Context()
	cfg, err := pgx.ParseConfig(config.IntegrationDatabaseURL())
	require.NoError(t, err)
	require.NotEmpty(t, config.IntegrationDatabaseURL(), "DATABASE_URL must name an owned PG18 service")
	maintenance := cfg.Copy()
	maintenance.Database = "postgres"
	admin, err := pgx.ConnectConfig(ctx, maintenance)
	require.NoError(t, err)
	name := "kratos_fixture_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize())
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, err := admin.Exec(cleanup, "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
		require.NoError(t, err)
		require.NoError(t, admin.Close(cleanup))
	})
	dsn, err := url.Parse(config.IntegrationDatabaseURL())
	require.NoError(t, err)
	dsn.Path = "/" + name
	owner, err := pgx.Connect(ctx, dsn.String())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close(context.WithoutCancel(ctx))) })
	var shape identity.CaptureShape
	require.NoError(t, json.Unmarshal([]byte(identity.KratosCaptureShapeJSON()), &shape))
	container := "native-oidc-kratos-" + name
	arguments := append([]string{"run", "--rm", "--name", container + "-migrate"}, DockerPlacement(t)...)
	// These image volumes are unused with a PostgreSQL DSN; tmpfs avoids persistent pre-start allocations.
	arguments = append(arguments, "--tmpfs", "/home/ory", "--tmpfs", "/var/lib/sqlite", "-e", "DSN="+dsn.String(), shape.Image, "migrate", "sql", "-e", "--yes")
	command := exec.CommandContext(ctx, "docker", arguments...) // #nosec G204 -- pinned image and isolated fixture arguments, no shell.
	raw, err := command.CombinedOutput()
	require.NoError(t, err, "Kratos migrate: %s", raw)
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "../.."))
	dir := t.TempDir()
	installer := filepath.Join(dir, "kratos-capture")
	build := exec.CommandContext(ctx, "go", "build", "-o", installer, "./cmd/kratos-capture") // #nosec G204 -- fixed command builds only the operator binary into t.TempDir.
	build.Dir = root
	raw, err = build.CombinedOutput()
	require.NoError(t, err, "build capture operator: %s", raw)
	f := &KratosCaptureFixture{Owner: owner, CaptureDSN: dsn.String(), installer: installer}
	require.NoError(t, f.Install(ctx))
	schema, err := os.ReadFile(filepath.Join(root, "deploy/dev/kratos/identity.schema.json"))
	require.NoError(t, err)
	settingsDirectory := filepath.Join(dir, "config")
	require.NoError(t, os.Mkdir(settingsDirectory, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(settingsDirectory, "identity.json"), schema, 0600)) // #nosec G703 -- fixed filename in a private test fixture.
	adminPort, publicPort := capturePort(t), capturePort(t)
	flows := `{}`
	smtp := "smtp://localhost:1025"
	serveArgs := []string{"serve", "-c", "/etc/capture/kratos.json", "--dev"}
	if withMail {
		f.MailURL, f.SMTPAddress = captureMail(t)
		smtp = "smtp://" + f.SMTPAddress + "/?disable_starttls=true"
		flows = `{"verification":{"enabled":true,"use":"link"},
            "login":{"after":{"password":{"hooks":[{"hook":"require_verified_address"}]}}}}`
		serveArgs = append(serveArgs, "--watch-courier")
	}
	f.AdminURL = fmt.Sprintf("http://127.0.0.1:%d", adminPort)
	f.PublicURL = fmt.Sprintf("http://127.0.0.1:%d", publicPort)
	settings := fmt.Sprintf(`{"version":"v26.2.0","serve":{"admin":{"host":"127.0.0.1","port":%d},"public":{"host":"127.0.0.1","port":%d,"base_url":%q}},"identity":{"default_schema_id":"default","schemas":[{"id":"default","url":"file:///etc/capture/identity.json"}]},"selfservice":{"default_browser_return_url":"http://localhost:3000/","methods":{"password":{"enabled":true},"link":{"enabled":true}},"flows":%s},"courier":{"smtp":{"connection_uri":%q}},"log":{"level":"error"}}`, adminPort, publicPort, "http://localhost:"+fmt.Sprint(publicPort), flows, smtp)

	if withSecondFactors {
		settings = strings.Replace(settings, `"methods":{`, `"methods":{"totp":{"enabled":true,"config":{"issuer":"Fixture"}},"lookup_secret":{"enabled":true},`, 1)
	}
	if hookOrigin != "" {
		payload, err := os.ReadFile(filepath.Join(root, "deploy/dev/kratos/login-backoff-after.jsonnet"))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(settingsDirectory, "login-backoff-after.jsonnet"), payload, 0600)) // #nosec G703 -- fixed filename in a private test fixture.
		hooks, err := os.ReadFile(filepath.Join(root, "deploy/dev/kratos/hooks.json"))
		require.NoError(t, err)
		config := strings.NewReplacer("http://core-internal:8443", hookOrigin, "/etc/config/kratos/", "/etc/capture/").Replace(string(hooks))
		require.NoError(t, os.WriteFile(filepath.Join(settingsDirectory, "login-hooks.json"), []byte(config), 0600)) // #nosec G703 -- fixed filename in a private test fixture.
		serveArgs = append(serveArgs, "-c", "/etc/capture/login-hooks.json")
	}
	require.NoError(t, os.WriteFile(filepath.Join(settingsDirectory, "kratos.json"), []byte(settings), 0600))
	providerArgs := []string{"--tmpfs", "/home/ory", "--tmpfs", "/var/lib/sqlite", "-e", "DSN=" + dsn.String(), shape.Image}
	StartDockerFixture(t, container, settingsDirectory, "/etc/capture", slices.Concat(providerArgs, serveArgs)...)
	require.Eventually(t, func() bool {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, f.AdminURL+"/health/ready", http.NoBody)
		if err != nil {
			return false
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			return false
		}
		err = response.Body.Close()
		return err == nil && response.StatusCode == http.StatusOK
	}, 20*time.Second, 100*time.Millisecond)
	return f
}

// captureMail starts the mail capture with its listeners on port 0 and returns its HTTP URL and SMTP address, from the
// addresses its startup line names; the SMTP address then goes into Kratos's courier settings.
func captureMail(t *testing.T) (string, string) {
	t.Helper()
	const image = "ghcr.io/feedback-loop-ai/swarmail:0.5.0@sha256:b634d4da4a8a49180fd24f2633297dffcd2d8062b6e1b31574296609f6d2425b"
	name := "native-oidc-mail-" + uuid.NewString()
	StartDockerFixture(t, name, t.TempDir(), "/capture-fixture", "-e", "SWARMAIL_HTTP_LISTEN=127.0.0.1:0",
		"-e", "SWARMAIL_SMTP_LISTEN=127.0.0.1:0", "-e", "SWARMAIL_POP3_LISTEN=127.0.0.1:0", image)
	bound := FixtureLogMatch(t, name, regexp.MustCompile(`smtp=(127\.0\.0\.1:\d+) pop3=\S+ http=(127\.0\.0\.1:\d+)`))
	return "http://" + bound[2], bound[1]
}

// capturePort probes a free port for Kratos, whose settings refuse port 0 (serve.*.port has the minimum 1) and whose
// public base_url names its own port.
func capturePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	return port
}
