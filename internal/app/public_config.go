package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/alkem-io/server-go/internal/domain"
)

type PublicConfigRepository interface {
	LoadPublicConfig(context.Context) (ConfigDocument, error)
}

type PublicConfig struct {
	document   atomic.Pointer[ConfigDocument]
	repository PublicConfigRepository
	options    ConfigOptions
}

func NewPublicConfig(ctx context.Context, repository PublicConfigRepository, options ConfigOptions) (*PublicConfig, error) {
	s := &PublicConfig{repository: repository, options: options}
	if err := s.Refresh(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *PublicConfig) Refresh(ctx context.Context) error {
	doc, err := loadPublicConfig(ctx, s.repository, s.options)
	s.document.Store(doc)
	return err
}

func loadPublicConfig(ctx context.Context, repository PublicConfigRepository, options ConfigOptions) (*ConfigDocument, error) {
	document, err := repository.LoadPublicConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load public configuration: %w", err)
	}
	applyPublicConfigOptions(&document, options)
	var features struct {
		Landing bool `json:"landing-page"`
	}
	if err := json.Unmarshal(document.Features, &features); err != nil {
		return nil, err
	}
	if features.Landing {
		var links []ConfigLink
		if err := json.Unmarshal(document.Links, &links); err != nil {
			return nil, err
		}
		found := false
		for _, link := range links {
			found = found || link.Key == "landing"
		}
		if !found {
			return nil, fmt.Errorf("landing-page requires its authored landing URL: %w", domain.ErrUnavailable)
		}
	}
	if err := validatePublicConfigSources(&document); err != nil {
		return nil, err
	}
	if err := requiredConfigStrings("authProviders", options.AuthProviders); err != nil {
		return nil, err
	}
	if err := requiredConfigStrings("iframeAllowlist", document.IframeAllowlist); err != nil {
		return nil, err
	}
	return &document, nil
}

// Config returns the latest complete configuration snapshot.
func (s *PublicConfig) Config(context.Context) (*ConfigDocument, error) {
	if doc := s.document.Load(); doc != nil {
		return doc, nil
	}
	return nil, domain.ErrUnavailable
}

func (s *PublicConfig) BlocksNotificationEmail(ctx context.Context, address string) (bool, error) {
	doc, err := s.Config(ctx)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(doc.NotificationEmailBlacklist, func(entry string) bool { return strings.EqualFold(entry, address) }), nil
}

func applyPublicConfigOptions(document *ConfigDocument, options ConfigOptions) {
	document.Authentication = options.Authentication
	document.Matrix = options.Matrix
	document.VAPIDPublicKey = options.VAPIDPublicKey
	document.Telemetry = options.Telemetry
	document.AuthProviders = options.AuthProviders
	document.Links = options.Links
	document.Geo = options.Geo
	document.Versions = options.Versions
}
