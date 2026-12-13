package app

import (
	"time"

	"github.com/google/uuid"
)

// DocumentCanPrivilege binds each DocumentCan flag to the same verdict for demand and projection.
func DocumentCanPrivilege(field string) string {
	switch field {
	case "read":
		return "READ"
	case "edit":
		return "UPDATE_CONTENT"
	case "rename":
		return "UPDATE"
	case "delete":
		return "DELETE"
	case "share":
		return "PUBLIC_SHARE"
	case "sign":
		return "CONTRIBUTE"
	}
	return ""
}

type DocumentFace struct {
	DocType, Engine, Role, UpdatePolicy string
	StoredRole                          string     `json:"-"`
	Parent                              *uuid.UUID `json:"-"`
	Handle                              *string    `json:"-"`
	CreatedBy                           *uuid.UUID
	PreviewSettings                     *PreviewSettings
	UpdatedAt                           time.Time
	ContentVersion                      int64
	ContentFile, Preview                *DocumentFileFace
	DraftExpiresAt                      *time.Time
	Privileges                          []string
	Writable                            bool
	SigningEntitled                     bool // the document's space holds its type's signing entitlement
	VersionsKeep                        *int64
	Versions                            []DocumentFileFace
	Attestations                        []Attestation // valid ones and the caller's own, newest first; nil unless selected and readable
}

type DocumentFileFace struct {
	ID   uuid.UUID
	MIME string
	Size int64
	Alt  *string
}

// PreviewSettings is a document's stored core.preview_settings: mode auto, custom or fixed, and the crop coordinates.
type PreviewSettings struct {
	Mode        string
	Coordinates *struct{ X, Y, Width, Height float64 }
}
