// Package config loads all environment-dependent values at startup — the
// ONLY place os.Getenv is allowed.
package config

import (
	"encoding/json"
	"math"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alkem-io/server-go/internal/devtoken"
	"github.com/alkem-io/server-go/internal/logging"
)

type Config struct {
	Logging         logging.Settings
	Unknown         *UnknownSettings // deployment keys Core does not read: ignored, logged once at start
	Policy          CorePolicy
	Server          Server
	DB              DB
	DocumentOpen    DocumentOpen
	IdentityCapture IdentityCapture
	NonInteractive  NonInteractive
	Bootstrap       Bootstrap
	Public          Public
	Identity        Identity
	Matrix          Matrix
	Proxy           Proxy
	NATSURL         string
	Sweep           Sweep
	Notifications   NotificationProviders
	Reporting       *Reporting
	Geocoding       *Geocoding

	Search                    *Search
	CapabilityConsumerBackoff []time.Duration
}

type Sweep struct {
	IntervalS int
}

type Server struct {
	Port            int
	InternalAddress string
	// DevMode enables the GraphQL sqlQueries/dbTimeMs response extension.
	// Never enable it in production.
	DevMode bool
	// Production marks a production deployment; combined with
	// NonInteractive.Enabled it aborts startup (safety gate).
	Production bool
}

type DB struct {
	URL string
	// TransactionTimeout is the one bound on every database transaction: the server enforces it on each
	// pooled connection (transaction_timeout, PostgreSQL 17+) and every intent's Go deadline derives from it, so the
	// two cannot disagree. It is the authz-window bound of the evaluator-time contract and has no code default.
	TransactionTimeout time.Duration
	// PoolMax and PoolMin size the connection pool (DATABASE_POOL_MAX, legacy's name, and DATABASE_POOL_MIN). A space
	// page fires about fifteen requests at once and a fresh connection costs ~160 ms to prepare,
	// so PoolMin connections are opened and prepared before Core is ready; the floor never passes the ceiling.
	PoolMax, PoolMin int
	retirement       *poolRetirement
}

// Core retains prepared connections by default. Other DB consumers keep pgx's retirement settings.
type poolRetirement struct {
	lifetime, idle time.Duration
}

func (d DB) PoolConfig() (*pgxpool.Config, error) {
	if d.TransactionTimeout < time.Millisecond {
		return nil, logging.Diagnostic("db: transaction timeout is required and must be at least 1ms")
	}
	pool, err := pgxpool.ParseConfig(d.URL)
	if err != nil {
		return nil, logging.Diagnostic("invalid database connection settings").Annotate(err)
	}
	pool.ConnConfig.RuntimeParams["jit"] = "off"
	// Generic plans from a statement's first execution, so a cold connection does not plan every page anew
	// (a server-wide plan-mode series found no loss on any standing shape).
	pool.ConnConfig.RuntimeParams["plan_cache_mode"] = "force_generic_plan"
	pool.ConnConfig.RuntimeParams["transaction_timeout"] = strconv.FormatInt(d.TransactionTimeout.Milliseconds(), 10)
	if d.PoolMax == 0 {
		d.PoolMax = 32
	}
	if d.PoolMin == 0 {
		d.PoolMin = 16
	}
	if d.PoolMax < 2 || d.PoolMin < 1 {
		return nil, logging.Diagnostic("db: DATABASE_POOL_MAX must be at least 2 and DATABASE_POOL_MIN at least 1")
	}
	maxConns := d.PoolMax
	if maxConns > math.MaxInt32 {
		return nil, logging.InvalidSetting("DATABASE_POOL_MAX")
	}
	pool.MaxConns = int32(maxConns)
	pool.MinConns = int32(min(d.PoolMin, maxConns)) // #nosec G115 -- positive min clamped to the checked max.
	if policy := d.retirement; policy != nil {
		pool.MaxConnLifetime = policy.lifetime
		pool.MaxConnLifetimeJitter = min(time.Hour, policy.lifetime/24)
		pool.MaxConnIdleTime = policy.idle
		// pgx disables age expiry at zero, while its idle check compares the duration directly.
		if pool.MaxConnIdleTime == 0 {
			pool.MaxConnIdleTime = math.MaxInt64
		}
	}
	return pool, nil
}

// NonInteractive is the HS256 dev/bench token strategy — env names
// shared with the old server so one bench helper serves both.
type NonInteractive struct {
	Enabled    bool
	SigningKey string
	TokenTTLS  int
}

func (n NonInteractive) validate(production bool) error {
	switch {
	case production && (n.Enabled || n.SigningKey != ""):
		return logging.Diagnostic("non-interactive login and its signing key are forbidden in production")
	case n.Enabled && len(devtoken.DecodeEncodedKey(n.SigningKey)) < 32:
		return logging.Diagnostic("non-interactive login signing key must decode to at least 32 bytes (hex/base64)")
	case n.Enabled && (n.TokenTTLS <= 0 || int64(n.TokenTTLS) > int64((1<<63-1)/time.Second)):
		return logging.Diagnostic("non-interactive login requires a positive token lifetime")
	default:
		return nil
	}
}

type Bootstrap struct {
	// DefaultFlowStates provisioned by createSpace in the creation
	// transaction.
	DefaultFlowStates []string
	StorageTargets    []BootstrapStorageTarget
	ExtraUsers        []BootstrapUser
}

// Identity is the OIDC-BFF surface — env names mirror the old
// server so the reused compose env keeps working. Disabled by default: the
// bench/dev flows boot without Hydra/Redis; `make poc-up` enables it.
type Identity struct {
	Enabled        bool
	OIDC           OIDC
	Session        Session
	Redis          Redis
	KratosAdminURL string
	// KratosPublicURL is the server-side Kratos public API (session lookup for Hydra login-accept).
	KratosPublicURL         string
	KratosSessionCookieName string
	HydraAdminURL           string
	HydraPublicInternalURL  string
	CORSAllowedOrigins      []string
	// OIDCPlaceholders resolve the deployment-varying {{name}} references in the declared OIDC client rows;
	// a row naming an unknown or empty placeholder is refused at startup.
	OIDCPlaceholders map[string]string
	// PublicBaseURL is the browser-facing origin of core.
	PublicBaseURL string
}

type OIDC struct {
	IssuerURL      string
	JWKSURL        string
	ClientID       string
	RedirectURI    string
	AudAllowList   []string
	RefreshLeewayS int
	HTTPTimeout    time.Duration
}

// Session carries the cookie/Redis-session knobs. Keys follow the
// same decode-to-≥32-bytes rule as the dev-token key.
type Session struct {
	SigningKey        string
	PreAuthSigningKey string
	CookieName        string
	CookieDomain      string
	CookieSecure      bool
	IdleTTLS          int
	AbsoluteTTLS      int
	// Guest sessions (006) use shorter lifetimes than registered ones, and a
	// guest grant has its own TTL (the credential expiry the verdict honours).
}

type Redis struct {
	Host string
	Port int
}

// Public feeds the Configuration query. Values only — no behavior.
type Public struct {
	KratosPublicBaseURL string
	Issuer              string
	Environment         string
	Domain              string
	// Locations maps the PlatformLocations field name to its URL; unset
	// fields resolve to "".
	Locations map[string]string
	Boot      PublicBoot
}

type PublicBoot struct {
	Telemetry      json.RawMessage `json:"telemetry"`
	AuthProviders  []string        `json:"authProviders"`
	Links          json.RawMessage `json:"links"`
	Geo            json.RawMessage `json:"geo"`
	Versions       json.RawMessage `json:"versions"`
	VAPIDPublicKey *string         `json:"vapidPublicKey"`
	Storage        struct {
		MaxFileSize int64 `json:"maxFileSize"`
	} `json:"storage"`
}

func loadConfig(inputs *Inputs) (*Config, error) {
	transactionTimeout, err := time.ParseDuration(inputs.Get("DB_TRANSACTION_TIMEOUT"))
	if err != nil || transactionTimeout < time.Millisecond {
		return nil, logging.Diagnostic("DB_TRANSACTION_TIMEOUT is required: a duration of at least 1ms such as 30s")
	}
	proxy, err := loadProxy(inputs)
	if err != nil {
		return nil, err
	}
	sweepInterval := inputs.Int("SWEEPER_INTERVAL_S", 60)
	if sweepInterval <= 0 || int64(sweepInterval) > int64((1<<63-1)/time.Second) {
		return nil, logging.Diagnostic("SWEEPER_INTERVAL_S must be positive seconds fitting in time.Duration")
	}
	identityEnabled := inputs.Bool("IDENTITY_ENABLED")
	oidcHTTPTimeout := inputs.Duration("OIDC_HTTP_TIMEOUT")
	// 16 connections measured faster than 40. Scale down with Core's CPU limit.
	poolMax := inputs.Int("DATABASE_POOL_MAX", 4*min(runtime.GOMAXPROCS(0), 4))
	retirement := poolRetirement{
		lifetime: inputs.Duration("DATABASE_POOL_MAX_LIFETIME"),
		idle:     inputs.Duration("DATABASE_POOL_MAX_IDLE"),
	}
	if retirement.lifetime < 0 || retirement.idle < 0 {
		return nil, logging.Diagnostic("DATABASE_POOL_MAX_LIFETIME and DATABASE_POOL_MAX_IDLE must be nonnegative durations")
	}
	c := &Config{
		Logging: inputs.Logging(),
		Proxy:   proxy,
		NATSURL: inputs.String("NATS_URL", "nats://localhost:4222"),
		Sweep:   Sweep{IntervalS: sweepInterval},
		Server: Server{
			Port:            inputs.Int("PORT", 8080),
			InternalAddress: inputs.String("CORE_INTERNAL_ADDRESS", ":8443"),
			DevMode:         inputs.Bool("DEV_MODE"),
			Production:      strings.EqualFold(inputs.Get("ENVIRONMENT"), "production"),
		},
		DB: DB{
			URL:                inputs.String("DATABASE_URL", "postgres://synapse:synapse@localhost:5432/alkemio_dev_postgres"),
			TransactionTimeout: transactionTimeout,
			PoolMax:            poolMax,
			PoolMin:            inputs.Int("DATABASE_POOL_MIN", poolMax),
			retirement:         &retirement,
		},
		NonInteractive: NonInteractive{
			Enabled:    inputs.Bool("ENABLE_NON_INTERACTIVE_LOGIN"),
			SigningKey: inputs.Get("NON_INTERACTIVE_LOGIN_SIGNING_KEY"),
			TokenTTLS:  inputs.Int("NON_INTERACTIVE_LOGIN_TOKEN_TTL_S", 14400),
		},
		Bootstrap: Bootstrap{
			DefaultFlowStates: inputs.List("DEFAULT_FLOW_STATES", []string{"Backlog", "In progress", "Review", "Done"}),
		},
		Public: Public{
			KratosPublicBaseURL: inputs.String("KRATOS_PUBLIC_BASE_URL", "http://localhost:3000/ory/kratos/public"),
			Issuer:              inputs.String("OIDC_ISSUER", "http://localhost:3000/hydra"),
			Environment:         inputs.String("ENVIRONMENT", "dev"),
			Domain:              inputs.String("PLATFORM_DOMAIN", "localhost"),
			Locations:           map[string]string{},
		},
		Identity: Identity{
			Enabled: identityEnabled,
			OIDC: OIDC{
				IssuerURL:   inputs.String("HYDRA_ISSUER_URL", "http://localhost:3000/"),
				JWKSURL:     inputs.String("HYDRA_JWKS_URL", "http://localhost:3000/.well-known/jwks.json"),
				ClientID:    inputs.String("ALKEMIO_WEB_CLIENT_ID", "alkemio-web-go"),
				RedirectURI: inputs.String("OIDC_WEB_REDIRECT_URI", "http://localhost:3000/api/auth/oidc/callback"),
				AudAllowList: inputs.List("BEARER_AUD_ALLOW_LIST",
					[]string{"alkemio-web", "synapse-client", "element-client", "ecosystem-analytics"}),
				RefreshLeewayS: inputs.Int("OIDC_REFRESH_LEEWAY_S", 30),
				HTTPTimeout:    oidcHTTPTimeout,
			},
			Session: Session{
				SigningKey:        inputs.Get("SESSION_SIGNING_KEY"),
				PreAuthSigningKey: inputs.Get("PRE_AUTH_COOKIE_SIGNING_KEY"),
				CookieName:        inputs.String("OIDC_SESSION_COOKIE_NAME", "alkemio_session"),
				CookieDomain:      inputs.Get("OIDC_SESSION_COOKIE_DOMAIN"),
				CookieSecure:      inputs.Bool("OIDC_SESSION_COOKIE_SECURE"),
				IdleTTLS:          inputs.Int("OIDC_SESSION_COOKIE_IDLE_TTL_S", 0),
				AbsoluteTTLS:      inputs.Int("OIDC_SESSION_COOKIE_ABSOLUTE_TTL_S", 0),
			},
			Redis: Redis{
				Host: inputs.String("REDIS_HOST", "localhost"),
				Port: inputs.Int("REDIS_PORT", 6379),
			},
			KratosAdminURL:          inputs.String("AUTH_ORY_KRATOS_ADMIN_BASE_URL_SERVER", "http://localhost:4434"),
			KratosPublicURL:         inputs.String("AUTH_ORY_KRATOS_PUBLIC_BASE_URL_SERVER", "http://localhost:3000/ory/kratos/public"),
			KratosSessionCookieName: inputs.String("KRATOS_SESSION_COOKIE_NAME", "ory_kratos_session"),
			HydraAdminURL:           inputs.String("HYDRA_ADMIN_URL", "http://localhost:3000/hydra/admin"),
			HydraPublicInternalURL:  inputs.String("HYDRA_PUBLIC_INTERNAL_URL", "http://localhost:4444"),
			OIDCPlaceholders: map[string]string{
				"public_origin":         inputs.String("PUBLIC_BASE_URL", "http://localhost:3000"),
				"synapse_public_url":    inputs.Get("SYNAPSE_PUBLIC_URL"),
				"synapse_client_secret": inputs.Get("SYNAPSE_OIDC_CLIENT_SECRET"),
			},
			CORSAllowedOrigins: inputs.List("CORS_ALLOWED_ORIGINS",
				[]string{"http://localhost:3000", "http://localhost:3001"}),
			PublicBaseURL: inputs.String("PUBLIC_BASE_URL", "http://localhost:3000"),
		},
	}
	if origin, configured := inputs.Lookup("ELEMENT_WEB_PUBLIC_URL"); configured {
		c.Identity.OIDCPlaceholders["element_web_origin"] = origin
	}
	c.DocumentOpen, err = loadDocumentOpen(inputs)
	if err != nil {
		return nil, err
	}
	poll := inputs.Get("IDENTITY_CAPTURE_POLL_INTERVAL")
	if poll != "" {
		c.IdentityCapture, err = parseIdentityCapture(poll)
		if err != nil {
			return nil, err
		}
	}
	return c, nil
}

func validateIdentity(c *Config) error {
	if !c.Identity.Enabled {
		return logging.Diagnostic("IDENTITY_ENABLED must be true for core BFF login")
	}
	if err := c.NonInteractive.validate(c.Server.Production); err != nil {
		return err
	}
	settings := logging.Diagnostic("validate identity settings")
	// Session cookies carry the signed sid; in production they MUST be
	// Secure, or a plaintext request leaks a replayable session. Default is
	// off (dev over http), so a production deploy must opt in explicitly.
	if c.Server.Production && !c.Identity.Session.CookieSecure {
		return settings.Annotate(logging.Diagnostic("OIDC_SESSION_COOKIE_SECURE must be true in production"))
	}
	// Identity secrets are operator-provided and must
	// decode (hex/base64) to ≥ 32 bytes — same rule as the dev-token key.
	if c.Identity.OIDC.HTTPTimeout <= 0 {
		return settings.Annotate(logging.Diagnostic("OIDC_HTTP_TIMEOUT is required: a positive duration such as 10s"))
	}
	const maxLifetimeSeconds = int64((1<<63 - 1) / time.Second)
	for _, ttl := range []struct {
		name    string
		seconds int64
	}{
		{"OIDC_SESSION_COOKIE_IDLE_TTL_S", int64(c.Identity.Session.IdleTTLS)},
		{"OIDC_SESSION_COOKIE_ABSOLUTE_TTL_S", int64(c.Identity.Session.AbsoluteTTLS)},
	} {
		if ttl.seconds <= 0 || ttl.seconds > maxLifetimeSeconds {
			return settings.Annotate(logging.Diagnostic(ttl.name + " is required: positive seconds fitting in time.Duration"))
		}
	}
	if len(devtoken.DecodeKey(c.Identity.Session.SigningKey)) < 32 {
		return settings.Annotate(logging.Diagnostic("SESSION_SIGNING_KEY must decode to at least 32 bytes (hex/base64)"))
	}
	if len(devtoken.DecodeKey(c.Identity.Session.PreAuthSigningKey)) < 32 {
		return settings.Annotate(logging.Diagnostic("PRE_AUTH_COOKIE_SIGNING_KEY must decode to at least 32 bytes (hex/base64)"))
	}
	return nil
}
