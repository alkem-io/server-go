package config

import (
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/alkem-io/server-go/internal/logging"
)

type Inbox struct {
	Days int32 `yaml:"days"`
	Cap  int32 `yaml:"cap"`
}

func DefaultInbox() Inbox { return Inbox{Days: 90, Cap: 100} }

type CorePolicy struct {
	Shared    Shared
	Inbox     Inbox
	Public    PublicPolicy
	Documents DocumentPolicy
	Matrix    MatrixPolicy
	Identity  IdentityPolicy
}

type DocumentPolicy struct {
	VersionsKeep int64 `yaml:"versions_keep"`
}

type MatrixPolicy struct {
	Session struct {
		MaxDevices int64         `yaml:"max_devices"`
		DeviceIdle time.Duration `yaml:"device_idle"`
	} `yaml:"session"`
	TypingTimeoutMax      time.Duration `yaml:"typing_timeout_max"`
	MentionableActorKinds []string      `yaml:"mentionable_actor_kinds"`
}

type IdentityPolicy struct {
	OIDCProviders    []string      `yaml:"-"`
	SessionFreshness time.Duration `yaml:"session_freshness"`
	GuestSession     struct {
		Idle     time.Duration `yaml:"idle"`
		Absolute time.Duration `yaml:"absolute"`
	} `yaml:"guest_session"`
}

type PublicPolicy struct {
	Languages        []string        `yaml:"languages"`
	DefaultLanguage  string          `yaml:"default_language"`
	Features         map[string]bool `yaml:"features"`
	VideoCallBaseURL string          `yaml:"video_call_base_url"`
}

type publicLink struct {
	Key string `yaml:"key" json:"key"`
	URL string `yaml:"url" json:"url"`
}

type publicYAML struct {
	PublicPolicy  `yaml:",inline" json:"-"`
	AuthProviders []string     `yaml:"auth_providers" json:"authProviders"`
	Links         []publicLink `yaml:"links" json:"links"`
	Geo           *struct {
		Enabled  *bool  `yaml:"enabled" json:"enabled,omitempty"`
		Endpoint string `yaml:"endpoint" json:"endpoint,omitempty"`
	} `yaml:"geo" json:"geo"`
	Versions  *publicVersions `yaml:"versions" json:"versions"`
	Telemetry *struct {
		Environment string `yaml:"environment" json:"environment,omitempty"`
		APM         *struct {
			Endpoint   string `yaml:"endpoint" json:"endpoint,omitempty"`
			RUMEnabled *bool  `yaml:"rum_enabled" json:"rumEnabled,omitempty"`
		} `yaml:"apm" json:"apm,omitempty"`
		Sentry *struct {
			Enabled     *bool  `yaml:"enabled" json:"enabled,omitempty"`
			SubmitPII   *bool  `yaml:"submit_pii" json:"submitPII,omitempty"`
			Endpoint    string `yaml:"endpoint" json:"endpoint,omitempty"`
			Environment string `yaml:"environment" json:"environment,omitempty"`
		} `yaml:"sentry" json:"sentry,omitempty"`
	} `yaml:"telemetry" json:"telemetry"`
	VAPIDPublicKey *string `yaml:"vapid_public_key" json:"vapidPublicKey"`
	Storage        struct {
		MaxFileSize int64 `yaml:"max_file_size" json:"maxFileSize"`
	} `yaml:"storage" json:"storage"`
}

type notificationPolicy struct {
	Inbox                   Inbox `yaml:"inbox"`
	OrganizationInvitations struct {
		SupportEmail string `yaml:"support_email"`
	} `yaml:"organization_invitations"`
}

func (i *Inputs) notificationPolicy() (notificationPolicy, error) {
	settings := notificationPolicy{Inbox: DefaultInbox()}
	i.YAML("notifications", &settings)
	if i.err != nil {
		return notificationPolicy{}, i.err
	}
	if settings.Inbox.Days <= 0 || settings.Inbox.Cap <= 0 {
		return notificationPolicy{}, logging.Diagnostic("core.notifications.inbox days and cap must be positive")
	}
	return settings, nil
}

func (i *Inputs) Inbox() (Inbox, error) {
	policy, err := i.notificationPolicy()
	return policy.Inbox, err
}

func defaultPublicPolicy() PublicPolicy {
	return PublicPolicy{
		Languages: []string{"en", "nl", "es", "bg", "de", "fr"}, DefaultLanguage: "en",
		VideoCallBaseURL: "https://meet.jit.si/",
		Features: map[string]bool{
			"communications": true, "communications-discussions": true, "subscriptions": true,
			"notifications": true, "whiteboards": true, "memo": true, "guidance-engine": true, "landing-page": false,
			"lazy-loading":   false, // off unless a deployment enables it
			"hub-subdomains": false,
		},
	}
}

func DefaultCorePolicy() CorePolicy {
	var policy CorePolicy
	policy.Shared = defaultShared()
	policy.Inbox = DefaultInbox()
	policy.Public = defaultPublicPolicy()
	policy.Documents = DocumentPolicy{VersionsKeep: 20}
	policy.Matrix.Session.MaxDevices = 30
	policy.Matrix.Session.DeviceIdle = 72 * time.Hour
	policy.Matrix.TypingTimeoutMax = 120 * time.Second
	policy.Matrix.MentionableActorKinds = []string{"user", "organization", "virtual_contributor", "guest"}
	policy.Identity.SessionFreshness = 15 * time.Minute
	policy.Identity.GuestSession.Idle = 24 * time.Hour
	policy.Identity.GuestSession.Absolute = 7 * 24 * time.Hour
	return policy
}

func loadCorePolicy(inputs *Inputs, cfg *Config) error {
	cfg.Policy = DefaultCorePolicy()
	policy := &cfg.Policy
	policy.Shared = inputs.Shared
	notifications, err := inputs.notificationPolicy()
	if err != nil {
		return err
	}
	policy.Inbox = notifications.Inbox
	cfg.Notifications.SupportEmail = strings.TrimSpace(inputs.String("NOTIFICATIONS_ORGANIZATION_INVITATION_SUPPORT_EMAIL",
		notifications.OrganizationInvitations.SupportEmail))
	inputs.YAML("documents", &policy.Documents)
	inputs.YAML("matrix", &policy.Matrix)
	inputs.YAML("identity", &policy.Identity)
	const providerList = "KRATOS_OIDC_ENABLED_PROVIDERS"
	if _, set := inputs.Lookup(providerList); !set {
		inputs.invalid(providerList, "must be set (empty enables no providers)")
	}
	policy.Identity.OIDCProviders = inputs.List(providerList, nil)
	public := publicYAML{PublicPolicy: policy.Public}
	inputs.YAML("public", &public)
	if inputs.err != nil {
		return inputs.err
	}
	policy.Public = public.PublicPolicy
	if err := validateCorePolicy(*policy); err != nil {
		return err
	}
	if err := public.apply(inputs.Get("PUBLIC_CONFIG"), cfg.Identity.PublicBaseURL); err != nil {
		return err
	}
	if Version != "" && (public.Versions == nil || public.Versions.Server == "") {
		public.Versions = &publicVersions{Server: strings.TrimPrefix(Version, "v")} // the client shows "v" + the number
	}
	boot := &cfg.Public.Boot
	boot.AuthProviders, boot.VAPIDPublicKey = public.AuthProviders, public.VAPIDPublicKey
	boot.Storage.MaxFileSize = public.Storage.MaxFileSize
	for _, field := range []struct {
		value any
		dest  *json.RawMessage
	}{
		{public.Links, &boot.Links}, {public.Geo, &boot.Geo}, {public.Versions, &boot.Versions}, {public.Telemetry, &boot.Telemetry},
	} {
		value, err := json.Marshal(field.value)
		if err != nil {
			return err
		}
		if string(value) != "null" {
			*field.dest = value
		}
	}
	return nil
}

// Version is the server release the build stamps in (-ldflags -X), a release tag such as v1.2.3; a configured
// versions.server overrides it.
var Version string

type publicVersions struct {
	Server string `yaml:"server" json:"server,omitempty"`
}

func (p *publicYAML) apply(raw, origin string) error {
	// The root development file refers to the same origin even when the gateway port is overridden.
	origin = strings.TrimRight(origin, "/")
	for index, link := range p.Links {
		if suffix, ok := strings.CutPrefix(link.URL, "${PUBLIC_BASE_URL}"); ok {
			p.Links[index].URL = origin + suffix
		}
	}
	if p.Geo != nil {
		if suffix, ok := strings.CutPrefix(p.Geo.Endpoint, "${PUBLIC_BASE_URL}"); ok {
			p.Geo.Endpoint = origin + suffix
		}
	}
	if raw != "" {
		if !strings.HasPrefix(strings.TrimSpace(raw), "{") {
			return logging.Diagnostic("PUBLIC_CONFIG must contain one JSON object")
		}
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(p); err != nil {
			return logging.Diagnostic("PUBLIC_CONFIG").Wrap(err)
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			return logging.Diagnostic("PUBLIC_CONFIG must contain one JSON object")
		}
	}
	return p.validateObjects()
}

func (p *publicYAML) validateObjects() error {
	if p.Geo != nil && p.Geo.Enabled == nil {
		return logging.Diagnostic("core.public.geo.enabled is required")
	}
	if t := p.Telemetry; t != nil {
		if t.APM != nil && t.APM.RUMEnabled == nil {
			return logging.Diagnostic("core.public.telemetry.apm requires rumEnabled")
		}
		if t.Sentry != nil && (t.Sentry.Enabled == nil || t.Sentry.SubmitPII == nil) {
			return logging.Diagnostic("core.public.telemetry.sentry requires enabled and submitPII")
		}
	}
	return nil
}

func (p PublicPolicy) validate() error {
	supported := defaultPublicPolicy()
	if len(p.Languages) == 0 || !slices.Contains(supported.Languages, p.DefaultLanguage) {
		return logging.Diagnostic("core.public must specify supported languages and a default language")
	}
	for n, language := range p.Languages {
		if !slices.Contains(supported.Languages, language) || slices.Contains(p.Languages[:n], language) {
			return logging.Diagnostic("core.public.languages must list distinct supported languages")
		}
	}
	for key := range p.Features {
		if _, known := supported.Features[key]; !known {
			return logging.Diagnostic("core.public.features contains an unknown feature").Annotate(errors.New("core.public.features contains an unknown feature: " + key))
		}
	}
	video, err := url.Parse(p.VideoCallBaseURL)
	if err != nil || video.Hostname() == "" || video.User != nil || !slices.Contains([]string{"http", "https"}, video.Scheme) || !strings.HasSuffix(p.VideoCallBaseURL, "/") || video.RawQuery != "" || video.Fragment != "" {
		return logging.Diagnostic("core.public.video_call_base_url must be an absolute HTTP URL ending in /")
	}
	return nil
}

func validateCorePolicy(p CorePolicy) error {
	if err := p.Public.validate(); err != nil {
		return err
	}
	if p.Documents.VersionsKeep <= 0 {
		return logging.Diagnostic("core.documents.versions_keep must be positive")
	}
	if p.Matrix.Session.MaxDevices <= 0 || p.Matrix.TypingTimeoutMax < time.Millisecond || p.Matrix.Session.DeviceIdle < time.Second || p.Matrix.Session.DeviceIdle%time.Second != 0 {
		return logging.Diagnostic("core.matrix requires positive session limits and typing_timeout_max")
	}
	for _, duration := range []time.Duration{p.Identity.SessionFreshness, p.Identity.GuestSession.Idle, p.Identity.GuestSession.Absolute} {
		if duration < time.Second || duration%time.Second != 0 {
			return logging.Diagnostic("core.identity session durations must be positive whole seconds")
		}
	}
	return nil
}
