// Package fileref enumerates and rewrites managed file locators in saved content.
package fileref

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

const Prefix = "/api/files/"

// Locator is a managed file address in a supported carrier.
type Locator struct {
	ID      uuid.UUID
	address *url.URL
}

// Parse recognizes the served file address. Absolute addresses must belong to origin.
func Parse(value, origin string) (Locator, bool) {
	address, err := url.Parse(value)
	if err != nil || address.Opaque != "" || address.User != nil {
		return Locator{}, false
	}
	if address.IsAbs() || address.Host != "" {
		local, err := url.Parse(origin)
		if err == nil && address.Host != "" && address.Scheme == "" {
			address.Scheme = local.Scheme
		}
		if err != nil || local.Host == "" || !strings.EqualFold(address.Scheme, local.Scheme) ||
			!strings.EqualFold(address.Hostname(), local.Hostname()) || port(address) != port(local) {
			return Locator{}, false
		}
	}
	path, ok := strings.CutPrefix(address.Path, Prefix)
	if !ok {
		path, ok = strings.CutPrefix(address.Path, "/api/private/rest/storage/document/")
	}
	if !ok {
		return Locator{}, false
	}
	id, err := uuid.Parse(path)
	return Locator{ID: id, address: address}, err == nil && id != uuid.Nil
}

// ParseAsset also accepts a bare file UUID in a field declared to hold an asset.
func ParseAsset(value, origin string) (Locator, bool) {
	if len(value) == 36 {
		if id, err := uuid.Parse(value); err == nil && id != uuid.Nil {
			return Locator{ID: id}, true
		}
	}
	return Parse(value, origin)
}

func (l Locator) Replace(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	if l.address == nil {
		return id.String()
	}
	address := *l.address
	address.Path, address.RawPath = Prefix+id.String(), ""
	return address.String()
}

func port(address *url.URL) string {
	if actual := address.Port(); actual != "" {
		return actual
	}
	if strings.EqualFold(address.Scheme, "https") {
		return "443"
	}
	return "80"
}

// IDs collects distinct file IDs in visit order.
func IDs(visit func(func(uuid.UUID) uuid.UUID)) []uuid.UUID {
	seen := map[uuid.UUID]bool{}
	var ids []uuid.UUID
	visit(func(id uuid.UUID) uuid.UUID {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
		return id
	})
	return ids
}

// Mapped rewrites admitted locators and removes explicitly rejected copies.
func Mapped(copies map[uuid.UUID]uuid.UUID) func(uuid.UUID) uuid.UUID {
	return func(id uuid.UUID) uuid.UUID {
		if copy, ok := copies[id]; ok {
			return copy
		}
		return id
	}
}

type copyMode struct{}

// Automated marks a copy operation that removes and counts unavailable locators.
func Automated(ctx context.Context, removed *int) context.Context {
	return context.WithValue(ctx, copyMode{}, removed)
}

type UnavailableReference struct{ ID uuid.UUID }

func (e *UnavailableReference) Error() string {
	return fmt.Sprintf("cannot attach file reference %s", e.ID)
}
func (e *UnavailableReference) Unwrap() error { return domain.ErrInvalid }

func Reject(ctx context.Context, id uuid.UUID) error {
	if removed, ok := ctx.Value(copyMode{}).(*int); ok {
		if removed != nil {
			*removed++
		}
		return nil
	}
	return &UnavailableReference{ID: id}
}

// AsCopy applies the copy policy while preserving any caller's removal counter.
func AsCopy(ctx context.Context) context.Context {
	if _, ok := ctx.Value(copyMode{}).(*int); ok {
		return ctx
	}
	return Automated(ctx, nil)
}

// Strict marks submitted fields in an otherwise automated copy.
func Strict(ctx context.Context) context.Context {
	return context.WithValue(ctx, copyMode{}, false)
}
