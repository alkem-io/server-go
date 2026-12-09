package app

import (
	"context"
	"maps"
	"strings"

	"github.com/alkem-io/server-go/internal/domain"
)

// ResolveSpace answers resolve(url) through the declared route lookup and shared node read.
func (s *BootService) ResolveSpace(ctx context.Context, raw string, selection SpaceSelection) (*BootResolution, error) {
	handles, host, err := bootAddress(raw, s.Domain)
	if err != nil {
		return nil, err
	}
	if host != "" {
		return readDocument(ctx, s.Reader.Repository, func(ctx context.Context) (*BootResolution, error) {
			return s.resolveHubHost(ctx, host, handles, selection)
		})
	}
	return s.resolvePath(ctx, handles, selection)
}

func (s *BootService) resolvePath(ctx context.Context, handles []string, selection SpaceSelection) (*BootResolution, error) {
	result := &BootResolution{State: "NOT_FOUND", Ancestors: []*NodeHeader{}, Remainder: []string{}}
	if len(handles) == 0 {
		return result, nil
	}
	listing, err := readDocument(ctx, s.Reader.Repository, func(ctx context.Context) (*SubtreeListing, error) {
		listing, err := s.Reader.Repository.ReadSubtreePage(ctx, SubtreeQuery{Handles: handles, IncludeRoot: true, Keyed: true, Selection: selection}, nil, nil, 1)
		if err != nil {
			return nil, err
		}
		if err := s.Reader.loadTemplateDocuments(ctx, listing.Headers, selection.TemplateDocuments); err != nil {
			return nil, err
		}
		return listing, s.Reader.loadPageFaces(ctx, listing, selection, nil) // the node's faces as node(id) reads them
	})
	if err != nil {
		return nil, err
	}
	if len(listing.Rows) == 0 {
		return result, nil // an unknown or hidden target is the same NOT_FOUND
	}
	node := listing.Headers[listing.Rows[0]]
	if !node.FaceVisible() {
		return result, nil
	}
	if !node.IsBootNode() {
		return nil, &RemovedReadPathError{Site: "reader-3", Refusal: domain.ErrUnavailable}
	}
	// A selected relation asks its declared tier: the non-null ancestors list refuses, the nullable ones are null.
	if node.Masked("ancestors") {
		return nil, domain.ErrForbidden
	}
	prefix := "/" + strings.Join(handles[:listing.LocatorDepth], "/")
	result.MatchedPrefix, result.Remainder = &prefix, append(result.Remainder, handles[listing.LocatorDepth:]...)
	result.Node, result.Headers, result.State = node, listing.Headers, "FORBIDDEN"
	resolveRelations(result, node)
	return result, nil
}

// resolveRelations fills a resolved target's space, closest readable node and ancestors: the target itself when it is a
// space (or readable), else the nearest such ancestor; root first, never a hidden ancestor nor one above it, the walk
// stopping where parent_id = id.
func resolveRelations(result *BootResolution, node *NodeHeader) {
	if node.Type == "space" && !node.Masked("space") {
		result.Space = node
	}
	if node.Has("READ") {
		result.State, result.ClosestReadable = "OK", node
	}
	for current := node; current.ParentID != nil && *current.ParentID != current.ID; {
		if current = result.Headers[*current.ParentID]; !current.FaceVisible() {
			break
		}
		result.Ancestors = append([]*NodeHeader{current}, result.Ancestors...)
		if result.ClosestReadable == nil && current.Has("READ") {
			result.ClosestReadable = current
		}
		if result.Space == nil && current.Type == "space" && !node.Masked("space") { // a post's containing space
			result.Space = current
		}
	}
	if node.Masked("closestReadable") {
		result.ClosestReadable = nil
	}
}

func (s *BootService) resolveHubHost(ctx context.Context, host string, handles []string, selection SpaceSelection) (*BootResolution, error) {
	id, err := s.Reader.Repository.HubHostID(ctx, host)
	if err != nil {
		return nil, err
	}
	if id == nil {
		return s.resolvePath(ctx, nil, selection)
	}
	prepared, err := s.Reader.prepareHubPage(ctx, *id, selection)
	if err != nil {
		return nil, err
	}
	hub, headers, err := s.node(ctx, *id, selection, prepared)
	if err != nil {
		return nil, err
	}
	if !hub.FaceVisible() {
		return s.resolvePath(ctx, nil, selection)
	}
	if len(handles) == 1 && handles[0] == "home" {
		handles = nil
	}
	result, err := s.resolvePath(ctx, handles, selection)
	if err != nil {
		return nil, err
	}
	if result.Headers == nil {
		result.Headers = headers
	} else {
		maps.Copy(result.Headers, headers)
	}
	result.Homepage = hub
	if len(handles) == 0 {
		result.Node, result.State = hub, "FORBIDDEN"
		resolveRelations(result, hub)
	}
	return result, nil
}
