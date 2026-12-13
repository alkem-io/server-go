// Package fileref enumerates and rewrites managed file locators in saved content.
package fileref

import (
	"html"
	"net/url"
	"path"
	"strings"

	"github.com/google/uuid"
)

const Prefix = "/api/files/"

// Locator is a managed file address in a supported carrier.
type Locator struct {
	ID      uuid.UUID
	address *url.URL
}

// Parse recognizes the served file address. Absolute addresses must belong to origin.
func Parse(value, origin string) (Locator, bool) {
	address, err := url.Parse(html.UnescapeString(value))
	if err != nil || address.Opaque != "" || address.User != nil {
		return Locator{}, false
	}
	if (address.IsAbs() || address.Host != "") && !matchesOrigin(address, origin) {
		return Locator{}, false
	}
	if !strings.HasPrefix(address.Path, "/") {
		return Locator{}, false
	}
	cleaned := path.Clean(address.Path)
	suffix, ok := strings.CutPrefix(cleaned, Prefix)
	if !ok {
		suffix, ok = strings.CutPrefix(cleaned, "/api/private/rest/storage/document/")
	}
	if !ok {
		return Locator{}, false
	}
	id, err := uuid.Parse(suffix)
	return Locator{ID: id, address: address}, err == nil && id != uuid.Nil
}

func matchesOrigin(address *url.URL, origin string) bool {
	local, err := url.Parse(origin)
	if err != nil || local.Host == "" {
		return false
	}
	if address.Host != "" && address.Scheme == "" {
		address.Scheme = local.Scheme
	}
	return strings.EqualFold(address.Scheme, local.Scheme) &&
		strings.EqualFold(address.Hostname(), local.Hostname()) && port(address) == port(local)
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
		if destination, ok := copies[id]; ok {
			return destination
		}
		return id
	}
}
