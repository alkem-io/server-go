package bootstrap

import _ "embed"

// 019 platform/bootstrap/template.tsv cites the four legacy bodies.
// Legacy collaboration.service.ts:170 sends tutorial posts with an unknown phase to the first phase.
//
//go:embed templates.json
var spaceTemplateData []byte
