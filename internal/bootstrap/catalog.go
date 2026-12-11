package bootstrap

import (
	_ "embed"
	"encoding/json"

	"github.com/alkem-io/server-go/internal/app"
)

// 019 platform/bootstrap/template.tsv cites the four legacy bodies.
// Legacy collaboration.service.ts:170 sends tutorial posts with an unknown phase to the first phase.
//
//go:embed templates.json
var spaceTemplateData []byte

// PlatformTemplates reads the bundled platform templates used on a fresh install.
func PlatformTemplates() ([]app.NewTemplate, error) {
	var templates []app.NewTemplate
	err := json.Unmarshal(spaceTemplateData, &templates)
	return templates, err
}
