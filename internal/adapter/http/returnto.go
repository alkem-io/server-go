package http

import "regexp"

// returnTo validation — upstream rule set (returnto-validator.ts):
// same-origin relative path only; violations fall back to "/" and are logged
// with the rejection reason.

const defaultReturnTo = "/"

const maxReturnToLen = 2048

var controlChars = regexp.MustCompile(`[\x00-\x1f\x7f]`)

type returnToValidation struct {
	Value    string
	Rejected bool
	Reason   string
}

//nolint:gocyclo // flat rule list, one branch per upstream rejection reason
func validateReturnTo(raw string) returnToValidation {
	reject := func(reason string) returnToValidation {
		return returnToValidation{Value: defaultReturnTo, Rejected: true, Reason: reason}
	}
	switch {
	case raw == "":
		return reject("empty")
	case len(raw) > maxReturnToLen:
		return reject("too-long")
	case controlChars.MatchString(raw):
		return reject("control-char")
	case raw[0] != '/':
		if hasScheme(raw) {
			return reject("has-scheme")
		}
		return reject("not-absolute-path")
	case len(raw) > 1 && (raw[1] == '/' || raw[1] == '\\'):
		return reject("protocol-relative")
	}
	return returnToValidation{Value: raw}
}

// hasScheme detects scheme smuggling (javascript:, data:, …): a ':' before
// the first '/'.
func hasScheme(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ':':
			return i > 0
		case '/':
			return false
		}
	}
	return false
}
