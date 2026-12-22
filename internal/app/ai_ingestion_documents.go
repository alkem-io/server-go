package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

const ingestionNodeLimit = 1000
const ingestionByteLimit = 4 << 20

type ingestionCapture struct {
	documents        []VCIngestionDocument
	bytes, remaining int
}

func (c *ingestionCapture) append(header *NodeHeader) error {
	if header == nil || !header.CanReadField("description") {
		return domain.ErrUnavailable
	}
	doc := ingestionDocument(header)
	// Source is a fixed scheme, type and UUID, already bounded by the
	// document count. Charge the same UTF-8 bytes as the profile reader.
	size := len(doc.Title) + len(doc.Content)
	if size > ingestionByteLimit-c.bytes {
		return captureLimit(vcCaptureLimitText)
	}
	c.bytes += size
	c.documents = append(c.documents, doc)
	return nil
}

func (c *ingestionCapture) query(page SubtreeQuery) SubtreeQuery {
	page.Selection.Fields = []string{"about", "displayName", "description"}
	page.ProfileByteLimit = max(1, ingestionByteLimit-c.bytes)
	return page
}

// documents reads a complete, permission-filtered snapshot in the caller's repeatable-read scope.
// The shared candidate and text budgets bound the complete capture.
func (s VCIngestions) documents(ctx context.Context, source uuid.UUID) ([]VCIngestionDocument, error) {
	capture := ingestionCapture{documents: []VCIngestionDocument{}, remaining: ingestionNodeLimit}
	parents, err := s.ingestionSpaces(ctx, source, &capture)
	if err != nil {
		return nil, err
	}
	for len(parents) > 0 {
		parents, err = s.ingestionPosts(ctx, parents, &capture)
		if err != nil {
			return nil, err
		}
	}
	return capture.documents, nil
}

func annotateCaptureLimit(err error, limit string) error {
	if errors.Is(err, ErrVCIngestionLimit) {
		return captureLimit(limit)
	}
	return err
}

func (s VCIngestions) ingestionPosts(ctx context.Context, parents []uuid.UUID, capture *ingestionCapture) ([]uuid.UUID, error) {
	pages, err := s.Repository.ReadCapturePosts(ctx, parents, 100, &capture.remaining)
	if err != nil {
		return nil, annotateCaptureLimit(err, vcCaptureLimitCandidates)
	}
	next := make([]uuid.UUID, 0)
	for i := range pages {
		page := &pages[i]
		if !page.Readable {
			return nil, domain.ErrForbidden
		}
		if len(page.Rows) > 100 {
			return nil, captureLimit(vcCaptureLimitPosts)
		}
		for _, post := range page.Rows {
			if post.Status == "published" {
				next = append(next, post.ID)
			}
		}
	}
	if len(next) == 0 {
		return nil, nil
	}
	listing, err := s.Reader.Repository.ReadSubtreePage(ctx, capture.query(SubtreeQuery{IDs: next}), nil, nil, len(next))
	if err != nil {
		return nil, annotateCaptureLimit(err, vcCaptureLimitText)
	}
	for _, id := range next {
		header := listing.Headers[id]
		if err := capture.append(header); err != nil {
			return nil, err
		}
	}
	return next, nil
}

func (s VCIngestions) ingestionSpaces(ctx context.Context, source uuid.UUID, capture *ingestionCapture) ([]uuid.UUID, error) {
	if capture.remaining < 1 {
		return nil, captureLimit(vcCaptureLimitCandidates)
	}
	capture.remaining--
	page, err := s.Reader.Page(ctx, capture.query(SubtreeQuery{Root: source, IncludeRoot: true, RequireRoot: true}), 1, nil)
	if err != nil {
		return nil, annotateCaptureLimit(err, vcCaptureLimitText)
	}
	if page == nil {
		return nil, domain.ErrNotFound
	}
	header := page.Headers[source]
	// An owned knowledge base is a container with no description field.
	if header == nil || (header.Type == "space" && !header.CanReadField("description")) {
		return nil, domain.ErrNotFound
	}
	if header.Type == "space" {
		if err := capture.append(header); err != nil {
			return nil, err
		}
	}
	parents, frontier := []uuid.UUID{source}, []uuid.UUID{source}
	for len(frontier) > 0 {
		// Probe the entire frontier together, including empty branches at the limit.
		keys, err := s.Repository.ReadCaptureSpaceKeys(ctx, frontier, capture.remaining+1)
		if err != nil {
			return nil, annotateCaptureLimit(err, vcCaptureLimitCandidates)
		}
		if len(keys) > capture.remaining {
			return nil, captureLimit(vcCaptureLimitCandidates)
		}
		capture.remaining -= len(keys)
		if len(keys) == 0 {
			break
		}
		listing, err := s.Reader.Repository.ReadSubtreePage(ctx, capture.query(SubtreeQuery{IDs: keys}), nil, nil, len(keys))
		if err != nil {
			return nil, annotateCaptureLimit(err, vcCaptureLimitText)
		}
		frontier, err = capture.spaceChildren(listing, keys)
		if err != nil {
			return nil, err
		}
		parents = append(parents, frontier...)
	}
	return parents, nil
}

func (c *ingestionCapture) spaceChildren(page *SubtreeListing, keys []uuid.UUID) ([]uuid.UUID, error) {
	children := make([]uuid.UUID, 0, len(keys))
	for _, id := range keys {
		// Unreadable candidates consume work but never become traversal parents.
		if child := page.Headers[id]; child != nil && child.Has("READ") {
			if err := c.append(child); err != nil {
				return nil, err
			}
			children = append(children, id)
		}
	}
	return children, nil
}

func ingestionDocument(header *NodeHeader) VCIngestionDocument {
	doc := VCIngestionDocument{ID: header.ID, Type: header.Type, Source: "alkemio://" + header.Type + "/" + header.ID.String()}
	if header.DisplayName != nil {
		doc.Title = *header.DisplayName
	}
	if header.Details.Meta != nil && header.Details.Meta.Description != nil {
		doc.Content = *header.Details.Meta.Description
	}
	return doc
}

// snapshotRevision hashes the complete selected documents in stable identity order.
func snapshotRevision(documents []VCIngestionDocument) string {
	documents = slices.Clone(documents)
	slices.SortFunc(documents, func(a, b VCIngestionDocument) int { return bytes.Compare(a.ID[:], b.ID[:]) })
	// This concrete struct contains only strings and UUIDs; JSON framing is unambiguous.
	raw, _ := json.Marshal(documents)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func (s VCIngestions) publicRevision(ctx context.Context, source uuid.UUID) (string, error) {
	var revision string
	public := WithActor(ctx, ActorContext{Anonymous: true})
	err := s.Reader.Repository.WithReadScope(public, func(ctx context.Context) error {
		documents, err := s.documents(ctx, source)
		if err == nil {
			revision = snapshotRevision(documents)
		}
		return err
	})
	return revision, err
}
