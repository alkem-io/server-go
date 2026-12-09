package service

import (
	"context"
	"errors"
	"testing"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/port"
)

type mockDiscoveryClient struct {
	data *port.DiscoveryData
	err  error
}

func (m *mockDiscoveryClient) FetchDiscovery(_ context.Context) (*port.DiscoveryData, error) {
	return m.data, m.err
}

func TestGetDiscovery_FetchesOnFirstCall(t *testing.T) {
	data := &port.DiscoveryData{
		Actions: []port.DiscoveryAction{
			{App: "Word", Name: "edit", Ext: "docx", URLSrc: "https://collabora/edit"},
		},
	}
	client := &mockDiscoveryClient{data: data}
	svc := NewDiscoveryService(client, zap.NewNop())

	result, err := svc.GetDiscovery(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Actions) != 1 {
		t.Errorf("expected 1 action, got %d", len(result.Actions))
	}
	if result.Actions[0].Ext != "docx" {
		t.Errorf("expected docx, got %s", result.Actions[0].Ext)
	}
}

func TestGetDiscovery_ReturnsCachedOnSecondCall(t *testing.T) {
	data := &port.DiscoveryData{
		Actions: []port.DiscoveryAction{{Ext: "docx"}},
	}
	client := &mockDiscoveryClient{data: data}
	svc := NewDiscoveryService(client, zap.NewNop())

	// First call — primes cache
	_, _ = svc.GetDiscovery(context.Background())

	// Make client fail on subsequent calls
	client.err = errors.New("network error")
	client.data = nil

	// Second call should return cache
	result, err := svc.GetDiscovery(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Actions) != 1 {
		t.Errorf("expected cached result with 1 action, got %d", len(result.Actions))
	}
}

func TestGetDiscovery_FallbackToStaleCache(t *testing.T) {
	data := &port.DiscoveryData{
		Actions: []port.DiscoveryAction{{Ext: "odt"}},
	}
	client := &mockDiscoveryClient{data: data}
	svc := NewDiscoveryService(client, zap.NewNop())

	// Prime cache
	_, _ = svc.GetDiscovery(context.Background())

	// Force cache expiry
	svc.mu.Lock()
	svc.cachedAt = svc.cachedAt.Add(-svc.cacheTTL * 2)
	svc.mu.Unlock()

	// Make client fail
	client.err = errors.New("collabora down")
	client.data = nil

	// Should return stale cache
	result, err := svc.GetDiscovery(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Actions[0].Ext != "odt" {
		t.Errorf("expected stale cache with odt, got %s", result.Actions[0].Ext)
	}
}

func TestGetDiscovery_ErrorWhenNoCache(t *testing.T) {
	client := &mockDiscoveryClient{err: errors.New("collabora down")}
	svc := NewDiscoveryService(client, zap.NewNop())

	_, err := svc.GetDiscovery(context.Background())
	if err == nil {
		t.Fatal("expected error when no cache and fetch fails")
	}
}

func TestRefreshProofKeysKeepsTheLastSuccessfulDiscovery(t *testing.T) {
	data := &port.DiscoveryData{
		Actions:  []port.DiscoveryAction{{Ext: "xlsx"}},
		ProofKey: port.ProofKey{Modulus: "old", Exponent: "exponent"},
	}
	client := &mockDiscoveryClient{data: data}
	svc := NewDiscoveryService(client, zap.NewNop())
	_, _ = svc.GetDiscovery(context.Background())

	client.data = &port.DiscoveryData{
		Actions:  []port.DiscoveryAction{{Ext: "pptx", Name: "edit"}},
		ProofKey: port.ProofKey{Modulus: "new", Exponent: "exponent", OldModulus: "old", OldExponent: "exponent"},
	}
	if keys := svc.RefreshProofKeys(context.Background()); keys == nil || keys.Modulus != "new" || keys.OldModulus != "old" {
		t.Fatalf("expected rotated proof keys, got %+v", keys)
	}
	client.err = errors.New("collabora down")
	if keys := svc.RefreshProofKeys(context.Background()); keys != nil {
		t.Fatalf("proof refresh should wait for its interval, got %+v", keys)
	}
	svc.lastProofRefresh = svc.lastProofRefresh.Add(-proofRefreshInterval)
	svc.refreshingProof = true
	if keys := svc.RefreshProofKeys(context.Background()); keys != nil {
		t.Fatalf("proof refresh should wait for the active fetch, got %+v", keys)
	}
	svc.refreshingProof = false
	cachedAt := svc.cachedAt
	if keys := svc.RefreshProofKeys(context.Background()); keys == nil || keys.Modulus != "new" || svc.cachedAt != cachedAt {
		t.Fatalf("failed refresh should keep the rotated proof keys and their age, got %+v", keys)
	}
	if _, err := svc.FindActionByExtension("pptx", true); err != nil {
		t.Fatalf("expected the cached action data after a failed refresh, got %v", err)
	}
}

// --- FindActionByExtension tests ---

func TestFindActionByExtension_EditPreferred(t *testing.T) {
	data := &port.DiscoveryData{
		Actions: []port.DiscoveryAction{
			{App: "Writer", Name: "view", Ext: "docx", URLSrc: "http://collabora/view"},
			{App: "Writer", Name: "edit", Ext: "docx", URLSrc: "http://collabora/edit"},
		},
	}
	client := &mockDiscoveryClient{data: data}
	svc := NewDiscoveryService(client, zap.NewNop())
	_, _ = svc.GetDiscovery(context.Background())

	action, err := svc.FindActionByExtension("docx", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if action.Name != "edit" {
		t.Errorf("expected edit action, got %s", action.Name)
	}
}

func TestFindActionByExtension_ViewPreferred(t *testing.T) {
	data := &port.DiscoveryData{
		Actions: []port.DiscoveryAction{
			{App: "Writer", Name: "edit", Ext: "docx", URLSrc: "http://collabora/edit"},
			{App: "Writer", Name: "view", Ext: "docx", URLSrc: "http://collabora/view"},
		},
	}
	client := &mockDiscoveryClient{data: data}
	svc := NewDiscoveryService(client, zap.NewNop())
	_, _ = svc.GetDiscovery(context.Background())

	action, err := svc.FindActionByExtension("docx", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if action.Name != "view" {
		t.Errorf("expected view action, got %s", action.Name)
	}
}

func TestFindActionByExtension_FallbackToView(t *testing.T) {
	data := &port.DiscoveryData{
		Actions: []port.DiscoveryAction{
			{App: "Writer", Name: "view", Ext: "odt", URLSrc: "http://collabora/view"},
		},
	}
	client := &mockDiscoveryClient{data: data}
	svc := NewDiscoveryService(client, zap.NewNop())
	_, _ = svc.GetDiscovery(context.Background())

	action, err := svc.FindActionByExtension("odt", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if action.Name != "view" {
		t.Errorf("expected view fallback, got %s", action.Name)
	}
}

// The real Collabora discovery response for application/pdf advertises
// neither "edit" nor "view" — only "view_comment" (its annotation-first PDF
// mode). Confirmed 2026-08-07 against a live Collabora/CODE instance's
// /hosting/discovery: <action ext="pdf" name="view_comment" urlsrc="..."/>,
// no "edit" or "view" entry for pdf exists anywhere in the response.
func TestFindActionByExtension_PdfFallsBackToViewComment(t *testing.T) {
	data := &port.DiscoveryData{
		Actions: []port.DiscoveryAction{
			{App: "application/pdf", Name: "view_comment", Ext: "pdf", URLSrc: "http://collabora/view_comment"},
		},
	}
	client := &mockDiscoveryClient{data: data}
	svc := NewDiscoveryService(client, zap.NewNop())
	_, _ = svc.GetDiscovery(context.Background())

	action, err := svc.FindActionByExtension("pdf", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if action.Name != "view_comment" {
		t.Errorf("expected view_comment fallback, got %s", action.Name)
	}
}

func TestFindActionByExtension_UnknownExtension(t *testing.T) {
	data := &port.DiscoveryData{
		Actions: []port.DiscoveryAction{
			{App: "Writer", Name: "edit", Ext: "docx", URLSrc: "http://collabora/edit"},
		},
	}
	client := &mockDiscoveryClient{data: data}
	svc := NewDiscoveryService(client, zap.NewNop())
	_, _ = svc.GetDiscovery(context.Background())

	_, err := svc.FindActionByExtension("xyz", true)
	if !errors.Is(err, ErrUnsupportedExtension) {
		t.Errorf("expected ErrUnsupportedExtension, got %v", err)
	}
}

func TestFindActionByExtension_NoCache(t *testing.T) {
	svc := NewDiscoveryService(&mockDiscoveryClient{err: errors.New("down")}, zap.NewNop())

	_, err := svc.FindActionByExtension("docx", true)
	if !errors.Is(err, ErrNoDiscoveryData) {
		t.Errorf("expected ErrNoDiscoveryData, got %v", err)
	}
}
