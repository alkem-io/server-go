package app

import (
	"context"
	"fmt"
	"slices"
)

// matrixMetadataKeys are the issuer metadata fields Matrix clients read (MSC2965; cs-subset §2), passed through as the
// issuer publishes them, never invented.
var matrixMetadataKeys = []string{"issuer", "authorization_endpoint", "token_endpoint", "revocation_endpoint", "jwks_uri",
	"response_types_supported", "response_modes_supported", "grant_types_supported", "code_challenge_methods_supported",
	"token_endpoint_auth_methods_supported", "scopes_supported", "prompt_values_supported", "account_management_uri"}

// matrixMetadataRequires is what the pinned SDK validator needs (cs-subset §2, metadata amendment).
var matrixMetadataRequires = map[string][]string{
	"response_types_supported":         {"code"},
	"response_modes_supported":         {"query", "fragment"},
	"grant_types_supported":            {"authorization_code", "refresh_token"},
	"code_challenge_methods_supported": {"S256"},
}

// AuthMetadata is the Matrix OAuth discovery document: the configured issuer's own metadata, verified, plus core's
// registration broker as registration_endpoint (Hydra publishes none, probe §1; the SDK requires one). An issuer that
// is not the configured one, or that lacks a required capability or endpoint, fails closed.
func (s *OIDCProvider) AuthMetadata(ctx context.Context) (map[string]any, error) {
	doc, err := s.Hydra.Discovery(ctx)
	if err != nil {
		return nil, fmt.Errorf("issuer metadata: %w", err)
	}
	if doc["issuer"] != s.Issuer {
		return nil, fmt.Errorf("issuer metadata: issuer %v is not the configured %q", doc["issuer"], s.Issuer)
	}
	for _, key := range []string{"authorization_endpoint", "token_endpoint", "revocation_endpoint"} {
		if v, _ := doc[key].(string); v == "" {
			return nil, fmt.Errorf("issuer metadata: %s missing", key)
		}
	}
	for key, need := range matrixMetadataRequires {
		if !publishes(doc[key], need) {
			return nil, fmt.Errorf("issuer metadata: %s lacks %v", key, need)
		}
	}
	out := map[string]any{"registration_endpoint": s.RegisterURL}
	for _, key := range matrixMetadataKeys {
		if v, ok := doc[key]; ok {
			out[key] = v
		}
	}
	return out, nil
}

func publishes(list any, need []string) bool {
	raw, _ := list.([]any)
	have := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			have = append(have, s)
		}
	}
	return !slices.ContainsFunc(need, func(n string) bool { return !slices.Contains(have, n) })
}
