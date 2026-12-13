package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// OIDCClients reads the declared OIDC client rows, resolving their {{placeholder}} strings from deployment config;
// it satisfies app.OIDCClients (structural, wired in cmd/core).
func (s *Store) OIDCClients(placeholders map[string]string) *OIDCClientRepo {
	return &OIDCClientRepo{s: s, values: placeholders}
}

type OIDCClientRepo struct {
	s      *Store
	values map[string]string
}

type oidcDeclaration struct {
	PolicyRef       string          `json:"policy_ref"`
	Admission       string          `json:"admission"`
	ApplicationType string          `json:"application_type"`
	Client          app.HydraClient `json:"client"`
	ConsentRef      string          `json:"consent_ref"`
	Claims          []string        `json:"claims"`
}

type oidcConsent struct {
	Scopes        []string `json:"scopes"`
	DevicePrefix  string   `json:"device_prefix"`
	DevicePattern string   `json:"device_pattern"`
	DeviceRefused string   `json:"device_refused"`
	ActAsPrefix   string   `json:"act_as_prefix"`
	Extra         []string `json:"extra"`
}

var placeholder = regexp.MustCompile(`\{\{([a-z_]+)\}\}`)

// OIDCClients expands the installed client declarations with deployment values.
func (r *OIDCClientRepo) OIDCClients(ctx context.Context) ([]app.OIDCClientRow, error) {
	rows, err := unboundQueries(r.s.source).OIDCClientDeclarations(ctx)
	if err != nil {
		return nil, fmt.Errorf("oidc client declarations: %w", err)
	}
	out := make([]app.OIDCClientRow, 0, len(rows))
	for _, row := range rows {
		if !r.configured(row.Name) {
			continue
		}
		decoded, err := r.client(row)
		if err != nil {
			return nil, err
		}
		out = append(out, *decoded)
	}
	return out, nil
}

func (r *OIDCClientRepo) OIDCClient(ctx context.Context, clientID string) (*app.OIDCClientRow, error) {
	rows, err := unboundQueries(r.s.source).OIDCClientDeclarations(ctx)
	if err != nil {
		return nil, fmt.Errorf("oidc client declarations: %w", err)
	}
	for _, row := range rows {
		if row.Name == clientID && r.configured(row.Name) {
			return r.client(row)
		}
	}
	return nil, domain.ErrNotFound
}

func (r *OIDCClientRepo) configured(name string) bool {
	switch name {
	case "element-web":
		_, configured := r.values["element_web_origin"]
		return configured
	case "ecosystem-analytics":
		return r.values["ecosystem_analytics_client_secret"] != ""
	default:
		return true
	}
}

func (r *OIDCClientRepo) client(row sqlc.OIDCClientDeclarationsRow) (*app.OIDCClientRow, error) {
	d, err := r.decode(row.Options)
	if err != nil {
		return nil, fmt.Errorf("oidc client %s: %w", row.Name, err)
	}
	rule, err := r.consentRule(d.ConsentRef, row.Consent)
	if err != nil {
		return nil, fmt.Errorf("oidc client %s: %w", row.Name, err)
	}
	d.Client.ClientID = row.Name
	return &app.OIDCClientRow{
		PolicyRef: d.PolicyRef, Broker: d.Admission == "broker", ApplicationType: d.ApplicationType, Client: d.Client,
		Consent: rule, Claims: d.Claims,
	}, nil
}

func (r *OIDCClientRepo) consentRule(ref string, raw []byte) (app.ConsentRule, error) {
	if raw == nil {
		return app.ConsentRule{}, fmt.Errorf("consent_ref %q not declared: %w", ref, domain.ErrInvalid)
	}
	var c oidcConsent
	if err := json.Unmarshal(raw, &c); err != nil {
		return app.ConsentRule{}, err
	}
	rule := app.ConsentRule{Scopes: c.Scopes, DevicePrefix: c.DevicePrefix, DeviceRefused: c.DeviceRefused, ActAsPrefix: c.ActAsPrefix, Extra: c.Extra}
	if c.DevicePrefix == "" {
		return rule, nil
	}
	pattern, err := regexp.Compile(c.DevicePattern)
	if err != nil {
		return app.ConsentRule{}, fmt.Errorf("consent %q device_pattern: %w: %w", ref, domain.ErrInvalid, err)
	}
	rule.DevicePattern = pattern
	return rule, nil
}

func (r *OIDCClientRepo) decode(raw []byte) (*oidcDeclaration, error) {
	var d oidcDeclaration
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, err
	}
	if err := r.expand(&d.Client, len(placeholder.FindAll(raw, -1))); err != nil {
		return nil, err
	}
	return &d, nil
}

// expand resolves the client's placeholders; an unknown or empty value, or a placeholder anywhere else in the row
// (want counts the row's placeholders), fails closed.
func (r *OIDCClientRepo) expand(c *app.HydraClient, want int) error {
	var err error
	seen := 0
	sub := func(v *string) {
		*v = placeholder.ReplaceAllStringFunc(*v, func(m string) string {
			seen++
			name := placeholder.FindStringSubmatch(m)[1]
			if r.values[name] == "" && err == nil {
				err = fmt.Errorf("placeholder %q has no value: %w", name, domain.ErrInvalid)
			}
			return r.values[name]
		})
	}
	for _, v := range []*string{&c.ClientName, &c.ClientSecret, &c.Scope, &c.ClientURI, &c.LogoURI, &c.TosURI, &c.PolicyURI} {
		sub(v)
	}
	for _, list := range [][]string{c.RedirectURIs, c.PostLogoutRedirectURIs, c.Audience} {
		for i := range list {
			sub(&list[i])
		}
	}
	if err == nil && seen != want {
		err = fmt.Errorf("placeholder outside the client's name, secret, scope, URIs or audience: %w", domain.ErrInvalid)
	}
	return err
}
