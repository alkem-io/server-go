package config

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/alkem-io/server-go/internal/logging"
)

type OIDCService struct {
	Address, Issuer, ClientID, PlatformBaseURL, BrowserBaseURL       string
	HydraAdminURL, KratosAdminURL, KratosPublicURL, KratosBrowserURL string
	SessionCookie                                                    string
	Maintenance                                                      bool
	ReadinessTimeout, RetryAfter                                     time.Duration
	Database                                                         DB
	Placeholders                                                     map[string]string
	Logging                                                          logging.Settings
	Proxy                                                            Proxy
}

func LoadOIDCService() (OIDCService, error) {
	inputs, err := OpenInputs("core")
	if err != nil {
		return OIDCService{}, err
	}
	platform := strings.TrimRight(inputs.Get("PUBLIC_BASE_URL"), "/")
	issuer := inputs.Get("HYDRA_ISSUER_URL")
	cfg := OIDCService{
		Address: inputs.String("OIDC_SERVICE_ADDRESS", ":8080"), Issuer: issuer,
		ClientID:        inputs.String("ALKEMIO_WEB_CLIENT_ID", "alkemio-web-go"),
		PlatformBaseURL: platform, BrowserBaseURL: strings.TrimRight(inputs.String("OIDC_BROWSER_BASE_URL", issuer), "/"),
		HydraAdminURL:    inputs.Get("HYDRA_ADMIN_URL"),
		KratosAdminURL:   inputs.Get("AUTH_ORY_KRATOS_ADMIN_BASE_URL_SERVER"),
		KratosPublicURL:  inputs.Get("AUTH_ORY_KRATOS_PUBLIC_BASE_URL_SERVER"),
		KratosBrowserURL: strings.TrimRight(inputs.Get("KRATOS_PUBLIC_BASE_URL"), "/"),
		SessionCookie:    inputs.String("KRATOS_SESSION_COOKIE_NAME", "ory_kratos_session"),
		Maintenance:      inputs.Bool("OIDC_MAINTENANCE_MODE"),
		RetryAfter:       time.Duration(inputs.Int("OIDC_MAINTENANCE_RETRY", 0)) * time.Second,
		ReadinessTimeout: inputs.Duration("OIDC_READINESS_TIMEOUT"),
		Database: DB{URL: inputs.Get("DATABASE_URL"), TransactionTimeout: inputs.Duration("DB_TRANSACTION_TIMEOUT"),
			PoolMax: inputs.Int("DATABASE_POOL_MAX", 8), PoolMin: inputs.Int("DATABASE_POOL_MIN", 0)},
		Placeholders: oidcPlaceholders(inputs), Logging: inputs.Logging(),
	}
	cfg.Proxy, err = loadProxy(inputs)
	if err != nil {
		return OIDCService{}, err
	}
	if err := cfg.validate(); err != nil {
		return OIDCService{}, err
	}
	return cfg, inputs.Err()
}

func (cfg OIDCService) validate() error {
	for _, resource := range []struct{ name, raw string }{
		{"PUBLIC_BASE_URL", cfg.PlatformBaseURL}, {"HYDRA_ISSUER_URL", cfg.Issuer},
		{"OIDC_BROWSER_BASE_URL", cfg.BrowserBaseURL}, {"HYDRA_ADMIN_URL", cfg.HydraAdminURL},
		{"AUTH_ORY_KRATOS_ADMIN_BASE_URL_SERVER", cfg.KratosAdminURL}, {"AUTH_ORY_KRATOS_PUBLIC_BASE_URL_SERVER", cfg.KratosPublicURL},
		{"KRATOS_PUBLIC_BASE_URL", cfg.KratosBrowserURL},
	} {
		u, err := url.Parse(resource.raw)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil ||
			u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("%s must be an absolute HTTP(S) URL", resource.name)
		}
	}
	if cfg.Database.URL == "" || cfg.Database.TransactionTimeout < time.Millisecond {
		return fmt.Errorf("OIDC requires DATABASE_URL and a positive DB_TRANSACTION_TIMEOUT")
	}
	if cfg.RetryAfter < 0 || cfg.ReadinessTimeout < 0 {
		return fmt.Errorf("OIDC timeouts must be nonnegative")
	}
	return nil
}

func oidcPlaceholders(inputs *Inputs) map[string]string {
	placeholders := map[string]string{
		"public_origin":         inputs.String("PUBLIC_BASE_URL", "http://localhost:3000"),
		"synapse_public_url":    inputs.Get("SYNAPSE_PUBLIC_URL"),
		"synapse_client_secret": inputs.Get("SYNAPSE_OIDC_CLIENT_SECRET"),
	}
	if origin, configured := inputs.Lookup("ELEMENT_WEB_PUBLIC_URL"); configured {
		placeholders["element_web_origin"] = origin
	}
	return placeholders
}
