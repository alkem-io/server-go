// Package migrations embeds all SQL migration files so they can be
// applied at application startup without external file access.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
