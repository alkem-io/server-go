package kratoscapture

import (
	_ "embed"
)

//go:embed install.sql
var installSQL string

//go:embed function.sql
var functionBody string

//go:embed verify.sql
var verifySQL string

type Definition struct{ InstallSQL, FunctionBody, VerifySQL string }

func CaptureDefinition() Definition {
	return Definition{InstallSQL: installSQL, FunctionBody: functionBody, VerifySQL: verifySQL}
}
