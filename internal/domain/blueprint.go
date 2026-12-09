package domain

import "github.com/google/uuid"

// ReceiptArtifact is the artifact entry from the blueprint factory for a document node.
// Fields match the `artifacts` map value of a v1 blueprint.
type ReceiptArtifact struct {
	Asset         string   `json:"asset"`          // content digest hex (key into blueprint.assets)
	Format        string   `json:"format"`         // MIME-like format string
	FormatVersion int      `json:"format_version"` // format version integer
	Assets        []string `json:"assets"`         // embedded asset digest keys
}

// ReceiptDocument is the factory's output for one document node from copy_subtree.
// Corresponds to {id,key,engine,type,artifact,assets} in the blueprint.
// Receipt.ID must equal the Node.ID the handler is called for; missing required
// asset mappings fail — never fall back to source bindings.
type ReceiptDocument struct {
	ID       uuid.UUID
	Engine   string
	DocType  string
	Artifact *ReceiptArtifact
	Assets   map[string]uuid.UUID // content_hash_hex → destination file UUID
}
