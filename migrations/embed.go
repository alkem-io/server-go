// Package migrations embeds all SQL migration files so they can be
// applied by the migration command without external file access.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
