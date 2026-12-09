package app

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewAuthzPostTransitionUsesExplicitControl(t *testing.T) {
	for _, tc := range []struct {
		control   string
		privilege string
		grants    []string
		allowed   bool
	}{
		{"read", "", []string{"READ"}, true},
		{"read", "", []string{"UPDATE"}, false},
		{"read", "UPDATE", []string{"READ", "UPDATE"}, false},
		{"privilege", "UPDATE", []string{"READ", "UPDATE"}, true},
		{"privilege", "UPDATE", []string{"READ"}, false},
		{"privilege", "", []string{"READ"}, false},
		{"self", "", []string{"READ", "UPDATE"}, false},
		{"system", "", []string{"READ", "UPDATE"}, false},
		{"", "", []string{"READ", "UPDATE"}, false},
	} {
		t.Run(tc.control+"/"+tc.privilege, func(t *testing.T) {
			require.Equal(t, tc.allowed, postTransitionAllowed(tc.grants, PostTransition{Control: tc.control, Privilege: tc.privilege}))
		})
	}
}
