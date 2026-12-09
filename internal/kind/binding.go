package kind

type MissingSourcePolicy string

const (
	MissingSourceQuarantine         MissingSourcePolicy = "quarantine"
	MissingSourceDestinationReceipt MissingSourcePolicy = "destination_receipt"
)

func (p MissingSourcePolicy) Valid() bool {
	return p == "" || p == MissingSourceQuarantine || p == MissingSourceDestinationReceipt
}

// Binding declares an outbox kind and the consumer capability that handles it.
// Bindings are loaded at startup from the attribute_type registry (kind='outbox');
// the loader in internal/adapter/postgres produces these from DB rows — no Go
// allowlist and no handler-side registration.
type Binding struct {
	Kind          string // outbox wire kind, e.g. "collab.seed.v1"
	Capability    string // NATS consumer capability name
	Owner         string
	Handler       string
	DeliverNew    bool
	Replayable    bool
	MissingSource MissingSourcePolicy
}
