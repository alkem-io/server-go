package kind

import (
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

func ChoiceKey(value string) string {
	return cases.Fold().String(norm.NFC.String(strings.Join(strings.Fields(value), " ")))
}
