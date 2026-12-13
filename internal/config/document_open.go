package config

import (
	"crypto/ed25519"
	"net/url"
	"strings"
	"time"

	"github.com/alkem-io/server-go/internal/logging"
)

// DocumentOpen configures openDocument and Document.saveServiceAvailable: FILE_INTERNAL_URL is the file
// container's internal h2c origin, where the moved wopi-service issues WOPI tokens and answers its health;
// Collab is core's collab session minting. Each is optional; an unconfigured one answers
// UNAVAILABLE on use. COLLAB_EDIT_URL is the private h2c origin for whiteboard operations, memo initialization and first previews.
type DocumentOpen struct {
	FileInternalURL string
	CollabEditURL   string
	Collab          *CollabSessions
}

type CollabSessions struct {
	PublicBase string
	TTL        time.Duration
	KeyID      string
	PrivateKey ed25519.PrivateKey
}

func loadDocumentOpen(inputs *Inputs) (DocumentOpen, error) {
	var result DocumentOpen
	var err error
	if result.FileInternalURL, err = internalOrigin("FILE_INTERNAL_URL", inputs.Get("FILE_INTERNAL_URL")); err != nil {
		return result, err
	}
	if result.CollabEditURL, err = internalOrigin("COLLAB_EDIT_URL", inputs.Get("COLLAB_EDIT_URL")); err != nil {
		return result, err
	}
	base := inputs.Get("COLLAB_PUBLIC_BASE_URL")
	ttl := inputs.Get("COLLAB_SESSION_TTL")
	keyID := inputs.Get("COLLAB_SESSION_KEY_ID")
	if base == "" {
		return result, nil
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" || parsed.Scheme != "https" && parsed.Scheme != "http" {
		return result, logging.Diagnostic("COLLAB_PUBLIC_BASE_URL must be an absolute HTTP URL")
	}
	collab := &CollabSessions{PublicBase: base}
	if collab.TTL, err = parseSessionDuration("COLLAB_SESSION_TTL", ttl); err != nil {
		return result, err
	}
	if collab.KeyID, collab.PrivateKey, err = fileSigningKey("COLLAB_SESSION_KEY_ID", "COLLAB_SESSION_SIGNING_KEY", keyID); err != nil {
		return result, err
	}
	result.Collab = collab
	return result, nil
}

// ValidatePublicOrigin checks the browser address used to identify managed file URLs.
func ValidatePublicOrigin(value string) error {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" || strings.Trim(parsed.Path, "/") != "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return logging.Diagnostic("PUBLIC_BASE_URL must be an absolute HTTP origin")
	}
	return nil
}

func internalOrigin(key, origin string) (string, error) {
	if origin == "" {
		return "", nil
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "http" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" || strings.Trim(parsed.Path, "/") != "" {
		return "", logging.Diagnostic(key + " must be an in-cluster http origin")
	}
	return strings.TrimRight(origin, "/"), nil
}
