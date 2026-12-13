package credential

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// Privilege is one label of the authz_privilege enum. Its field is unexported, so a value comes only from one of the
// generated Privilege* accessor functions (privilege.gen.go, from db/schema.sql) or from ParsePrivilege: a string
// literal at a call site does not compile, and no caller can reassign a privilege. PrivilegeRead gates visibility;
// its absence masks existence.
type Privilege struct{ name string }

// String returns the database label.
func (p Privilege) String() string { return p.name }

// ParsePrivilege decodes a label held as data (a request field, a declaration row) and refuses one the schema does not
// declare. Its zero result on error can be used to retain a bound denial for an undeclared label.
func ParsePrivilege(label string) (Privilege, error) {
	p, ok := privileges[label]
	if !ok {
		return Privilege{}, fmt.Errorf("undeclared privilege %q", label)
	}
	return p, nil
}

// AccessReader reads decisions for the actual bound effective actor only.
// Anonymous is the declared nonzero actor; the argument cannot override binding.
type AccessReader interface {
	// Decide returns answers in target order, then privilege order, in one evaluation.
	Decide(ctx context.Context, actorID uuid.UUID, targets []uuid.UUID, privileges []Privilege) ([]bool, error)
	// HasPrivilege is the boolean form of Decide for a single privilege.
	HasPrivilege(ctx context.Context, actorID, targetID uuid.UUID, privilege Privilege) (bool, error)
}
