package service

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/port"
)

// --- In-memory mocks ---

type mockTokenRepo struct {
	tokens map[string]*model.AccessToken
}

func newMockTokenRepo() *mockTokenRepo {
	return &mockTokenRepo{tokens: make(map[string]*model.AccessToken)}
}

func (m *mockTokenRepo) Create(_ context.Context, token *model.AccessToken) error {
	m.tokens[token.Token] = token
	return nil
}

func (m *mockTokenRepo) FindByToken(_ context.Context, tokenValue string) (*model.AccessToken, error) {
	return m.tokens[tokenValue], nil
}

func (m *mockTokenRepo) DeleteByID(_ context.Context, id string) error {
	for k, v := range m.tokens {
		if v.ID.String() == id {
			delete(m.tokens, k)
		}
	}
	return nil
}

func (m *mockTokenRepo) DeleteExpired(_ context.Context) (int64, error) { return 0, nil }

type mockFileSvcForToken struct {
	docs map[string]*model.Document
}

func newMockFileSvcForToken() *mockFileSvcForToken {
	return &mockFileSvcForToken{docs: make(map[string]*model.Document)}
}

func (m *mockFileSvcForToken) FindByID(_ context.Context, id string) (*model.Document, error) {
	return m.docs[id], nil
}

func (m *mockFileSvcForToken) ReadFile(_ context.Context, _ string) (io.ReadCloser, error) {
	return nil, nil
}

func (m *mockFileSvcForToken) WriteFile(_ context.Context, _ string, _ io.Reader) (*port.FileWriteResult, error) {
	return nil, nil
}

type mockAuthSvc struct {
	results map[string]bool // key: "actorId:privilege"
	calls   []string        // every "actorId:privilege" this mock was asked to check, in order
}

func newMockAuthSvc() *mockAuthSvc {
	return &mockAuthSvc{results: make(map[string]bool)}
}

func (m *mockAuthSvc) CheckPrivilege(_ context.Context, actorID, privilege, _ string) (*port.AuthResult, error) {
	key := actorID + ":" + privilege
	m.calls = append(m.calls, key)
	allowed := m.results[key]
	return &port.AuthResult{Allowed: allowed, Reason: "mock"}, nil
}

// testDiscoverySvc creates a DiscoveryService with mock discovery data for tests.
func testDiscoverySvc() *DiscoveryService {
	data := &port.DiscoveryData{
		Actions: []port.DiscoveryAction{
			{App: "Writer", Name: "edit", Ext: "docx", URLSrc: "http://collabora:9980/browser/dist/cool.html?"},
			{App: "Writer", Name: "view", Ext: "docx", URLSrc: "http://collabora:9980/browser/dist/cool.html?"},
			{App: "Calc", Name: "edit", Ext: "xlsx", URLSrc: "http://collabora:9980/browser/dist/cool.html?"},
			{App: "Impress", Name: "edit", Ext: "pptx", URLSrc: "http://collabora:9980/browser/dist/cool.html?"},
			{App: "Writer", Name: "edit", Ext: "odt", URLSrc: "http://collabora:9980/browser/dist/cool.html?"},
			// Matches real Collabora discovery for PDF — only "view_comment", no edit/view.
			{App: "application/pdf", Name: "view_comment", Ext: "pdf", URLSrc: "http://collabora:9980/browser/dist/cool.html?"},
		},
	}
	client := &mockDiscoveryClientForToken{data: data}
	svc := NewDiscoveryService(client, zap.NewNop())
	_, _ = svc.GetDiscovery(context.Background())
	return svc
}

type mockDiscoveryClientForToken struct {
	data *port.DiscoveryData
}

func (m *mockDiscoveryClientForToken) FetchDiscovery(_ context.Context) (*port.DiscoveryData, error) {
	return m.data, nil
}

// --- Tests ---

func TestIssueToken_Success_ReadWrite(t *testing.T) {
	docID := uuid.New().String()
	actorID := uuid.New().String()

	fileSvc := newMockFileSvcForToken()
	fileSvc.docs[docID] = &model.Document{
		ID:                    docID,
		ExternalID:            "abc123",
		DisplayName:           "test.docx",
		MimeType:              "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		Size:                  1024,
		AuthorizationPolicyID: uuid.New().String(),
	}

	authSvc := newMockAuthSvc()
	authSvc.results[actorID+":read"] = true
	authSvc.results[actorID+":update-content"] = true

	tokenRepo := newMockTokenRepo()
	svc := NewTokenService(
		tokenRepo, fileSvc, authSvc, authSvc,
		testDiscoverySvc(),
		"secret", "https://wopi.example.com", "https://wopi.example.com", zap.NewNop(),
	)

	result, err := svc.IssueToken(context.Background(), actorID, "Test User", docID, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.AccessToken == "" {
		t.Error("expected non-empty access token")
	}
	if result.WOPISrc == "" {
		t.Error("expected non-empty WOPISrc")
	}
	if result.TTL == 0 {
		t.Error("expected non-zero TTL")
	}

	// Verify actor name was stored in the token
	stored := tokenRepo.tokens[result.AccessToken]
	if stored == nil {
		t.Fatal("token not stored")
	}
	if stored.ActorName != "Test User" {
		t.Errorf("ActorName = %q, want Test User", stored.ActorName)
	}
}

func TestIssueToken_Success_ReadOnly(t *testing.T) {
	docID := uuid.New().String()
	actorID := uuid.New().String()

	fileSvc := newMockFileSvcForToken()
	fileSvc.docs[docID] = &model.Document{
		ID:                    docID,
		AuthorizationPolicyID: uuid.New().String(),
		MimeType:              "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	}

	authSvc := newMockAuthSvc()
	authSvc.results[actorID+":read"] = true
	// update-content not granted

	tokenRepo := newMockTokenRepo()
	svc := NewTokenService(
		tokenRepo, fileSvc, authSvc, authSvc,
		testDiscoverySvc(),
		"secret", "https://wopi.example.com", "https://wopi.example.com", zap.NewNop(),
	)

	result, err := svc.IssueToken(context.Background(), actorID, "Test User", docID, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stored := tokenRepo.tokens[result.AccessToken]
	if stored == nil {
		t.Fatal("token not stored")
	}
	if stored.Permissions != "read" {
		t.Errorf("expected read-only permissions, got %q", stored.Permissions)
	}
}

// PDF annotation-then-save corrupts the document (Collabora's own background-save
// Kit process disconnects mid-save). Until Collabora fixes this upstream, PDF
// tokens are always read-only, regardless of the actor's actual write
// privilege, so Collabora never offers the annotate/save path that triggers
// the bug.
func TestIssueToken_PDF_AlwaysReadOnly_EvenWithWritePrivilege(t *testing.T) {
	docID := uuid.New().String()
	actorID := uuid.New().String()

	fileSvc := newMockFileSvcForToken()
	fileSvc.docs[docID] = &model.Document{
		ID:                    docID,
		AuthorizationPolicyID: uuid.New().String(),
		MimeType:              model.MimeTypePDF,
	}

	authSvc := newMockAuthSvc()
	authSvc.results[actorID+":read"] = true
	authSvc.results[actorID+":update-content"] = true // actor DOES have write privilege

	tokenRepo := newMockTokenRepo()
	svc := NewTokenService(
		tokenRepo, fileSvc, authSvc, authSvc,
		testDiscoverySvc(),
		"secret", "https://wopi.example.com", "https://wopi.example.com", zap.NewNop(),
	)

	result, err := svc.IssueToken(context.Background(), actorID, "Test User", docID, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stored := tokenRepo.tokens[result.AccessToken]
	if stored == nil {
		t.Fatal("token not stored")
	}
	if stored.Permissions != "read" {
		t.Errorf("expected PDF token to be forced read-only despite write privilege, got %q", stored.Permissions)
	}

	updateContentKey := actorID + ":update-content"
	for _, call := range authSvc.calls {
		if call == updateContentKey {
			t.Errorf("expected PDF issuance to skip the update-content privilege check entirely, but it was called")
		}
	}
}

// revokeAfterAuth answers like the wrapped mock until it has been asked revokeOn times, then denies.
type revokeAfterAuth struct {
	*mockAuthSvc
	revokeOn int
}

func (a *revokeAfterAuth) CheckPrivilege(ctx context.Context, actorID, privilege, policy string) (*port.AuthResult, error) {
	result, err := a.mockAuthSvc.CheckPrivilege(ctx, actorID, privilege, policy)
	if len(a.calls) > a.revokeOn {
		result.Allowed = false
	}
	return result, err
}

// An access change that commits between the issuance check and the token insert must not leave a stored token.
func TestIssueToken_RevokedBetweenCheckAndStoreLeavesNoToken(t *testing.T) {
	docID := uuid.New().String()
	actorID := uuid.New().String()

	fileSvc := newMockFileSvcForToken()
	fileSvc.docs[docID] = &model.Document{
		ID:                    docID,
		AuthorizationPolicyID: uuid.New().String(),
		MimeType:              "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	}
	inner := newMockAuthSvc()
	inner.results[actorID+":read"] = true
	inner.results[actorID+":update-content"] = true

	tokenRepo := newMockTokenRepo()
	auth := &revokeAfterAuth{mockAuthSvc: inner, revokeOn: 2}
	svc := NewTokenService(
		tokenRepo, fileSvc, auth, auth,
		testDiscoverySvc(),
		"secret", "https://wopi.example.com", "https://wopi.example.com", zap.NewNop(),
	)

	result, err := svc.IssueToken(context.Background(), actorID, "Test User", docID, "")
	if !errors.Is(err, ErrNotAuthorized) {
		t.Fatalf("expected ErrNotAuthorized, got %v", err)
	}
	if result != nil {
		t.Errorf("the caller received a token that access had already lost: %+v", result)
	}
	if len(tokenRepo.tokens) != 0 {
		t.Errorf("expected the token to be deleted, %d stored", len(tokenRepo.tokens))
	}
	if got := inner.calls[len(inner.calls)-1]; got != actorID+":update-content" {
		t.Errorf("expected the recheck to read the write privilege, got %q", got)
	}
}

func TestIssueToken_Lang_AppendedWhenPresent(t *testing.T) {
	docID := uuid.New().String()
	actorID := uuid.New().String()

	fileSvc := newMockFileSvcForToken()
	fileSvc.docs[docID] = &model.Document{
		ID:                    docID,
		MimeType:              "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		AuthorizationPolicyID: uuid.New().String(),
	}

	authSvc := newMockAuthSvc()
	authSvc.results[actorID+":read"] = true

	svc := NewTokenService(
		newMockTokenRepo(), fileSvc, authSvc, authSvc,
		testDiscoverySvc(),
		"secret", "https://wopi.example.com", "https://wopi.example.com", zap.NewNop(),
	)

	result, err := svc.IssueToken(context.Background(), actorID, "Test User", docID, "bg")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.EditorURL, "&lang=bg") {
		t.Errorf("editorUrl = %q, want it to contain &lang=bg", result.EditorURL)
	}
}

func TestIssueToken_Lang_OmittedWhenAbsent(t *testing.T) {
	docID := uuid.New().String()
	actorID := uuid.New().String()

	fileSvc := newMockFileSvcForToken()
	fileSvc.docs[docID] = &model.Document{
		ID:                    docID,
		MimeType:              "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		AuthorizationPolicyID: uuid.New().String(),
	}

	authSvc := newMockAuthSvc()
	authSvc.results[actorID+":read"] = true

	svc := NewTokenService(
		newMockTokenRepo(), fileSvc, authSvc, authSvc,
		testDiscoverySvc(),
		"secret", "https://wopi.example.com", "https://wopi.example.com", zap.NewNop(),
	)

	result, err := svc.IssueToken(context.Background(), actorID, "Test User", docID, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(result.EditorURL, "lang=") {
		t.Errorf("editorUrl = %q, want no lang param when actor has no language preference", result.EditorURL)
	}
}

func TestIssueToken_DocumentNotFound(t *testing.T) {
	svc := NewTokenService(
		newMockTokenRepo(), newMockFileSvcForToken(), newMockAuthSvc(), newMockAuthSvc(),
		testDiscoverySvc(),
		"secret", "https://wopi.example.com", "https://wopi.example.com", zap.NewNop(),
	)

	_, err := svc.IssueToken(context.Background(), "actor", "Test User", "nonexistent", "")
	if !errors.Is(err, ErrDocumentNotFound) {
		t.Errorf("expected ErrDocumentNotFound, got %v", err)
	}
}

func TestIssueToken_NotAuthorized(t *testing.T) {
	docID := uuid.New().String()
	fileSvc := newMockFileSvcForToken()
	fileSvc.docs[docID] = &model.Document{
		ID:                    docID,
		AuthorizationPolicyID: uuid.New().String(),
		MimeType:              "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	}

	authSvc := newMockAuthSvc()
	// read not granted

	svc := NewTokenService(
		newMockTokenRepo(), fileSvc, authSvc, authSvc,
		testDiscoverySvc(),
		"secret", "https://wopi.example.com", "https://wopi.example.com", zap.NewNop(),
	)

	_, err := svc.IssueToken(context.Background(), "actor", "Test User", docID, "")
	if !errors.Is(err, ErrNotAuthorized) {
		t.Errorf("expected ErrNotAuthorized, got %v", err)
	}
}

func TestValidateToken_Valid(t *testing.T) {
	tokenRepo := newMockTokenRepo()
	token := &model.AccessToken{
		ID:          uuid.New(),
		Token:       "valid-token",
		FileID:      "file-1",
		ActorID:     "actor-1",
		Permissions: "read,write",
		ExpiresAt:   time.Now().Add(1 * time.Hour),
		CreatedAt:   time.Now(),
	}
	tokenRepo.tokens["valid-token"] = token

	svc := NewTokenService(
		tokenRepo, newMockFileSvcForToken(), newMockAuthSvc(), newMockAuthSvc(),
		testDiscoverySvc(),
		"secret", "https://wopi.example.com", "https://wopi.example.com", zap.NewNop(),
	)

	result, err := svc.ValidateToken(context.Background(), "valid-token")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil token")
	}
	if result.ActorID != "actor-1" {
		t.Errorf("expected actor-1, got %s", result.ActorID)
	}
}

func TestValidateToken_Expired(t *testing.T) {
	tokenRepo := newMockTokenRepo()
	tokenRepo.tokens["expired-token"] = &model.AccessToken{
		Token:     "expired-token",
		ExpiresAt: time.Now().Add(-1 * time.Hour),
	}

	svc := NewTokenService(
		tokenRepo, newMockFileSvcForToken(), newMockAuthSvc(), newMockAuthSvc(),
		testDiscoverySvc(),
		"secret", "https://wopi.example.com", "https://wopi.example.com", zap.NewNop(),
	)

	result, err := svc.ValidateToken(context.Background(), "expired-token")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != nil {
		t.Error("expected nil for expired token")
	}
}

func TestValidateToken_NotFound(t *testing.T) {
	svc := NewTokenService(
		newMockTokenRepo(), newMockFileSvcForToken(), newMockAuthSvc(), newMockAuthSvc(),
		testDiscoverySvc(),
		"secret", "https://wopi.example.com", "https://wopi.example.com", zap.NewNop(),
	)

	result, err := svc.ValidateToken(context.Background(), "nonexistent")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != nil {
		t.Error("expected nil for missing token")
	}
}

func TestGenerateURLSafeToken_Format(t *testing.T) {
	token, err := generateURLSafeToken()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(token) == 0 {
		t.Error("expected non-empty token")
	}
	// URL-safe base64 uses only A-Z, a-z, 0-9, -, _
	for _, c := range token {
		if !unicode.IsLetter(c) && !unicode.IsDigit(c) && c != '-' && c != '_' {
			t.Errorf("token contains non-URL-safe character: %c", c)
		}
	}
}
