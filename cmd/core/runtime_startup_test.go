package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha3"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/hydra"
	"github.com/alkem-io/server-go/internal/adapter/kratos"
	natsadapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/session"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestCoreStartupAndSpacesWithRestrictedRuntime(t *testing.T) {
	// Serial: sets the environment for the test.
	broker := runtimeStartupNATS(t)
	t.Setenv("NATS_URL", broker)

	// Core registers search before serving even if Elasticsearch is unavailable.
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(endpoint.Close)
	t.Setenv("ELASTICSEARCH_URL", endpoint.URL)
	t.Setenv("COLLAB_EDIT_URL", endpoint.URL)
	t.Setenv("FILE_INTERNAL_URL", endpoint.URL)
	runtimeStartupWithCapture(t, false, false)

	conn, err := natsgo.Connect(broker)
	require.NoError(t, err)
	defer conn.Close()
	js, err := jetstream.New(conn)
	require.NoError(t, err)
	durable, err := js.Consumer(t.Context(), natsadapter.StreamName, "search")
	require.NoError(t, err)
	info, err := durable.Info(t.Context())
	require.NoError(t, err)
	require.Equal(t, jetstream.DeliverNewPolicy, info.Config.DeliverPolicy)
	require.Contains(t, info.Config.FilterSubjects, "alkemio.chat.message.changed.v1.*")
	require.Contains(t, info.Config.FilterSubjects, "alkemio.chat.message.text.changed.v1.*")
}

func TestCoreRegistersProviderSignup(t *testing.T) {
	// Serial: sets the environment for the test.
	runtimeStartupWithCapture(t, true, false)
}

func runtimeStartupWithCapture(t *testing.T, registration, revocation bool) {
	t.Helper()
	owner := testkit.RegistryDatabase(t)
	ctx := t.Context()
	// Core's public origin and internal address go into its own settings and those of Hydra and Kratos before Core binds its
	// port 0, so they name forwarders, which follow Core once its listening lines name the ports it bound (#440).
	public, private := testkit.Forward(t), testkit.Forward(t)
	_, publicPort, err := net.SplitHostPort(public.Address)
	require.NoError(t, err)
	address, internal := "http://localhost:"+publicPort, private.Address
	var capture *testkit.KratosCaptureFixture
	switch {
	case registration:
		capture = testkit.KratosCaptureWithMail(t)
	case revocation:
		capture = testkit.KratosCapture(t)
	default:
		capture = testkit.KratosCaptureWithPasswordReset(t, "http://"+internal)
	}
	external := runtimeProviderIdentity(t, capture.AdminURL, "runtime-host@example.test")
	space, actor := runtimeStartupSpaceForIdentity(t, owner, external)
	var invitations signupInvitations
	if registration {
		invitations = prepareSignupInvitations(t, owner, space, actor)
	}
	if registration || revocation {
		t.Setenv("ELASTICSEARCH_URL", "")
		t.Setenv("NATS_URL", runtimeStartupNATS(t))
	}
	runtimeURL := runtimeStartupDatabase(t, owner)
	issuer, admin, hydraContainer := runtimeStartupHydra(t, address, false)
	redisHost, redisPort, err := net.SplitHostPort(config.IntegrationRedisAddr())
	require.NoError(t, err, "REDIS_ADDR must name the real integration Redis")
	var notifications config.Config
	configureCoreNotificationFixture(t, &notifications, capture.SMTPAddress)
	smtpHost, smtpPort, err := net.SplitHostPort(notifications.Notifications.SMTP.Address)
	require.NoError(t, err)
	for key, value := range map[string]string{
		"DATABASE_URL": runtimeURL, "KRATOS_CAPTURE_DATABASE_URL": capture.CaptureDSN, "IDENTITY_CAPTURE_POLL_INTERVAL": "1s",
		"DB_TRANSACTION_TIMEOUT": "30s", "CAPABILITY_CONSUMER_BACKOFF": "1s,5s,30s,2m,10m", "PORT": "0",
		"CORE_INTERNAL_ADDRESS": "127.0.0.1:0", "KRATOS_OIDC_ENABLED_PROVIDERS": "", "IDENTITY_ENABLED": "true", "ENVIRONMENT": "test", "ENABLE_NON_INTERACTIVE_LOGIN": "false",
		"SESSION_SIGNING_KEY": strings.Repeat("ab", 32), "PRE_AUTH_COOKIE_SIGNING_KEY": strings.Repeat("cd", 32),
		"OIDC_HTTP_TIMEOUT": "5s", "OIDC_SESSION_COOKIE_SECURE": "false",
		"OIDC_SESSION_COOKIE_IDLE_TTL_S": "3600", "OIDC_SESSION_COOKIE_ABSOLUTE_TTL_S": "10800",
		"TRUSTED_PROXY_CIDRS": "", "TRUSTED_PROXY_MAX_HOPS": "", "PUBLIC_BASE_URL": address,
		"HYDRA_ADMIN_URL": admin, "HYDRA_ISSUER_URL": issuer + "/", "HYDRA_JWKS_URL": issuer + "/.well-known/jwks.json",
		"ALKEMIO_WEB_CLIENT_ID": "alkemio-web-go", "OIDC_WEB_REDIRECT_URI": address + "/api/auth/oidc/callback",
		"AUTH_ORY_KRATOS_PUBLIC_BASE_URL_SERVER": capture.PublicURL, "AUTH_ORY_KRATOS_ADMIN_BASE_URL_SERVER": capture.AdminURL,
		"REDIS_HOST": redisHost, "REDIS_PORT": redisPort, "CORS_ALLOWED_ORIGINS": address,
		"MATRIX_SERVER_NAME": "platform.test", "MATRIX_HOMESERVER_URL": address,
		"MATRIX_MAX_REQUEST_BYTES": "1048576", "MATRIX_SYNC_TOKEN_KEY": strings.Repeat("ef", 32),
		"MATRIX_SYNC_MAX_WAIT": "4s", "MATRIX_SYNC_POLL": "1s", "MATRIX_SYNC_TYPING_HORIZON": "10m",
		"EMAIL_SMTP_HOST": smtpHost, "EMAIL_SMTP_PORT": smtpPort, "EMAIL_FROM": notifications.Notifications.SMTP.From,
		"EMAIL_SMTP_USER": "", "EMAIL_SMTP_PASSWORD": "", "APNS_KEY_BASE64": "", "FCM_SERVICE_ACCOUNT_BASE64": "",
		"NOTIFICATIONS_ORGANIZATION_INVITATION_SUPPORT_EMAIL": notifications.Notifications.SupportEmail,
		"VAPID_SUBJECT": notifications.Notifications.WebPush.Subject, "VAPID_PRIVATE_KEY": notifications.Notifications.WebPush.PrivateKey,
		"PUBLIC_CONFIG": fmt.Sprintf(`{"vapidPublicKey":%q,"authProviders":[],"links":[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},{"key":"support","url":"https://example.test/support"},{"key":"documentation","url":"https://example.test/docs"},{"key":"domain","url":"https://example.test"}]}`, *notifications.Public.Boot.VAPIDPublicKey),
	} {
		t.Setenv(key, value)
	}
	if !registration {
		path := filepath.Join(t.TempDir(), "alkemio.yml")
		require.NoError(t, os.WriteFile(path, []byte("core: {db_transaction_timeout: 20s, public: {default_language: nl}}\n"), 0o600))
		t.Setenv("ALKEMIO_CONFIG_PATH", path)
		require.NoError(t, os.Unsetenv("DB_TRANSACTION_TIMEOUT"))
	}
	t.Setenv("LOG_FORMAT", "json")
	t.Setenv("LOG_LEVEL", "info")
	output := captureCoreStartupOutput(t)
	serving, cancel := context.WithCancel(ctx)
	done := make(chan int, 1)
	go func() { done <- realMain(serving) }()
	t.Cleanup(func() {
		cancel()
		// Core allows 10 seconds for HTTP shutdown and another 5 for the broker.
		select {
		case code := <-done:
			require.Zero(t, code)
		case <-time.After(20 * time.Second):
			t.Error("core did not finish shutting down")
		}
	})
	public.To(loggedCoreAddress(t, output, "http server listening"))
	private.To(loggedCoreAddress(t, output, "internal h2c server listening"))
	client := &http.Client{Timeout: time.Second}
	awaitCoreStartup(t, client, address, done, output)
	if revocation {
		assertCoreCredentialRevocation(t, owner, capture, address, internal, issuer, admin)
		return
	}
	require.ErrorIs(t, pgscope.CheckIdentity(context.Background(), app.ActingIdentity{}), app.ErrActorUnbound)
	startup, err := os.ReadFile(output.Name())
	require.NoError(t, err)
	require.Contains(t, string(startup), `"label":"alkemio-server","service":"core"`)
	require.Contains(t, string(startup), `"message":"unbound actor context"`)
	require.NotContains(t, string(startup), `"action":"/healthz"`)
	if registration {
		runtimeStartupRegistration(t, owner, capture, address, invitations)
		return
	}
	runtimeStartupBroker(t, client, address, hydra.NewClient(admin, issuer))
	runtimeStartupRequest(t, client, address+"/api/private/graphql", nil, "", space, entity.AnonymousActorID, false)
	t.Run("capture survives a terminated backend under traffic", func(t *testing.T) {
		runtimeStartupCaptureBackendLoss(t, client, address, space, capture.Owner, output.Name())
	})
	runtimeStartupConfig(t, client, address, issuer+"/")
	versions, err := client.Get(address + "/_matrix/client/versions")
	require.NoError(t, err)
	require.NoError(t, versions.Body.Close())
	require.Equal(t, http.StatusOK, versions.StatusCode)
	cfg, err := config.LoadCore()
	require.NoError(t, err)
	runtime, err := openDatabase(ctx, cfg.DB)
	require.NoError(t, err)
	defer runtime.Close()
	var timeout string
	require.NoError(t, runtime.QueryRow(ctx, "SHOW transaction_timeout").Scan(&timeout))
	require.Equal(t, "20s", timeout)

	source := pgscope.New(runtime)
	store := postgres.NewStore(source, cfg.Policy)
	core, err := coreServiceActor(ctx, store)
	require.NoError(t, err)
	lookups := postgres.NewIdentityLookups(pgscope.NewIdentityQueries(source), store)
	linked, err := app.NewLinkedIdentityService(lookups).Linked(ctx, external)
	require.NoError(t, err)
	require.Equal(t, actor, linked)
	system := app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core})
	rdb, cookies, err := identityInfra(system, cfg, lookups, zap.NewNop())
	require.NoError(t, err)
	defer func() { require.NoError(t, rdb.Close()) }()
	cookie := runtimeStartupSignIn(t, address, hydra.NewClient(admin, issuer), cookies, actor, external)
	sid, valid := middleware.VerifySessionCookie(cookie.Value, cookies.Key)
	require.True(t, valid)
	defer func() { require.NoError(t, rdb.Del(context.WithoutCancel(ctx), "alkemio:sid:"+sid).Err()) }()
	runtimeStartupRequest(t, client, address+"/api/private/graphql", cookie, "", space, actor, true)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+internal+gatewayAppAuth, nil)
	require.NoError(t, err)
	request.AddCookie(cookie)
	forwarded, err := client.Do(request)
	require.NoError(t, err)
	require.NoError(t, forwarded.Body.Close())
	require.Equal(t, http.StatusNoContent, forwarded.StatusCode)
	assertion := forwarded.Header.Get(contextHeader)
	require.NotEmpty(t, assertion)
	runtimeStartupRequest(t, client, "http://"+internal+gatewayGraphQL, nil, assertion, space, actor, true)
	gateway := runtimeStartupFileAccess(t, owner, runtimeURL, address, internal, capture.PublicURL, cookie, space, actor)
	runtimeStartupCalendarDownload(t, owner, gateway, cookie, space, actor)
	runtimeStartupRefresh(t, address, cookies.Store, cookie, sid, hydraContainer)
	t.Run("Kratos login backoff through Traefik", func(t *testing.T) {
		runtimeStartupLoginBackoff(t, gateway, capture.AdminURL, rdb)
	})
	t.Run("confirmed account reconciliation", func(t *testing.T) {
		runtimeStartupAccountReconciliation(t, owner, capture.AdminURL, actor, external)
	})
	logs, err := os.ReadFile(output.Name())
	require.NoError(t, err)
	require.Equal(t, 1, bytes.Count(logs, []byte(`"message":"session refresh rotated"`)))
	require.NotContains(t, string(logs), `"message":"actor credential load degraded"`)
}

func runtimeStartupCaptureBackendLoss(t *testing.T, client *http.Client, address string, space uuid.UUID, owner *pgx.Conn, logPath string) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	var served atomic.Int64
	var traffic sync.WaitGroup
	defer func() { stop(); traffic.Wait() }()
	endpoint := address + "/api/private/graphql"
	const query = `{"query":"{spaces(first:1){edges{node{id}}}}"}`
	for range 2 {
		traffic.Go(func() {
			for ctx.Err() == nil {
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(query))
				if err != nil {
					t.Error(err)
					return
				}
				req.Header.Set("Content-Type", "application/json")
				response, err := client.Do(req)
				if err != nil {
					if ctx.Err() == nil {
						t.Error(err)
					}
					return
				}
				var result struct{ Errors json.RawMessage }
				decodeErr := json.NewDecoder(response.Body).Decode(&result)
				_ = response.Body.Close()
				if ctx.Err() != nil {
					return
				}
				if decodeErr != nil || response.StatusCode != http.StatusOK || len(result.Errors) != 0 {
					t.Errorf("GraphQL during capture recovery: HTTP %d, GraphQL errors present %t, decode %v",
						response.StatusCode, len(result.Errors) != 0, decodeErr)
					return
				}
				served.Add(1)
			}
		})
	}
	const listener = `SELECT pid FROM pg_stat_activity
		WHERE datname=current_database() AND pid<>pg_backend_pid() AND query='LISTEN "kratos_capture"'`
	var original int
	require.NoError(t, owner.QueryRow(ctx, listener).Scan(&original))
	require.Eventually(t, func() bool { return served.Load() > 0 }, 5*time.Second, 20*time.Millisecond)
	var terminated bool
	require.NoError(t, owner.QueryRow(ctx, "SELECT pg_terminate_backend($1)", original).Scan(&terminated))
	require.True(t, terminated)
	before := served.Load()
	require.Eventually(t, func() bool {
		var current int
		err := owner.QueryRow(ctx, listener).Scan(&current)
		return err == nil && current != original && served.Load() > before
	}, 10*time.Second, 25*time.Millisecond)
	runtimeStartupRequest(t, client, endpoint, nil, "", space, entity.AnonymousActorID, false)
	logs, err := os.ReadFile(logPath) // #nosec G304 -- reads Core's private test log held by this fixture.
	require.NoError(t, err)
	require.Contains(t, string(logs), "identity capture interrupted, retrying")
	require.Contains(t, string(logs), "PostgreSQL SQLSTATE 57P01")
}

// runtimeStartupCalendarDownload follows an event's calendar link through the gateway with the browser's session: the
// reader gets the ICS file from Core's mounted route, and a request without the session is sent to sign in (#91).
func runtimeStartupCalendarDownload(t *testing.T, owner *pgxpool.Pool, gateway string, cookie *http.Cookie, space, actor uuid.UUID) {
	t.Helper()
	var event uuid.UUID
	require.NoError(t, owner.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,starts_on,roll_up,published_by)
 VALUES(create_entity_with_profile('post',$1,NULL,'Runtime event',NULL,NULL,$2),'event','2030-05-02',false,$2) RETURNING id`,
		space, actor).Scan(&event))
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(session *http.Cookie) (int, http.Header, string) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, gateway+app.CalendarICSPath(event), nil)
		require.NoError(t, err)
		if session != nil {
			request.AddCookie(session)
		}
		response, err := client.Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return response.StatusCode, response.Header, string(body)
	}
	code, header, body := get(cookie)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, "text/calendar; charset=utf-8", header.Get("Content-Type"))
	require.Contains(t, body, "UID:"+event.String()+"\r\n")
	code, header, _ = get(nil)
	require.Equal(t, http.StatusFound, code)
	require.Equal(t, "/login?returnUrl="+url.QueryEscape(app.CalendarICSPath(event)), header.Get("Location"))
}

func runtimeStartupGateway(t *testing.T, core, private, files, kratos, cookieName string) string {
	t.Helper()
	routes, err := os.ReadFile("../../deploy/dev/traefik.yml")
	require.NoError(t, err)
	directory := t.TempDir()
	configuration := strings.NewReplacer("http://kratos:4433", kratos, "http://file:4003", files).Replace(string(routes))
	require.NoError(t, os.WriteFile(filepath.Join(directory, "routes.yml"), []byte(configuration), 0600)) // #nosec G703 -- fixed filename in a private test fixture.
	image := "traefik:v3.8.0@sha256:cd3078e07dfe0c551b1df6fca2697c52f35da0a18c7bd81da4d3b1f012405098"
	name := "core-runtime-gateway-" + uuid.NewString()
	testkit.StartDockerFixture(t, name, directory, "/etc/runtime",
		"-e", "DEV_CORE_UPSTREAM="+core, "-e", "DEV_CORE_PRIVATE_UPSTREAM="+private, "-e", "DEV_CLIENT_UPSTREAM="+core,
		"-e", "OIDC_SESSION_COOKIE_NAME="+cookieName,
		image, "--entrypoints.web.address=127.0.0.1:0", "--providers.file.filename=/etc/runtime/routes.yml")
	// Traefik binds port 0 but names no port in its log, so the gateway's port is read from the one socket it listens on
	// (#440): its descriptors name the socket's inode, and the network's TCP table the inode's local port.
	var port int64
	require.Eventually(t, func() bool {
		state, err := exec.CommandContext(t.Context(), "docker", "exec", name, "sh", "-c",
			`cd /proc/$(pidof traefik) && for f in fd/*; do readlink "$f"; done; cat net/tcp`).Output() // #nosec G204 -- reads the fixture's own sockets.
		if err != nil {
			return false
		}
		lines := strings.Split(string(state), "\n")
		sockets := map[string]bool{}
		for _, line := range lines {
			if inode, ok := strings.CutPrefix(line, "socket:["); ok {
				sockets[strings.TrimSuffix(inode, "]")] = true
			}
		}
		for _, line := range lines {
			// sl, local address, remote address, state (0A: listening), queues, timer, retransmits, uid, timeout, inode
			if fields := strings.Fields(line); len(fields) > 9 && fields[3] == "0A" && sockets[fields[9]] {
				_, local, _ := strings.Cut(fields[1], ":")
				port, err = strconv.ParseInt(local, 16, 32)
				return err == nil
			}
		}
		return false
	}, 10*time.Second, 50*time.Millisecond)
	gateway := "http://127.0.0.1:" + strconv.FormatInt(port, 10)
	client := &http.Client{Timeout: time.Second}
	require.Eventually(t, func() bool {
		response, err := client.Get(gateway + "/healthz")
		if err != nil {
			return false
		}
		defer func() { _ = response.Body.Close() }()
		return response.StatusCode == http.StatusOK
	}, 10*time.Second, 50*time.Millisecond)
	return gateway
}

func runtimeStartupLoginBackoff(t *testing.T, gateway, admin string, rdb *goredis.Client) {
	t.Helper()
	email, password := uuid.NewString()+"@example.test", uuid.NewString()
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request := func(method, endpoint, body, accept string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, endpoint, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", accept)
		response, err := client.Do(req)
		require.NoError(t, err)
		return response
	}
	created := request(http.MethodPost, admin+"/admin/identities",
		fmt.Sprintf(`{"schema_id":"default","state":"active","traits":{"email":%q,"accepted_terms":true,"name":{"first":"Runtime","last":"User"}},"credentials":{"password":{"config":{"password":%q}}},"verifiable_addresses":[{"value":%q,"via":"email","verified":true,"status":"completed"}]}`, email, password, email), "application/json")
	require.NoError(t, created.Body.Close())
	require.Equal(t, http.StatusCreated, created.StatusCode)

	attempt := func(secret, accept string) *http.Response {
		t.Helper()
		initial := request(http.MethodGet, gateway+kratosLoginFlowPath+"/api", "", "application/json")
		defer func() { require.NoError(t, initial.Body.Close()) }()
		require.Equal(t, http.StatusOK, initial.StatusCode)
		var flow struct {
			ID uuid.UUID `json:"id"`
		}
		require.NoError(t, json.NewDecoder(initial.Body).Decode(&flow))
		return request(http.MethodPost, gateway+kratosLoginFlowPath+"?flow="+flow.ID.String(),
			fmt.Sprintf(`{"method":"password","identifier":%q,"password":%q}`, email, secret), accept)
	}
	assertPassword := func(secret string, status int) {
		t.Helper()
		response := attempt(secret, "application/json")
		defer func() { require.NoError(t, response.Body.Close()) }()
		require.Equal(t, status, response.StatusCode)
	}
	counter, ipCounter := "login_backoff:id:"+email, "login_backoff:ip:127.0.0.1"
	defer func() { require.NoError(t, rdb.Del(t.Context(), counter, ipCounter).Err()) }()
	wrong := uuid.NewString()
	for range 3 {
		assertPassword(wrong, http.StatusBadRequest)
	}
	require.Equal(t, "3", rdb.Get(t.Context(), counter).Val())
	require.Equal(t, "3", rdb.Get(t.Context(), ipCounter).Val())
	assertPassword(password, http.StatusOK)
	require.Eventually(t, func() bool {
		return rdb.Exists(t.Context(), counter, ipCounter).Val() == 0
	}, 3*time.Second, 20*time.Millisecond, "the successful password hook resets both counters")
	for range 10 {
		assertPassword(wrong, http.StatusBadRequest)
	}
	blocked := attempt(wrong, "application/json")
	require.Equal(t, http.StatusTooManyRequests, blocked.StatusCode)
	require.Empty(t, blocked.Header.Get("Retry-After"))
	var failure struct {
		Error struct {
			Code   int    `json:"code"`
			Reason string `json:"reason"`
		} `json:"error"`
	}
	require.NoError(t, json.NewDecoder(blocked.Body).Decode(&failure))
	require.NoError(t, blocked.Body.Close())
	require.Equal(t, http.StatusTooManyRequests, failure.Error.Code)
	require.Equal(t, "identifier", failure.Error.Reason)
	browser := attempt(wrong, "text/html")
	require.NoError(t, browser.Body.Close())
	require.Equal(t, http.StatusSeeOther, browser.StatusCode)
	location, err := browser.Location()
	require.NoError(t, err)
	require.Equal(t, "/login", location.Path)
	require.Equal(t, "true", location.Query().Get("lockout"))
	retry, err := strconv.Atoi(location.Query().Get("retry_after"))
	require.NoError(t, err)
	require.Positive(t, retry)

	refused := request(http.MethodPost, gateway+kratosLoginResetPath, fmt.Sprintf(`{"email":%q}`, email), "application/json")
	require.NoError(t, refused.Body.Close())
	require.Equal(t, http.StatusNotFound, refused.StatusCode)
	assertPassword(password, http.StatusTooManyRequests)
}

func runtimeStartupSignIn(t *testing.T, address string, provider *hydra.Client, cookies *middleware.SessionConfig, actor, subject uuid.UUID) *http.Cookie {
	t.Helper()
	ctx := t.Context()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	redirect := func(target string) *url.URL {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		require.NoError(t, err)
		response, err := client.Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		require.Contains(t, []int{http.StatusFound, http.StatusSeeOther}, response.StatusCode)
		location, err := response.Location()
		require.NoError(t, err)
		return location
	}
	login := redirect(redirect(address + "/api/auth/oidc/login").String())
	challenge := login.Query().Get("login_challenge")
	require.NotEmpty(t, challenge)
	// Supply the fixture identity at Hydra's admin boundary, then let the real BFF exchange its PKCE code.
	accepted, err := provider.AcceptLogin(ctx, challenge, app.HydraLoginAccept{Subject: subject, AMR: []string{"pwd"}})
	require.NoError(t, err)
	challenge = redirect(accepted).Query().Get("consent_challenge")
	require.NotEmpty(t, challenge)
	consent, err := provider.ConsentRequest(ctx, challenge)
	require.NoError(t, err)
	accepted, err = provider.AcceptConsent(ctx, challenge, app.HydraConsentAccept{
		GrantScope: consent.RequestedScope, GrantAudience: consent.RequestedAudience,
		Session: app.HydraSessionIn{IDToken: map[string]any{app.ClaimActorID: actor}},
	})
	require.NoError(t, err)
	callback := redirect(accepted)
	require.Equal(t, "/api/auth/oidc/callback", callback.Path)
	require.Equal(t, "/", redirect(callback.String()).Path)
	for _, cookie := range jar.Cookies(callback) {
		if cookie.Name == cookies.CookieName {
			return cookie
		}
	}
	require.FailNow(t, "the mounted BFF did not issue a cookie")
	return nil
}

func runtimeStartupRefresh(t *testing.T, address string, store session.Store, cookie *http.Cookie, sid, hydraContainer string) {
	t.Helper()
	initial, err := store.Get(t.Context(), sid)
	require.NoError(t, err)
	require.NotEmpty(t, initial.RefreshToken)
	signedIn := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	type result struct {
		status int
		header http.Header
		err    error
	}
	request := func(path string) result {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address+"/api/auth/oidc/"+path, nil)
		if err != nil {
			return result{err: err}
		}
		req.AddCookie(cookie)
		response, err := signedIn.Do(req)
		if err != nil {
			return result{err: err}
		}
		return result{status: response.StatusCode, header: response.Header, err: response.Body.Close()}
	}
	t.Run("Hydra outage preserves the session", func(t *testing.T) {
		controlHydra := func(action string) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			output, err := exec.CommandContext(ctx, "docker", action, hydraContainer).CombinedOutput() // #nosec G204 -- controls the private Hydra fixture.
			require.NoError(t, err, "Hydra fixture %s: %s", action, output)
		}
		controlHydra("pause")
		defer controlHydra("unpause")
		for range 4 {
			response := request("refresh")
			require.NoError(t, response.err)
			require.Equal(t, http.StatusServiceUnavailable, response.status)
			require.Equal(t, "5", response.header.Get("Retry-After"))
			require.Empty(t, response.header.Values("Set-Cookie"))
			current, err := store.Get(t.Context(), sid)
			require.NoError(t, err)
			require.Equal(t, initial.ActorID, current.ActorID)
			require.True(t, current.RefreshToken == initial.RefreshToken, "the live Redis session keeps its grant")
		}
	})
	responses := make(chan result, 2)
	for range 2 {
		go func() {
			responses <- request("refresh")
		}()
	}
	for range 2 {
		response := <-responses
		require.NoError(t, response.err)
		require.Equal(t, http.StatusNoContent, response.status)
	}
	rotated, err := store.Get(t.Context(), sid)
	require.NoError(t, err)
	require.True(t, rotated.RefreshToken != "" && rotated.RefreshToken != initial.RefreshToken, "Hydra rotated the refresh token")
	response := request("logout")
	require.NoError(t, response.err)
	require.Equal(t, http.StatusFound, response.status)
	response = request("refresh")
	require.NoError(t, response.err)
	require.Equal(t, http.StatusUnauthorized, response.status)
	response = request("app-handoff")
	require.NoError(t, response.err)
	require.Equal(t, http.StatusFound, response.status)
}

func runtimeStartupRegistration(t *testing.T, pool *pgxpool.Pool, provider *testkit.KratosCaptureFixture, coreURL string, invitations signupInvitations) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	guest := startOfferSignupGuest(t, pool, client, coreURL, invitations.space)
	guestAsset := seedGuestOfferAsset(t, pool, guest)
	providerURL, err := url.Parse(provider.PublicURL)
	require.NoError(t, err)
	providerURL.Host = net.JoinHostPort("localhost", providerURL.Port())
	native := *client
	native.Jar = nil
	request := func(transport *http.Client, method, endpoint, body string, expected int, result any) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, providerURL.String()+endpoint, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		resp, err := transport.Do(req)
		require.NoError(t, err)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		require.Equal(t, expected, resp.StatusCode, "%s %s", method, req.URL.Path)
		require.NoError(t, json.NewDecoder(resp.Body).Decode(result))
	}
	const email = invitationClaimSignupEmail
	password := uuid.NewString()
	type registrationResult struct {
		Identity struct{ ID uuid.UUID }
		UI       struct{ Nodes []kratosValidationNode }
	}
	register := func(expected int, first, last string) registrationResult {
		t.Helper()
		var flow struct {
			ID uuid.UUID `json:"id"`
		}
		request(&native, http.MethodGet, "/self-service/registration/api", "", http.StatusOK, &flow)
		var registered registrationResult
		request(&native, http.MethodPost, "/self-service/registration?flow="+flow.ID.String(),
			fmt.Sprintf(`{"method":"password","password":%q,"traits":{"email":%q,"accepted_terms":true,"name":{"first":%q,"last":%q}}}`,
				password, email, first, last), expected, &registered)
		return registered
	}
	first, last := strings.Repeat("界", 64), strings.Repeat("語", 63)
	rejected := register(http.StatusBadRequest, first+"界", last)
	require.Equal(t, uuid.Nil, rejected.Identity.ID)
	requireKratosNameLimit(t, rejected.UI.Nodes, "traits.name.first", "64")
	rejected = register(http.StatusBadRequest, first, last+"語")
	require.Equal(t, uuid.Nil, rejected.Identity.ID)
	requireKratosNameLimit(t, rejected.UI.Nodes, "traits.name.last", "63")

	identityID := register(http.StatusOK, first, last).Identity.ID
	require.NotEqual(t, uuid.Nil, identityID)
	require.Eventually(t, func() bool {
		var pending int
		err := provider.Owner.QueryRow(t.Context(), `SELECT count(*) FROM kratos_outbox WHERE identity_id=$1`, identityID).Scan(&pending)
		return err == nil && pending == 0
	}, 20*time.Second, 30*time.Millisecond)
	var unverified int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM "user" WHERE email=$2)+
 (SELECT count(*) FROM identity_binding WHERE provider='kratos' AND external_id=($1::uuid)::text)`, identityID, email).Scan(&unverified))
	require.Zero(t, unverified, "a password sign-up becomes a user only when its address is verified")

	login := func(expected int) uuid.UUID {
		t.Helper()
		var flow kratosBrowserFlow
		request(client, http.MethodGet, "/self-service/login/browser", "", http.StatusOK, &flow)
		csrf := flow.csrf(t)
		var response struct {
			Session struct {
				Identity struct {
					ID uuid.UUID `json:"id"`
				} `json:"identity"`
			} `json:"session"`
		}
		request(client, http.MethodPost, "/self-service/login?flow="+flow.ID.String(),
			fmt.Sprintf(`{"method":"password","password":%q,"identifier":%q,"csrf_token":%q}`, password, email, csrf), expected, &response)
		return response.Session.Identity.ID
	}
	verify := func() { verifyKratosEmail(t, provider, email) }
	require.Equal(t, uuid.Nil, login(http.StatusForbidden))
	verify()
	var actor uuid.UUID
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		var terms bool
		var facts, verifiedFacts, settings, accountRoles int
		err := pool.QueryRow(t.Context(), `SELECT b.actor_id,u.terms,
 (SELECT count(*) FROM outbox f WHERE f.aggregate_id=b.actor_id AND f.kind='identity.registered.v1'),
 (SELECT count(*) FROM outbox f WHERE f.aggregate_id=b.actor_id AND f.kind='identity.email_verified.v1' AND (f.payload->>'became_verified')::boolean),
 (SELECT count(*) FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
   WHERE a.entity_id=b.actor_id AND t.namespace='core' AND t.name='user_settings'),
 (SELECT count(DISTINCT c.role::text) FROM entity account JOIN credential c ON c.resource_id=account.id
   WHERE account.parent_id=b.actor_id AND account.entity_type='account' AND c.actor_id=b.actor_id
     AND c.role::text IN ('owner','admin'))
 FROM identity_binding b JOIN "user" u ON u.id=b.actor_id
 WHERE b.provider='kratos' AND b.external_id=($1::uuid)::text AND b.state='bound' AND u.email=$2`,
			identityID, email).Scan(&actor, &terms, &facts, &verifiedFacts, &settings, &accountRoles)
		require.NoError(check, err)
		require.NotEqual(check, uuid.Nil, actor)
		require.True(check, terms)
		require.Equal(check, 1, facts)
		require.Equal(check, 1, verifiedFacts, "the welcome follows the verification that created the user")
		require.Zero(check, settings, "a new member stores no copy of default settings")
		require.Equal(check, 2, accountRoles, "the signup owns and administers its account")
		var pending int
		err = provider.Owner.QueryRow(t.Context(), `SELECT count(*) FROM kratos_outbox WHERE identity_id=$1`, identityID).Scan(&pending)
		require.NoError(check, err)
		require.Zero(check, pending)
	}, 20*time.Second, 30*time.Millisecond, "the mounted Core worker provisions the verified signup once and acknowledges its hints")

	require.Equal(t, identityID, login(http.StatusOK))
	var settings kratosBrowserFlow
	request(client, http.MethodGet, "/self-service/settings/browser", "", http.StatusOK, &settings)
	request(client, http.MethodPost, "/self-service/settings?flow="+settings.ID.String(),
		fmt.Sprintf(`{"method":"profile","csrf_token":%q,"traits":{"email":%q,"accepted_terms":true,"name":{"first":%q,"last":%q}}}`,
			settings.csrf(t), email, first, last+"語"), http.StatusBadRequest, &settings)
	requireKratosNameLimit(t, settings.UI.Nodes, "traits.name.last", "63")
	runtimeStartupRegisteredViewer(t, client, coreURL, actor)
	guest.assertUpgrade(t, pool, actor)
	assertGuestOfferAssetAuthors(t, pool, guest.board, guestAsset, actor)
	invitation := invitations.check(t, pool, actor)
	acceptSignupInvitation(t, pool, client, coreURL, invitation, actor, invitations.space)
	require.Equal(t, uuid.Nil, register(http.StatusBadRequest, "Runtime", "Signup").Identity.ID, "Kratos refuses another live identity with the same email")

	kratosAdmin := kratos.NewClient(provider.AdminURL, provider.PublicURL)
	require.NoError(t, kratosAdmin.DeleteIdentity(t.Context(), identityID))
	require.Eventually(t, func() bool {
		var state string
		err := pool.QueryRow(t.Context(), `SELECT state FROM identity_binding WHERE provider='kratos' AND external_id=($1::uuid)::text`, identityID).Scan(&state)
		return err == nil && state == "deleted"
	}, 20*time.Second, 30*time.Millisecond)

	late := invitations.invite(t, pool, "en", "invited", false, false)
	client.Jar, err = cookiejar.New(nil)
	require.NoError(t, err)
	replacement := register(http.StatusOK, "Runtime", "Signup").Identity.ID
	require.NotEqual(t, uuid.Nil, replacement)
	require.NotEqual(t, identityID, replacement)
	require.Eventually(t, func() bool {
		var pending int
		err := provider.Owner.QueryRow(t.Context(), `SELECT count(*) FROM kratos_outbox WHERE identity_id=$1`, replacement).Scan(&pending)
		return err == nil && pending == 0
	}, 20*time.Second, 30*time.Millisecond)
	var bindings int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM identity_binding WHERE provider='kratos' AND external_id=($1::uuid)::text`, replacement).Scan(&bindings))
	require.Zero(t, bindings, "an unverified replacement does not bind")
	verify()
	require.Eventually(t, func() bool {
		var linked uuid.UUID
		err := pool.QueryRow(t.Context(),
			`SELECT actor_id FROM identity_binding WHERE provider='kratos' AND external_id=($1::uuid)::text AND state='bound'`, replacement).Scan(&linked)
		return err == nil && linked == actor
	}, 20*time.Second, 30*time.Millisecond)
	var facts int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind='identity.registered.v1'`, actor).Scan(&facts))
	require.Equal(t, 1, facts, "verified relink does not emit another registration fact")
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind='identity.email_verified.v1'`, actor).Scan(&facts))
	require.Equal(t, 1, facts, "verified relink does not emit another verification fact")
	var claimed bool
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT profile_created FROM membership_request WHERE id=$1`, late).Scan(&claimed))
	require.False(t, claimed, "relink leaves the new pending invitation untouched")
	require.Equal(t, replacement, login(http.StatusOK))
	runtimeStartupRegisteredViewer(t, client, coreURL, actor)
	assertVerifiedSignupClaims(t, pool, provider.AdminURL, invitations)
}

type kratosBrowserFlow struct {
	ID uuid.UUID
	UI struct{ Nodes []kratosValidationNode }
}

func (flow kratosBrowserFlow) csrf(t *testing.T) string {
	t.Helper()
	for _, node := range flow.UI.Nodes {
		if node.Attributes.Name == "csrf_token" {
			value, _ := node.Attributes.Value.(string)
			require.NotEmpty(t, value)
			return value
		}
	}
	t.Fatal("Kratos browser flow did not return a CSRF token")
	return ""
}

type kratosValidationNode struct {
	Attributes struct {
		Name  string
		Value any
	}
	Messages []struct{ Text string }
}

func requireKratosNameLimit(t *testing.T, nodes []kratosValidationNode, field, limit string) {
	t.Helper()
	for _, node := range nodes {
		if node.Attributes.Name == field {
			require.NotEmpty(t, node.Messages)
			require.Contains(t, node.Messages[0].Text, limit)
			return
		}
	}
	t.Fatalf("Kratos did not return the length error on %s", field)
}

// verifyKratosEmail completes Kratos's link verification of email through its native API and the fixture's mail.
func verifyKratosEmail(t *testing.T, provider *testkit.KratosCaptureFixture, email string) {
	t.Helper()
	public, err := url.Parse(provider.PublicURL)
	require.NoError(t, err)
	public.Host = net.JoinHostPort("localhost", public.Port())
	request := func(method, endpoint, body string, result any) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, public.String()+endpoint, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		require.NoError(t, err)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		require.Equal(t, http.StatusOK, resp.StatusCode, "%s %s", method, endpoint)
		require.NoError(t, json.NewDecoder(resp.Body).Decode(result))
	}
	var flow struct {
		ID uuid.UUID `json:"id"`
	}
	request(http.MethodGet, "/self-service/verification/api", "", &flow)
	require.NotEqual(t, uuid.Nil, flow.ID)
	var state struct {
		State string `json:"state"`
	}
	request(http.MethodPost, "/self-service/verification?flow="+flow.ID.String(), fmt.Sprintf(`{"method":"link","email":%q}`, email), &state)
	require.Equal(t, "sent_email", state.State)
	verification := runtimeStartupVerification(t, provider.MailURL, email, flow.ID)
	request(http.MethodPost, "/self-service/verification?flow="+url.QueryEscape(verification.Get("flow")),
		fmt.Sprintf(`{"method":"link","token":%q}`, verification.Get("token")), &state)
	require.Equal(t, "passed_challenge", state.State)
}

func runtimeStartupVerification(t *testing.T, mailURL, email string, flow uuid.UUID) url.Values {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	// Await defaults to the newest mail, which can be a welcome notice sent after the verification link.
	query := url.Values{"to": {email}}
	var verification url.Values
	ctx := t.Context()
	require.EventuallyWithT(t, func(t *assert.CollectT) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			mailURL+"/api/v1/inboxes/default/messages?"+query.Encode(), nil)
		require.NoError(t, err)
		res, err := client.Do(req)
		require.NoError(t, err)
		defer func() { require.NoError(t, res.Body.Close()) }()
		require.Equal(t, http.StatusOK, res.StatusCode)
		var messages struct {
			Emails []struct {
				Links []string `json:"links"`
			} `json:"emails"`
		}
		require.NoError(t, json.NewDecoder(res.Body).Decode(&messages))
		for _, message := range messages.Emails {
			for _, link := range message.Links {
				target, err := url.Parse(link)
				require.NoError(t, err)
				params := target.Query()
				if target.Path == "/self-service/verification" && params.Get("flow") == flow.String() {
					require.NotEmpty(t, params.Get("flow"))
					require.NotEmpty(t, params.Get("token"))
					verification = params
					return
				}
			}
		}
		t.Errorf("the verification link for this flow is absent from the recipient inbox")
	}, 25*time.Second, 100*time.Millisecond)
	return verification
}

func runtimeStartupRegisteredViewer(t *testing.T, client *http.Client, coreURL string, actor uuid.UUID) {
	t.Helper()
	next := coreURL + "/api/auth/oidc/login"
	for _, destination := range []string{"/oauth2/auth", "/api/oidc/login", "/oauth2/auth", "/api/oidc/consent", "/oauth2/auth", "/api/auth/oidc/callback", "/"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, next, nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Contains(t, []int{http.StatusFound, http.StatusSeeOther}, resp.StatusCode, "at %s", req.URL.Path)
		location, err := resp.Location()
		require.NoError(t, err)
		require.Equal(t, destination, location.Path)
		next = location.String()
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, coreURL+"/api/private/graphql", strings.NewReader(
		`{"query":"{viewer{actor{id settings} language homeSpace{id} session{authenticated}}}"}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var result struct {
		Data struct {
			Viewer struct {
				Actor struct {
					ID       uuid.UUID       `json:"id"`
					Settings json.RawMessage `json:"settings"`
				} `json:"actor"`
				Session struct {
					Authenticated bool `json:"authenticated"`
				} `json:"session"`
			} `json:"viewer"`
		} `json:"data"`
		Errors json.RawMessage `json:"errors"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
	require.Empty(t, result.Errors, string(result.Errors))
	require.True(t, result.Data.Viewer.Session.Authenticated)
	require.Equal(t, actor, result.Data.Viewer.Actor.ID)
	require.Contains(t, string(result.Data.Viewer.Actor.Settings), "contribution_roles_publicly_visible")
}

func runtimeStartupConfig(t *testing.T, client *http.Client, address, issuer string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, address+"/api/private/graphql", strings.NewReader(
		`{"query":"{config{platformId languages defaultLanguage features links{key url} authentication{kratosPublicUrl issuer} authProviders iframeAllowlist telemetry{environment} geo{enabled} versions{server}}}"}`))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var result struct {
		Data struct {
			Config app.ConfigDocument `json:"config"`
		} `json:"data"`
		Errors json.RawMessage `json:"errors"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
	require.Empty(t, result.Errors, string(result.Errors))
	require.Equal(t, issuer, result.Data.Config.Authentication.Issuer)
	require.Equal(t, "nl", result.Data.Config.DefaultLanguage)
	require.Contains(t, result.Data.Config.Languages, "nl")
	require.Contains(t, string(result.Data.Config.Links), "https://example.test/terms")
	require.JSONEq(t, `null`, string(result.Data.Config.Geo))
	require.JSONEq(t, `null`, string(result.Data.Config.Telemetry))
	require.JSONEq(t, `null`, string(result.Data.Config.Versions))
}

func runtimeStartupRequest(t *testing.T, client *http.Client, endpoint string, cookie *http.Cookie, assertion string, space, actor uuid.UUID, readable bool) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader(
		`{"query":"{spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},first:1){edges{node{id about{displayName} can{read}}} pageInfo{hasNextPage}}}"}`))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		request.AddCookie(cookie)
	}
	if assertion != "" {
		request.Header.Set(contextHeader, assertion)
	}
	response, err := client.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var result struct {
		Data struct {
			Spaces struct {
				Edges []struct {
					Node struct {
						ID    uuid.UUID                    `json:"id"`
						About struct{ DisplayName string } `json:"about"`
						Can   struct{ Read bool }          `json:"can"`
					} `json:"node"`
				} `json:"edges"`
			} `json:"spaces"`
		} `json:"data"`
		Extensions struct {
			RequestContext struct {
				Requester uuid.UUID `json:"requester"`
				Effective uuid.UUID `json:"effective"`
				Anonymous bool      `json:"anonymous"`
			} `json:"requestContext"`
		} `json:"extensions"`
		Errors json.RawMessage `json:"errors"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
	require.Empty(t, result.Errors, string(result.Errors))
	require.Equal(t, actor, result.Extensions.RequestContext.Requester)
	require.Equal(t, actor, result.Extensions.RequestContext.Effective)
	require.Equal(t, actor == entity.AnonymousActorID, result.Extensions.RequestContext.Anonymous)
	require.Len(t, result.Data.Spaces.Edges, 1)
	require.Equal(t, space, result.Data.Spaces.Edges[0].Node.ID)
	require.Equal(t, "Runtime space", result.Data.Spaces.Edges[0].Node.About.DisplayName)
	require.Equal(t, readable, result.Data.Spaces.Edges[0].Node.Can.Read)
}

// runtimeStartupFileAccess is the mounted witness: the real cmd/file binary against this real core, a
// browser session through core's Auth chain and its verdict, imported bytes at their blob name's path. The
// creator's upload grace has passed, so only an owner's READ admits a file.
func runtimeStartupFileAccess(t *testing.T, owner *pgxpool.Pool, runtimeURL, address, internal, kratos string, cookie *http.Cookie, space, creator uuid.UUID) string {
	t.Helper()
	ctx := t.Context()
	content := []byte("cut 1 serves this imported file")
	hash := sha256.Sum256(content)
	// An imported blob keeps its legacy SHA3 name, which is not its SHA-256 content hash, at aa/bb/<name>.
	legacyName := sha3.Sum256(content)
	storageRoot, name := t.TempDir(), hex.EncodeToString(legacyName[:])
	require.NoError(t, os.MkdirAll(filepath.Join(storageRoot, name[0:2], name[2:4]), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(storageRoot, name[0:2], name[2:4], name), content, 0o600))
	var attached, unattached uuid.UUID
	imported := func(statement string, arguments ...any) {
		t.Helper()
		// Cut 1 serves imported files, written as cmd/importer/files writes them: one bulk transaction, triggers off.
		require.NoError(t, pgx.BeginFunc(ctx, owner, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, statement, arguments...)
			return err
		}))
	}
	imported(`INSERT INTO storage_target(name,kind,endpoint) VALUES('runtime-fs','fs',$1)`, storageRoot)
	require.NoError(t, pgx.BeginFunc(ctx, owner, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `WITH b AS (INSERT INTO blob(content_hash,name,size,committed)
 VALUES($1,$3,$2,true),(sha256(convert_to(gen_random_uuid()::text,'UTF8')),gen_random_uuid()::text,1,true) RETURNING content_hash,size),
 r AS (INSERT INTO blob_replica(content_hash,target,state) SELECT content_hash,'runtime-fs','present' FROM b
 WHERE content_hash=$1),
 f AS (INSERT INTO file(bucket_id,content_hash,mime,size,name,content_metadata,created_by,created_at,attachment_state)
 SELECT entity_bucket($4),content_hash,'text/plain',size,'x','{"format":"text/plain","format_version":1}',$5,
 CASE WHEN content_hash=$1 THEN now()-interval '2 days' ELSE now() END,CASE WHEN content_hash=$1 THEN 'attached' ELSE 'never' END
 FROM b RETURNING id,content_hash)
 SELECT (SELECT id FROM f WHERE content_hash=$1),(SELECT id FROM f WHERE content_hash<>$1)`,
			hash[:], len(content), name, space, creator).Scan(&attached, &unattached)
	}))
	imported(`UPDATE file SET owner_entity_id=$1 WHERE id=$2`, space, attached)
	// Legacy rows without a recorded uploader, so only the owner verdict decides.
	imported(`UPDATE file SET created_by=NULL WHERE id IN ($1,$2)`, attached, unattached)

	core, err := httpadapter.NewFileCoreClient("http://"+internal, 5*time.Second)
	require.NoError(t, err)
	defer core.Close()
	role := "attachment"
	require.NoError(t, core.FileAccess(ctx, attached, app.FileAccessRequest{Owner: &space, Slot: &role}, creator))

	binary := filepath.Join(t.TempDir(), "alkemio-file")
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, "github.com/alkem-io/server-go/cmd/file") // #nosec G204 -- fixed package and temporary output.
	output, err := build.CombinedOutput()
	require.NoError(t, err, "build cmd/file: %s", output)
	server := exec.CommandContext(ctx, binary) // #nosec G204 -- the binary built above.
	server.Env = append(os.Environ(), "DATABASE_URL="+runtimeURL, "DB_TRANSACTION_TIMEOUT=30s", "CORE_INTERNAL_URL=http://"+internal,
		"FILE_CACHE_DIR="+t.TempDir(), "FILE_CACHE_BYTES=1048576", "FILE_STORAGE_CREDENTIALS=",
		"UPLOAD_PUBLIC_KEYS="+coreUploadPublicKeys(t), "FILE_REPLICA_INTERVAL=10s")
	filePublic, _ := testkit.StartFileServer(t, server)
	files := "http://" + filePublic
	client := &http.Client{Timeout: 5 * time.Second}
	get := func(method, url string, session *http.Cookie) (int, http.Header, string) {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, method, url, nil)
		require.NoError(t, err)
		if session != nil {
			request.AddCookie(session)
			request.Header.Set(middleware.ForwardedActorIDHeader, uuid.NewString())
		}
		response, err := client.Do(request)
		if err != nil {
			return 0, nil, err.Error()
		}
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return response.StatusCode, response.Header, string(body)
	}
	require.Eventually(t, func() bool { code, _, _ := get(http.MethodGet, files+"/health", nil); return code == http.StatusOK },
		15*time.Second, 50*time.Millisecond, "the file container becomes ready with its storage target")

	gateway := runtimeStartupGateway(t, strings.Replace(address, "localhost", "127.0.0.1", 1), "http://"+internal, files, kratos, cookie.Name)
	download := gateway + "/api/files/"
	code, header, body := get(http.MethodGet, download+attached.String(), cookie)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, string(content), body, "the bytes at the blob name's path")
	require.Equal(t, `"`+hex.EncodeToString(hash[:])+`"`, header.Get("ETag"))
	require.Equal(t, "private, no-cache", header.Get("Cache-Control"))
	invalid := *cookie // #nosec G124 -- a request fixture sends an intentionally invalid value, with no Set-Cookie.
	invalid.Value = "invalid"
	for name, refusal := range map[string]struct {
		url     string
		session *http.Cookie
		status  int
	}{
		"anonymous browser on a registered-only space": {download + attached.String(), nil, http.StatusForbidden},
		"invalid session at the gateway":               {download + attached.String(), &invalid, http.StatusUnauthorized},
		"direct file needs a gateway actor":            {files + "/api/files/" + attached.String(), nil, http.StatusUnauthorized},
		"file with no readable owner":                  {download + unattached.String(), cookie, http.StatusForbidden},
		"well-formed absent id":                        {download + uuid.NewString(), cookie, http.StatusForbidden},
		"absent id with an occurrence": {download + uuid.NewString() + "?owner=" + space.String() + "&slot=attachment",
			cookie, http.StatusForbidden},
		"malformed id":                         {download + "not-a-uuid", cookie, http.StatusNotFound},
		"file check on the file container":     {files + "/internal/authz/file", cookie, http.StatusNotFound},
		"file check on core's public listener": {address + "/internal/authz/file", cookie, http.StatusNotFound},
	} {
		method := http.MethodGet
		if strings.HasPrefix(refusal.url, address) {
			method = http.MethodPost
		}
		code, _, body := get(method, refusal.url, refusal.session)
		require.Equal(t, refusal.status, code, "%s: %s", name, body)
	}

	imported(`UPDATE file SET owner_entity_id=NULL WHERE id=$1`, attached)
	code, _, _ = get(http.MethodGet, download+attached.String(), cookie)
	require.Equal(t, http.StatusOK, code, "core keeps the verdict up to its 10 s bound")
	require.Eventually(t, func() bool {
		code, _, _ := get(http.MethodGet, download+attached.String(), cookie)
		return code == http.StatusForbidden
	}, app.FileVerdictTTL+5*time.Second, 250*time.Millisecond, "the revoked reader is refused, its cached bytes too")
	return gateway
}

func runtimeStartupDatabase(t *testing.T, owner *pgxpool.Pool) string {
	t.Helper()
	// One database role, the database admin, runs core: the startup
	// connection is the owner's, with no runtime-role installation or grant boundary to probe.
	connection, err := url.Parse(owner.Config().ConnString())
	require.NoError(t, err)
	connection.Path = "/" + owner.Config().ConnConfig.Database
	query := connection.Query()
	query.Set("dbname", owner.Config().ConnConfig.Database)
	connection.RawQuery = query.Encode()
	return connection.String()
}

func runtimeProviderIdentity(t *testing.T, endpoint, email string) uuid.UUID {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint+"/admin/identities",
		strings.NewReader(fmt.Sprintf(`{"schema_id":"default","state":"active","traits":{"email":%q,"accepted_terms":true,"name":{"first":"Runtime","last":"User"}}}`, email)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, response.StatusCode)
	var identity struct {
		ID uuid.UUID `json:"id"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&identity))
	require.NoError(t, response.Body.Close())
	return identity.ID
}

func runtimeStartupSpace(t *testing.T, pool *pgxpool.Pool) (uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	external := uuid.New()
	space, actor := runtimeStartupSpaceForIdentity(t, pool, external)
	return space, actor, external
}

func runtimeStartupSpaceForIdentity(t *testing.T, pool *pgxpool.Pool, external uuid.UUID) (uuid.UUID, uuid.UUID) {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	var space, actor uuid.UUID
	require.NoError(t, tx.QueryRow(t.Context(), `WITH host AS MATERIALIZED (
 SELECT create_user_graph('runtime-host','runtime-host@example.test','Runtime','Host','Runtime host',$1) AS graph)
 SELECT create_space_graph(platform_id(),'runtime-space','Runtime space','{"allow_subspaces":false,"allow_callouts":false,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"registered","allow_platform_support_as_admin":false,
 "visibility":"active"}',(graph->>'account_id')::uuid,'00000000-0000-0000-0000-00000000000b'),(graph->>'user_id')::uuid
 FROM host`, external).Scan(&space, &actor))
	require.NoError(t, tx.Commit(t.Context()))
	return space, actor
}

func runtimeStartupBroker(t *testing.T, client *http.Client, address string, provider *hydra.Client) {
	t.Helper()
	ctx := t.Context()
	browser, err := provider.Client(ctx, "alkemio-web-go")
	require.NoError(t, err, "Core must provision the BFF client before serving")
	require.Equal(t, []string{address + "/api/auth/oidc/callback"}, browser.RedirectURIs)

	discovery, err := client.Get(address + "/_matrix/client/v1/auth_metadata")
	require.NoError(t, err)
	defer func() { require.NoError(t, discovery.Body.Close()) }()
	require.Equal(t, http.StatusOK, discovery.StatusCode)
	var metadata struct {
		RegisterURL string `json:"registration_endpoint"`
	}
	require.NoError(t, json.NewDecoder(discovery.Body).Decode(&metadata))
	require.Equal(t, address+"/api/oidc/register", metadata.RegisterURL)

	runtimeStartupRegisterClient(t, client, metadata.RegisterURL, provider, "element-x-android",
		`{"client_name":"Element X","application_type":"native","token_endpoint_auth_method":"none",
		"redirect_uris":["io.element.android:/"],"response_types":["code"],
		"grant_types":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:device_code"],
		"client_uri":"https://element.io/apps/android","logo_uri":"https://element.io/mobile-icon.png",
		"tos_uri":"https://element.io/acceptable-use-policy-terms","policy_uri":"https://element.io/privacy"}`,
		"io.element.android:/")
	runtimeStartupRegisterClient(t, client, metadata.RegisterURL, provider, "element-web-hosted",
		`{"client_name":"Element","application_type":"web","token_endpoint_auth_method":"none",
		"redirect_uris":["https://app.element.io/?no_universal_links=true"],"response_types":["code"],
		"grant_types":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:device_code"],
		"client_uri":"https://app.element.io","logo_uri":"https://app.element.io/vector-icons/1024.png"}`,
		"https://app.element.io/?no_universal_links=true")
}

func runtimeStartupRegisterClient(t *testing.T, client *http.Client, endpoint string, provider *hydra.Client, legacyID, request, callback string) {
	t.Helper()
	ctx := t.Context()
	_, err := provider.Client(ctx, legacyID)
	require.ErrorIs(t, err, domain.ErrNotFound, "no per-app client is provisioned")
	body := []byte(request)
	refused, err := client.Post(endpoint, "application/json", bytes.NewReader(
		bytes.Replace(body, []byte(`"token_endpoint_auth_method":"none"`), []byte(`"token_endpoint_auth_method":"client_secret_basic"`), 1)))
	require.NoError(t, err)
	require.NoError(t, refused.Body.Close())
	require.Equal(t, http.StatusBadRequest, refused.StatusCode, "only public clients register")

	ids := map[string]bool{}
	for range 2 {
		registered, err := client.Post(endpoint, "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, registered.StatusCode)
		var result app.RegisteredClient
		decodeErr := json.NewDecoder(registered.Body).Decode(&result)
		require.NoError(t, registered.Body.Close())
		require.NoError(t, decodeErr)
		require.NotEqual(t, legacyID, result.ClientID)
		ids[result.ClientID] = true
		element, err := provider.Client(ctx, result.ClientID)
		require.NoError(t, err)
		require.Equal(t, []string{callback}, element.RedirectURIs)
		require.Equal(t, "matrix-client@1", element.Metadata["alkemio_client_policy"])
		require.Contains(t, element.GrantTypes, "urn:ietf:params:oauth:grant-type:device_code")
		require.Equal(t, "10m0s", element.AuthCodeAccessTokenLifespan)
		require.Equal(t, "10m0s", element.RefreshAccessTokenLifespan)
		require.Equal(t, "336h0m0s", element.AuthCodeRefreshTokenLifespan)
		require.Equal(t, "336h0m0s", element.RefreshRefreshTokenLifespan)
	}
	require.Len(t, ids, 1, "identical metadata names one provider client")
}

// runtimeStartupNATS starts a NATS fixture on port 0 and returns its URL, from the port its startup line names (#440).
func runtimeStartupNATS(t *testing.T) string {
	t.Helper()
	const image = "nats:2.11-alpine@sha256:e4bf19f15fd3218814a4e3c9e0064e1334bd8aa20d5984b9f1a0afd084f8cc00"
	name := "core-runtime-nats-" + uuid.NewString()
	testkit.StartDockerFixture(t, name, t.TempDir(), "/runtime-fixture",
		image, "nats-server", "-a", "127.0.0.1", "-p", "-1", "-js", "-sd", "/tmp/jetstream")
	bound := testkit.FixtureLogMatch(t, name, regexp.MustCompile(`(?s)Listening for client connections on (127\.0\.0\.1:\d+).*Server is ready`))
	return "nats://" + bound[1]
}

func runtimeStartupHydra(t *testing.T, origin string, hook bool) (string, string, string) {
	t.Helper()
	pool := testkit.EmptyDatabase(t)
	connection, err := url.Parse(pool.Config().ConnString())
	require.NoError(t, err)
	connection.Path = "/" + pool.Config().ConnConfig.Database
	query := connection.Query()
	query.Set("dbname", pool.Config().ConnConfig.Database)
	connection.RawQuery = query.Encode()
	image := "oryd/hydra@sha256:ff67c7fb5f95074fa53374d41151713554960504b340cd3f95b09e65deaea2a9"
	container := "core-runtime-hydra-" + uuid.NewString()
	arguments := append([]string{"run", "--rm"}, testkit.DockerPlacement(t)...)
	arguments = append(arguments, "-e", "DSN="+connection.String(), image, "migrate", "sql", "-e", "--yes")
	command := exec.CommandContext(t.Context(), "docker", arguments...) // #nosec G204 -- pinned image and private fixture database, no shell.
	output, err := command.CombinedOutput()
	require.NoError(t, err, "Hydra migration: %s", output)
	publicPort, adminPort := runtimeStartupPort(t), runtimeStartupPort(t)
	issuer := "http://localhost:" + strconv.Itoa(publicPort)
	admin := "http://localhost:" + strconv.Itoa(adminPort)
	settings := fmt.Sprintf(`{"serve":{"public":{"host":"127.0.0.1","port":%d},"admin":{"host":"127.0.0.1","port":%d}},
 "urls":{"self":{"issuer":%q,"public":%q,"admin":%q},"login":%q,"consent":%q,"logout":%q},
 "secrets":{"system":["runtime-fixture-secret-32-bytes-long"]},"log":{"level":"error"}}`,
		publicPort, adminPort, issuer+"/", issuer+"/", admin+"/", origin+"/api/oidc/login", origin+"/api/oidc/consent", origin+"/api/oidc/logout")
	directory := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(directory, "hydra.json"), []byte(settings), 0600))
	environment := []string{"-e", "DSN=" + connection.String()}
	if hook {
		environment = append(environment, "-e", "OAUTH2_TOKEN_HOOK_URL="+origin+"/api/oidc/hook", "-e", "STRATEGIES_ACCESS_TOKEN=jwt",
			"-e", "OAUTH2_ALLOWED_TOP_LEVEL_CLAIMS=alkemio_actor_id")
	}
	testkit.StartDockerFixture(t, container, directory, "/etc/runtime",
		append(environment, image, "serve", "all", "-c", "/etc/runtime/hydra.json", "--dev")...)
	client := &http.Client{Timeout: time.Second}
	require.Eventually(t, func() bool {
		response, err := client.Get(admin + "/health/ready")
		if err != nil {
			return false
		}
		defer func() { _ = response.Body.Close() }()
		return response.StatusCode == http.StatusOK
	}, 20*time.Second, 100*time.Millisecond)
	return issuer, admin, container
}

// loggedCoreAddress waits for Core's listening line with message in its JSON output and returns the address it bound.
func loggedCoreAddress(t *testing.T, output *os.File, message string) string {
	t.Helper()
	var port int
	require.Eventually(t, func() bool {
		log, err := os.ReadFile(output.Name())
		if !assert.NoError(t, err) { // the condition runs off the test goroutine, so it must not stop the test
			return false
		}
		for line := range bytes.SplitSeq(log, []byte("\n")) {
			var entry struct {
				Message string
				Port    int
			}
			if json.Unmarshal(line, &entry) == nil && entry.Message == message && entry.Port != 0 {
				port = entry.Port
				return true
			}
		}
		return false
	}, 30*time.Second, 20*time.Millisecond)
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

// awaitCoreStartup returns once core answers ready. Boot takes two to three seconds with the race detector and more than
// five on a busy runner, so the limit only catches a boot that hangs; a boot that fails ends the wait at once. Core's own
// log goes to a file, so both failures print it.
func awaitCoreStartup(t *testing.T, client *http.Client, address string, done chan int, output *os.File) {
	t.Helper()
	const limit = 30 * time.Second
	fail := func(reason string) {
		t.Helper()
		log, err := os.ReadFile(output.Name())
		require.NoError(t, err)
		require.FailNow(t, reason, "core log:\n%s", log)
	}
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	for deadline := time.After(limit); ; {
		select {
		case code := <-done:
			done <- code // the caller's cleanup reads it as well
			fail(fmt.Sprintf("core exited with code %d while starting", code))
		case <-deadline:
			fail(fmt.Sprintf("core was not ready after %s", limit))
		case <-poll.C:
			response, err := client.Get(address + "/healthz")
			if err != nil {
				continue
			}
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return
			}
		}
	}
}

// runtimeStartupPort probes a free port for Hydra, whose settings refuse port 0 (serve.*.port has the minimum 1) and
// whose issuer names its own public port.
func runtimeStartupPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	return port
}

const invitationClaimSignupEmail = "runtime-signup@example.test"

type signupInvitations struct {
	pending, expired, cancelled, claimed uuid.UUID
	additional                           uuid.UUID
	space, inviter                       uuid.UUID
	email                                string
}

func prepareSignupInvitations(t *testing.T, pool *pgxpool.Pool, space, inviter uuid.UUID) signupInvitations {
	t.Helper()
	ctx := t.Context()
	f := seedSignupInvitations(t, pool, space, inviter, invitationClaimSignupEmail)
	var secondSpace uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'runtime-claim-second','Second invitation space',
		'{"visibility":"active","parent_rights_policy":"registered"}',account_id,$2) FROM space WHERE id=$1`, space, inviter).Scan(&secondSpace))
	second := signupInvitations{space: secondSpace, inviter: inviter, email: f.email}
	f.additional = second.invite(t, pool, "nl", "invited", false, false)
	return f
}

func seedSignupInvitations(t *testing.T, pool *pgxpool.Pool, space, inviter uuid.UUID, email string) signupInvitations {
	t.Helper()
	f := signupInvitations{space: space, inviter: inviter, email: email}
	f.pending = f.invite(t, pool, "nl", "invited", false, false)
	f.expired = f.invite(t, pool, "en", "invited", false, true)
	f.cancelled = f.invite(t, pool, "en", "cancelled", false, false)
	f.claimed = f.invite(t, pool, "en", "archived", true, false)
	return f
}

func (f signupInvitations) invite(t *testing.T, pool *pgxpool.Pool, language, state string, claimed, expired bool) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	id := uuid.Must(uuid.NewV7())
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT create_membership_request($1,$2,'platform_invitation',NULL,$3,
			ARRAY['member']::authz_credential_role[],'Welcome',NULL,$4,$5,now(),NULL,false)`,
			id, f.space, f.email, language, f.inviter); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE membership_request SET state=$2,profile_created=$3,
			expires_at=CASE WHEN $4::boolean THEN now()-interval '1 day' END WHERE id=$1`, id, state, claimed, expired); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,$2)::authz_scalar
			WHERE entity_id=$1 AND fact_id='lifecycle_state'`, id, state)
		return err
	}))
	return id
}

func (f signupInvitations) check(t *testing.T, pool *pgxpool.Pool, actor uuid.UUID) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	var invitation uuid.UUID
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var archived, addressed, granted int
		err := pool.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM membership_request WHERE id=$1 AND state='archived' AND profile_created AND actor_id IS NULL),
			(SELECT count(*) FROM membership_request r JOIN entity e ON e.id=r.id
			  WHERE r.actor_id=$2 AND e.parent_id=$3 AND r.kind='membership_invitation' AND r.state='invited'
			   AND r.language='nl' AND r.message='Welcome' AND e.created_by=$4),
			(SELECT count(*) FROM credential WHERE actor_id=$2 AND resource_id=$3 AND role::text='invitee')`,
			f.pending, actor, f.space, f.inviter).Scan(&archived, &addressed, &granted)
		require.NoError(c, err)
		require.Equal(c, 1, archived)
		require.Equal(c, 1, addressed)
		require.Equal(c, 1, granted)
	}, 15*time.Second, 50*time.Millisecond)
	if f.additional != uuid.Nil {
		var addressed bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM membership_request source
			JOIN entity origin ON origin.id=source.id JOIN entity target ON target.parent_id=origin.parent_id
			JOIN membership_request r ON r.id=target.id
			WHERE source.id=$1 AND source.state='archived' AND source.profile_created
			 AND r.actor_id=$2 AND r.kind='membership_invitation' AND r.state='invited')`, f.additional, actor).Scan(&addressed))
		require.True(t, addressed, "the same transaction claims the invitation to another space")
	}
	require.NoError(t, pool.QueryRow(ctx, `SELECT r.id FROM membership_request r JOIN entity e ON e.id=r.id
		WHERE r.actor_id=$1 AND e.parent_id=$2 AND r.kind='membership_invitation'`, actor, f.space).Scan(&invitation))
	for _, expected := range []struct {
		id      uuid.UUID
		state   string
		claimed bool
	}{
		{f.expired, "invited", false}, {f.cancelled, "cancelled", false}, {f.claimed, "archived", true},
	} {
		var state string
		var claimed bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT state, profile_created FROM membership_request WHERE id=$1`, expected.id).Scan(&state, &claimed))
		require.Equal(t, expected.state, state)
		require.Equal(t, expected.claimed, claimed)
	}
	var language string
	var answered bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT a.value->>'language',(a.value->>'language_offer_answered')::boolean
		FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
		WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='user_settings'`, actor).Scan(&language, &answered))
	require.Equal(t, "nl", language)
	require.True(t, answered)
	return invitation
}

func acceptSignupInvitation(t *testing.T, pool *pgxpool.Pool, client *http.Client, coreURL string, invitation, actor, space uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	body := `{"query":"mutation($id:UUID!){respondToRequest(id:$id,event:\"ACCEPT\"){viewer{id}}}","variables":{"id":"` + invitation.String() + `"}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, coreURL+"/api/private/graphql", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var result struct {
		Errors []struct {
			Extensions struct{ Code string }
		}
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
	require.Empty(t, result.Errors)
	var member bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM credential WHERE actor_id=$1
		AND resource_id=$2 AND role::text='member')`, actor, space).Scan(&member))
	require.True(t, member)
}

// Kratos's Admin API supplies the verified snapshot an OIDC registration would produce.
// A separate PATCH changes the traits and their verification in one provider update.
func verifiedSignupProviderAddress(t *testing.T, admin string, identityID uuid.UUID, email string) uuid.UUID {
	t.Helper()
	method, endpoint, media := http.MethodPost, admin+"/admin/identities", "application/json"
	addresses := fmt.Sprintf(`[{"value":%q,"via":"email","verified":true,"status":"completed"}]`, email)
	body := fmt.Sprintf(`{"schema_id":"default","state":"active","traits":{"email":%q,"accepted_terms":true,
		"name":{"first":"Verified","last":"Signup"}},"verifiable_addresses":%s,
		"credentials":{"oidc":{"config":{"providers":[{"provider":"github","subject":%q}]}}}}`, email, addresses, email)
	want := http.StatusCreated
	if identityID != uuid.Nil {
		method, endpoint, media = http.MethodPatch, endpoint+"/"+identityID.String(), "application/json-patch+json"
		body = fmt.Sprintf(`[{"op":"replace","path":"/traits/email","value":%q},
			{"op":"replace","path":"/verifiable_addresses","value":%s}]`, email, addresses)
		want = http.StatusOK
	}
	req, err := http.NewRequestWithContext(t.Context(), method, endpoint, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", media)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	require.Equal(t, want, resp.StatusCode)
	var result struct{ ID uuid.UUID }
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
	require.NotEqual(t, uuid.Nil, result.ID)
	return result.ID
}

func assertVerifiedSignupClaims(t *testing.T, pool *pgxpool.Pool, providerAdmin string, original signupInvitations) {
	t.Helper()
	alreadyVerified := seedSignupInvitations(t, pool, original.space, original.inviter, "already-verified@example.test")
	external := verifiedSignupProviderAddress(t, providerAdmin, uuid.Nil, alreadyVerified.email)
	var actor uuid.UUID
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		err := pool.QueryRow(t.Context(), `SELECT actor_id FROM identity_binding
			WHERE external_id=($1::uuid)::text AND state='bound'`, external).Scan(&actor)
		require.NoError(c, err)
	}, 15*time.Second, 50*time.Millisecond)
	alreadyVerified.check(t, pool, actor)
	var registered, verified int
	facts := func() {
		t.Helper()
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FILTER(WHERE kind='identity.registered.v1'),
			count(*) FILTER(WHERE kind='identity.email_verified.v1') FROM outbox WHERE aggregate_id=$1`,
			actor).Scan(&registered, &verified))
	}
	facts()
	require.Equal(t, 1, registered)
	require.Zero(t, verified, "a verified initial projection claims through the registration fact")

	// Claim the second address for the same actor and verify that the
	// already-open actor invitation remains a single request.
	changed := signupInvitations{space: original.space, inviter: original.inviter, email: "verified-change@example.test"}
	changed.pending = changed.invite(t, pool, "en", "invited", false, false)
	require.Equal(t, external, verifiedSignupProviderAddress(t, providerAdmin, external, changed.email))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var claimed bool
		err := pool.QueryRow(t.Context(), `SELECT profile_created FROM membership_request WHERE id=$1`, changed.pending).Scan(&claimed)
		require.NoError(c, err)
		require.True(c, claimed)
	}, 15*time.Second, 50*time.Millisecond)
	facts()
	require.Equal(t, 1, registered)
	require.Equal(t, 1, verified)
	var addressed int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM membership_request r JOIN entity e ON e.id=r.id
		WHERE r.actor_id=$1 AND e.parent_id=$2 AND r.kind='membership_invitation'`, actor, original.space).Scan(&addressed))
	require.Equal(t, 1, addressed)
}
