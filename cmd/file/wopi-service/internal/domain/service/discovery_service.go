package service

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/port"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/obs"
)

const (
	defaultDiscoveryCacheTTL = 12 * time.Hour
	proofRefreshInterval     = 5 * time.Second
)

// reachability is the per-instance, in-memory view of Collabora connectivity.
// It starts unknown so the first probe establishes a baseline silently (no
// false "regained" log on a healthy start).
type reachability int

const (
	reachUnknown reachability = iota
	reachUp
	reachDown
)

// DiscoveryService caches WOPI discovery data from Collabora.
type DiscoveryService struct {
	client           port.DiscoveryClient
	logger           *zap.Logger
	mu               sync.RWMutex
	cached           *port.DiscoveryData
	cachedAt         time.Time
	cacheTTL         time.Duration
	lastProofRefresh time.Time
	refreshingProof  bool

	// Reachability state for the collabora_reachability health signal. Guarded
	// by its own mutex (separate from the cache mu) and never coordinated across
	// replicas — "exactly one record per transition" is scoped per instance.
	reachMu     sync.Mutex
	reachState  reachability
	lastSuccess time.Time
}

// NewDiscoveryService creates a new DiscoveryService.
func NewDiscoveryService(client port.DiscoveryClient, logger *zap.Logger) *DiscoveryService {
	return &DiscoveryService{
		client:   client,
		logger:   logger,
		cacheTTL: defaultDiscoveryCacheTTL,
	}
}

// GetDiscovery returns cached discovery data, fetching from Collabora if the cache is stale.
func (s *DiscoveryService) GetDiscovery(ctx context.Context) (*port.DiscoveryData, error) {
	s.mu.RLock()
	if s.cached != nil && time.Since(s.cachedAt) < s.cacheTTL {
		data := s.cached
		s.mu.RUnlock()
		return data, nil
	}
	s.mu.RUnlock()

	return s.refresh(ctx)
}

// RefreshProofKeys fetches on a possible rotation, at most once per interval. A failed fetch leaves the cached data
// and its age intact, so callbacks that verify against a cached key can continue without discovery.
func (s *DiscoveryService) RefreshProofKeys(ctx context.Context) *port.ProofKey {
	s.mu.Lock()
	if s.refreshingProof || time.Since(s.lastProofRefresh) < proofRefreshInterval {
		s.mu.Unlock()
		return nil
	}
	s.refreshingProof = true
	s.mu.Unlock()
	_, _ = s.refresh(ctx)
	s.mu.Lock()
	s.refreshingProof = false
	s.lastProofRefresh = time.Now()
	s.mu.Unlock()
	return s.GetProofKeys()
}

// ErrNoDiscoveryData is returned when the discovery cache is empty.
var ErrNoDiscoveryData = fmt.Errorf("no discovery data available")

// ErrDiscoveryFetch wraps a cold discovery-fetch failure (no cache to fall back
// to), letting token issuance classify a genuine Collabora outage as
// discovery_unavailable. It does not change the returned status code.
var ErrDiscoveryFetch = fmt.Errorf("discovery fetch failed")

// Probe contacts Collabora once to determine reachability, updates the
// per-instance in-memory reachability state, logs exactly one record on a state
// transition, and returns the current view. It calls the discovery client
// directly (NOT refresh) so it observes raw connectivity without the stale-cache
// fallback, and it does NOT mutate the discovery cache. Reachable means
// FetchDiscovery returned no error — i.e. a 2xx response whose body parsed as
// wopi-discovery XML.
func (s *DiscoveryService) Probe(ctx context.Context) (reachable bool, lastSuccess time.Time) {
	_, err := s.client.FetchDiscovery(ctx)
	reachable = err == nil

	s.reachMu.Lock()
	defer s.reachMu.Unlock()

	prev := s.reachState
	if reachable {
		s.lastSuccess = time.Now()
		s.reachState = reachUp
		if prev == reachDown {
			s.logger.Info("collabora reachability regained",
				zap.String(obs.FieldEvent, obs.EventCollaboraReachability))
		}
	} else {
		s.reachState = reachDown
		if prev == reachUp {
			s.logger.Warn("collabora reachability lost",
				zap.String(obs.FieldEvent, obs.EventCollaboraReachability),
				zap.Error(err))
		}
	}
	return reachable, s.lastSuccess
}

// ErrUnsupportedExtension is returned when no editor action matches the extension.
var ErrUnsupportedExtension = fmt.Errorf("no editor action for extension")

// FindActionByExtension looks up a cached discovery action for the given file extension.
// When preferEdit is true, the "edit" action is preferred; otherwise "view" is preferred.
// Falls back to whichever action is available.
func (s *DiscoveryService) FindActionByExtension(ext string, preferEdit bool) (*port.DiscoveryAction, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.cached == nil {
		return nil, ErrNoDiscoveryData
	}

	preferred := "edit"
	fallback := "view"
	if !preferEdit {
		preferred = "view"
		fallback = "edit"
	}

	var fallbackAction *port.DiscoveryAction
	// Some content types (currently: PDF) have no "edit" or "view" action at
	// all — Collabora's discovery response only advertises "view_comment"
	// for them (its annotation-first mode). Accept it as a last-resort
	// fallback, distinct from the edit/view pair.
	var viewCommentAction *port.DiscoveryAction
	for i := range s.cached.Actions {
		a := &s.cached.Actions[i]
		if a.Ext != ext {
			continue
		}
		if a.Name == preferred {
			return a, nil
		}
		if a.Name == fallback {
			fallbackAction = a
		}
		if a.Name == "view_comment" {
			viewCommentAction = a
		}
	}

	if fallbackAction != nil {
		return fallbackAction, nil
	}
	if viewCommentAction != nil {
		return viewCommentAction, nil
	}

	return nil, ErrUnsupportedExtension
}

// GetProofKeys returns the cached proof keys, or nil if no discovery data is available.
func (s *DiscoveryService) GetProofKeys() *port.ProofKey {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.cached == nil || s.cached.ProofKey.Modulus == "" || s.cached.ProofKey.Exponent == "" {
		return nil
	}
	pk := s.cached.ProofKey
	return &pk
}

func (s *DiscoveryService) refresh(ctx context.Context) (*port.DiscoveryData, error) {
	data, err := s.client.FetchDiscovery(ctx)
	if err != nil {
		// Return stale cache if available
		s.mu.RLock()
		stale := s.cached
		s.mu.RUnlock()
		if stale != nil {
			s.logger.Warn("using stale discovery cache", zap.Error(err))
			return stale, nil
		}
		return nil, fmt.Errorf("fetch discovery: %w: %w", ErrDiscoveryFetch, err)
	}

	s.mu.Lock()
	s.cached = data
	s.cachedAt = time.Now()
	s.mu.Unlock()

	return data, nil
}
