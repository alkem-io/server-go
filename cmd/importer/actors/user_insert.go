package actors

import (
	_ "embed"
)

//go:embed user_insert.sql
var userInsertSQL string

//go:embed user_metadata.sql
var userMetadataSQL string
