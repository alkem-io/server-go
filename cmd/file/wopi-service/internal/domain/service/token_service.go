// Package service implements domain use cases for the WOPI service.
package service

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/port"
)

const defaultTokenTTL = 8 * time.Hour

// Sentinels classifying genuine token-issuance failures for the token_issuance
// health signal. They wrap the underlying error (multi-%w) so the handler can
// map each to a stable outcome via errors.Is without string-matching. Status
// codes are unchanged — both still fall to the handler's 500 default branch.
var (
	ErrDocumentLookup = errors.New("document metadata lookup failed")
	ErrTokenPersist   = errors.New("token persistence failed")
)

// TokenService handles WOPI access token generation, validation, and issuance.
type TokenService struct {
	tokenRepo    port.TokenRepository
	fileSvc      port.FileService
	authSvc      port.AuthService
	discoverySvc *DiscoveryService
	secret       string
	baseURL      string // Browser-facing URL (editor iframe src)
	callbackURL  string // Collabora server-side callback URL (WOPISrc)
	logger       *zap.Logger

	// Core answers the re-check of a stored token. New sets it to the same port; wopi.New sets the one from
	// before TokenIssueAuth, whose stated editor mode would answer without asking Core.
	Core port.AuthService
}

// NewTokenService creates a new TokenService.
func NewTokenService(
	tokenRepo port.TokenRepository,
	fileSvc port.FileService,
	authSvc port.AuthService,
	discoverySvc *DiscoveryService,
	secret string,
	baseURL string,
	callbackURL string,
	logger *zap.Logger,
) *TokenService {
	return &TokenService{
		tokenRepo:    tokenRepo,
		fileSvc:      fileSvc,
		authSvc:      authSvc,
		Core:         authSvc,
		discoverySvc: discoverySvc,
		secret:       secret,
		baseURL:      strings.TrimSuffix(baseURL, "/"),
		callbackURL:  strings.TrimSuffix(callbackURL, "/"),
		logger:       logger,
	}
}

// TokenIssuanceResult holds the response for a token issuance request.
type TokenIssuanceResult struct {
	AccessToken string
	TTL         int64  // UNIX timestamp in milliseconds
	WOPISrc     string // Full WOPI file URL
	EditorURL   string // Ready-to-use Collabora editor URL
}

// IssueToken authenticates and authorizes an actor, then creates a WOPI access token.
// lang is the actor's preferred UI locale (e.g. "en", "bg"); empty means no
// preference, and Collabora falls back to its own browser-locale detection.
func (s *TokenService) IssueToken(ctx context.Context, actorID, actorName, documentID, lang string) (*TokenIssuanceResult, error) {
	doc, err := s.fileSvc.FindByID(ctx, documentID)
	if err != nil {
		return nil, fmt.Errorf("lookup document: %w: %w", ErrDocumentLookup, err)
	}
	if doc == nil {
		return nil, ErrDocumentNotFound
	}

	// Check read permission
	readResult, err := s.authSvc.CheckPrivilege(ctx, actorID, "read", doc.AuthorizationPolicyID)
	if err != nil {
		return nil, fmt.Errorf("check read privilege: %w", err)
	}
	if !readResult.Allowed {
		return nil, ErrNotAuthorized
	}

	// Check write permission (optional — determines token permissions)
	permissions, privilege := "read", "read"
	if doc.MimeType == model.MimeTypePDF {
		// PDF is forced read-only regardless of the actor's actual privilege.
		// Annotating a PDF and letting Collabora save it corrupts the document —
		// its background-save Kit process disconnects mid-save and Collabora
		// forces an incomplete save rather than blocking it (confirmed via
		// coolwsd logs: "CanSave::NoKit" / "Data loss detected... Quarantine is
		// disabled", reproduced on both CODE 24.04.12.2.1 and 26.04.2.4.1).
		// Read-only means Collabora's CheckFileInfo reports UserCanWrite=false,
		// so it never offers the save path that triggers the bug. Revisit once
		// Collabora resolves this upstream.
		s.logger.Debug("PDF token forced read-only pending upstream Collabora fix",
			zap.String("documentId", documentID))
	} else {
		writeResult, err := s.authSvc.CheckPrivilege(ctx, actorID, "update-content", doc.AuthorizationPolicyID)
		if err != nil {
			s.logger.Warn("failed to check write privilege, defaulting to read-only",
				zap.Error(err), zap.String("actorId", actorID))
		} else if writeResult.Allowed {
			permissions, privilege = "read,write", "update-content"
		}
	}

	// Generate token
	token, err := generateURLSafeToken()
	if err != nil {
		return nil, fmt.Errorf("generate token: %w", err)
	}

	now := time.Now()
	expiresAt := now.Add(defaultTokenTTL)
	wopiSrc := fmt.Sprintf("%s/wopi/files/%s", s.callbackURL, documentID)
	ttlMs := expiresAt.UnixMilli()

	// Resolve editor URL BEFORE persisting token/session to avoid orphaned
	// rows if the MIME type is unsupported or discovery is unavailable.
	canWrite := permissions == "read,write"
	editorURL, err := s.resolveEditorURL(ctx, doc.MimeType, wopiSrc, token, ttlMs, canWrite, lang)
	if err != nil {
		return nil, fmt.Errorf("resolve editor URL: %w", err)
	}

	accessToken := &model.AccessToken{
		ID:          uuid.New(),
		Token:       token,
		FileID:      documentID,
		ActorID:     actorID,
		ActorName:   actorName,
		Permissions: permissions,
		ExpiresAt:   expiresAt,
		CreatedAt:   now,
	}

	if err := s.tokenRepo.Create(ctx, accessToken); err != nil {
		return nil, fmt.Errorf("store token: %w: %w", ErrTokenPersist, err)
	}

	// An access change rechecks only the tokens stored when it runs. Read the strongest granted privilege again
	// now that the token is stored, so a revocation committed since the first check does not keep it.
	recheck, err := s.Core.CheckPrivilege(ctx, actorID, privilege, doc.AuthorizationPolicyID)
	if err != nil || !recheck.Allowed {
		if delErr := s.tokenRepo.DeleteByID(context.WithoutCancel(ctx), accessToken.ID.String()); delErr != nil {
			s.logger.Warn("failed to delete a token whose access changed during issuance", zap.Error(delErr), zap.String("documentId", documentID))
		}
		if err != nil {
			return nil, fmt.Errorf("recheck %s privilege: %w", privilege, err)
		}
		return nil, ErrNotAuthorized
	}

	return &TokenIssuanceResult{
		AccessToken: token,
		TTL:         ttlMs,
		WOPISrc:     wopiSrc,
		EditorURL:   editorURL,
	}, nil
}

// resolveEditorURL builds the Collabora editor URL for a document.
// Ensures discovery cache is warm before looking up the editor action.
func (s *TokenService) resolveEditorURL(ctx context.Context, mimeType, wopiSrc, accessToken string, ttlMs int64, canWrite bool, lang string) (string, error) {
	if s.discoverySvc == nil {
		return "", ErrNoDiscoveryData
	}

	// Ensure discovery cache is populated (lazy fetch on first call, cached 12h)
	if _, err := s.discoverySvc.GetDiscovery(ctx); err != nil {
		return "", err
	}

	ext, err := model.ExtensionForMIME(mimeType)
	if err != nil {
		return "", err
	}

	action, err := s.discoverySvc.FindActionByExtension(ext, canWrite)
	if err != nil {
		return "", err
	}

	return buildEditorURL(action.URLSrc, s.baseURL, wopiSrc, accessToken, lang, ttlMs)
}

// buildEditorURL constructs the final editor URL by replacing the Collabora
// internal host with WOPI_BASE_URL and appending WOPI parameters. lang, when
// non-empty, is appended as Collabora's own `lang` query parameter so the
// editor's UI matches the actor's Alkemio profile language instead of
// falling back to the browser's Accept-Language detection.
func buildEditorURL(urlSrc, baseURL, wopiSrc, accessToken, lang string, ttlMs int64) (string, error) {
	parsed, err := url.Parse(urlSrc)
	if err != nil {
		return "", fmt.Errorf("malformed discovery urlsrc %q: %w", urlSrc, err)
	}

	editorPath := parsed.Path
	if parsed.RawQuery != "" {
		editorPath += "?" + parsed.RawQuery
	}

	// Strip WOPI template placeholders: <name=VALUE&> or <name&>
	editorPath = stripWOPIPlaceholders(editorPath)

	// Build final URL
	sep := "?"
	if strings.Contains(editorPath, "?") {
		sep = "&"
	}

	editorURL := fmt.Sprintf("%s%s%sWOPISrc=%s&access_token=%s&access_token_ttl=%d",
		baseURL, editorPath, sep,
		url.QueryEscape(wopiSrc),
		url.QueryEscape(accessToken),
		ttlMs,
	)

	if lang != "" {
		editorURL += "&lang=" + url.QueryEscape(lang)
	}

	return editorURL, nil
}

// stripWOPIPlaceholders removes WOPI urlsrc template placeholders.
// Placeholders look like <ui=UI_LLCC&> or <rs=DC_LLCC&>.
// Per WOPI spec: remove the entire placeholder including angle brackets.
func stripWOPIPlaceholders(s string) string {
	var result strings.Builder
	i := 0
	for i < len(s) {
		if s[i] == '<' {
			// Find closing >
			j := strings.IndexByte(s[i:], '>')
			if j >= 0 {
				i += j + 1
				continue
			}
		}
		result.WriteByte(s[i])
		i++
	}
	return result.String()
}

// ValidateToken looks up and validates an opaque access token.
// Returns nil if the token is not found or expired.
func (s *TokenService) ValidateToken(ctx context.Context, tokenValue string) (*model.AccessToken, error) {
	token, err := s.tokenRepo.FindByToken(ctx, tokenValue)
	if err != nil {
		return nil, fmt.Errorf("find token: %w", err)
	}
	if token == nil {
		return nil, nil
	}
	if token.IsExpired() {
		return nil, nil
	}
	return token, nil
}

func generateURLSafeToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
