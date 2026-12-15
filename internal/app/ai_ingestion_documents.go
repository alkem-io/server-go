package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
		return ErrVCIngestionLimit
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

func (s VCIngestions) ingestionPosts(ctx context.Context, parents []uuid.UUID, capture *ingestionCapture) ([]uuid.UUID, error) {
	pages, err := s.Repository.ReadCapturePosts(ctx, parents, 100, &capture.remaining)
	if err != nil {
		return nil, err
	}
	next := make([]uuid.UUID, 0)
	for i := range pages {
		page := &pages[i]
		if !page.Readable {
			return nil, domain.ErrForbidden
		}
		if len(page.Rows) > 100 {
			return nil, ErrVCIngestionLimit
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
		return nil, err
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
		return nil, ErrVCIngestionLimit
	}
	capture.remaining-- // The source is already counted when we read its page.
	spaces := []uuid.UUID{source}
	parents := make([]uuid.UUID, 0)
	var after *string
	for len(spaces) > 0 {
		root := spaces[0]
		// Only the first page includes the already charged root. Size the page
		// within the remaining budget; the reader probes one extra key.
		first := capture.remaining
		if after == nil {
			first++
		}
		page, err := s.Reader.Page(ctx, capture.query(SubtreeQuery{Root: root, IncludeRoot: true, RequireRoot: true, MaxDepth: 1,
			Types: []string{"space", "knowledge_base"}}), min(SpacesPageSize, first), after)
		if err != nil {
			return nil, err
		}
		if page == nil {
			return nil, domain.ErrNotFound
		}
		if after == nil {
			header := page.Headers[root]
			// An owned knowledge base is a container with no description field.
			if header == nil || (header.Type == "space" && !header.CanReadField("description")) {
				return nil, domain.ErrNotFound
			}
			parents = append(parents, root)
			if header.Type == "space" {
				if err := capture.append(header); err != nil {
					return nil, err
				}
			}
		}
		spaces = append(spaces, capture.spaceChildren(page, root)...)
		if page.HasNext {
			if capture.remaining == 0 {
				return nil, ErrVCIngestionLimit
			}
			after = &page.Rows[len(page.Rows)-1].Cursor
		} else {
			spaces = spaces[1:]
			after = nil
		}
	}
	return parents, nil
}

func (c *ingestionCapture) spaceChildren(page *SubtreePage, root uuid.UUID) []uuid.UUID {
	children := make([]uuid.UUID, 0)
	for _, row := range page.Rows {
		if row.ID == root {
			continue
		}
		// Metadata-visible spaces consume work even if their content is
		// excluded. Only readable children become new parents.
		c.remaining--
		if child := page.Headers[row.ID]; child != nil && child.Has("READ") {
			children = append(children, row.ID)
		}
	}
	return children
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
