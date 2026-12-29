package config

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/alkem-io/server-go/internal/logging"
)

func (c *Config) MatrixSessionBaseURL() string {
	return strings.TrimRight(c.Identity.PublicBaseURL, "/")
}

type Matrix struct {
	ServerName          string
	PublicHomeserverURL string
	MaxRequestBytes     int64
	Sync                MatrixSync
	Calling             MatrixCalling
}

type MatrixCalling struct {
	LiveKitServiceURL string
	TURNURIs          []string
	TURNSharedSecret  string
}

// MatrixSync is the native sync runtime's deployment config (config, no defaults). It is required
// when a native Matrix runtime is explicitly assembled.
type MatrixSync struct {
	// TokenKey seals sync cursors, filter IDs and Matrix OpenID tokens: a secret that decodes (hex/base64) to at least 32
	// bytes, never logged and never stored in the database.
	TokenKey string
	// MaxWait caps how long a long-poll waits before it answers an empty sync. A client's timeout is the most it will
	// wait (CS API), not a floor: a cap below it, such as under an edge proxy's response cut, is well-formed and the
	// client simply polls again. Explicit per deployment, no default.
	MaxWait time.Duration
	// Poll (MATRIX_SYNC_POLL) is parsed and checked against MaxWait but read nowhere else; it sets no probe interval.
	// It stays while deployment files set it, since an unknown setting stops Core's start.
	Poll time.Duration
	// TypingHorizon (MATRIX_SYNC_TYPING_HORIZON) is parsed and validated but read nowhere else, and stays for the same
	// reason; Core keeps a room's typing entries for MaxWait past their expiry (cmd/core/main.go, redisadapter.NewTyping).
	TypingHorizon time.Duration
	// DBSlots (MATRIX_SYNC_DB_SLOTS) is how many requests reading the conversation snapshot, syncs first, may work at
	// once, each holding at most one database connection: from half of DATABASE_POOL_MAX, rounded up, to one less than
	// it, or 1 for a pool of 1 (user, 2026-12-29). With a pool of more than one, a wake burst never takes the last
	// connection from the rest of Core; with a pool of 1, the one slot can hold the only connection.
	// The upper bound by default.
	DBSlots int
}

// Matrix server_name grammar: https://spec.matrix.org/v1.16/appendices/#server-name
var matrixServerName = regexp.MustCompile(`^(?:[A-Za-z0-9.-]{1,255}|\[[A-Fa-f0-9:.]{2,45}\])(?::[0-9]{1,5})?$`)

func loadMatrix(inputs *Inputs) (Matrix, error) {
	limit, err := strconv.ParseInt(inputs.Get("MATRIX_MAX_REQUEST_BYTES"), 10, 64)
	if err != nil {
		return Matrix{}, logging.Diagnostic("MATRIX_MAX_REQUEST_BYTES is required: a positive int64 byte limit")
	}
	m := Matrix{ServerName: inputs.Get("MATRIX_SERVER_NAME"), PublicHomeserverURL: inputs.Get("MATRIX_HOMESERVER_URL"), MaxRequestBytes: limit,
		Sync: MatrixSync{TokenKey: inputs.Get("MATRIX_SYNC_TOKEN_KEY")}}
	if m.Sync.MaxWait, err = optionalDuration(inputs, "MATRIX_SYNC_MAX_WAIT"); err != nil {
		return Matrix{}, err
	}
	if m.Sync.Poll, err = optionalDuration(inputs, "MATRIX_SYNC_POLL"); err != nil {
		return Matrix{}, err
	}
	if m.Sync.TypingHorizon, err = optionalDuration(inputs, "MATRIX_SYNC_TYPING_HORIZON"); err != nil {
		return Matrix{}, err
	}
	m.Calling = MatrixCalling{
		LiveKitServiceURL: strings.TrimRight(strings.TrimSpace(inputs.Get("MATRIX_LIVEKIT_SERVICE_URL")), "/"),
		TURNURIs:          inputs.List("MATRIX_TURN_URIS", nil),
		TURNSharedSecret:  inputs.Get("MATRIX_TURN_SHARED_SECRET"),
	}
	return m, m.Validate()
}

// syncDBSlots reads MATRIX_SYNC_DB_SLOTS against the pool size N: from ceil(N/2) to max(N-1, 1), the upper bound by
// default. A value outside that range stops startup; it is never clamped.
func syncDBSlots(inputs *Inputs, poolMax int) (int, error) {
	lower, upper := (poolMax+1)/2, max(poolMax-1, 1)
	slots := inputs.Int("MATRIX_SYNC_DB_SLOTS", upper)
	if slots < lower || slots > upper {
		return 0, logging.Diagnostic("MATRIX_SYNC_DB_SLOTS must be from " + strconv.Itoa(lower) + " to " + strconv.Itoa(upper) +
			": at least half of DATABASE_POOL_MAX (" + strconv.Itoa(poolMax) + "), rounded up, and at most one less than it")
	}
	return slots, nil
}

// optionalDuration parses a Go duration that may be absent (zero); presence is enforced where it is required.
func optionalDuration(inputs *Inputs, key string) (time.Duration, error) {
	raw := inputs.Get(key)
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, logging.Diagnostic(key + " must be a Go duration").Wrap(err)
	}
	return d, nil
}

func (m Matrix) Validate() error {
	if m.MaxRequestBytes <= 0 {
		return logging.Diagnostic("MATRIX_MAX_REQUEST_BYTES is required: a positive int64 byte limit")
	}
	u, err := url.Parse(m.PublicHomeserverURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return logging.Diagnostic("MATRIX_HOMESERVER_URL must be an absolute http(s) URL")
	}
	s, err := url.Parse("//" + m.ServerName)
	if err != nil || !matrixServerName.MatchString(m.ServerName) || s.Host != m.ServerName {
		return logging.Diagnostic("MATRIX_SERVER_NAME must be a host[:port]")
	}
	return m.Calling.validate()
}

func (c MatrixCalling) validate() error {
	if c.LiveKitServiceURL != "" {
		u, err := url.Parse(c.LiveKitServiceURL)
		// The browser sends a Matrix OpenID token there: plain HTTP only where it never leaves the machine.
		if err != nil || u.Scheme != "https" && u.Scheme+"://"+u.Hostname() != "http://localhost" || u.Hostname() == "" || u.User != nil ||
			strings.ContainsAny(c.LiveKitServiceURL, "?#") {
			return logging.Diagnostic("MATRIX_LIVEKIT_SERVICE_URL must be an HTTPS base URL, or HTTP on localhost, without credentials, a query or a fragment")
		}
	}
	if (len(c.TURNURIs) != 0) != (strings.TrimSpace(c.TURNSharedSecret) != "") {
		return logging.Diagnostic("MATRIX_TURN_URIS and MATRIX_TURN_SHARED_SECRET must be configured together")
	}
	for _, raw := range c.TURNURIs {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "turn" && u.Scheme != "turns") || !matrixServerName.MatchString(u.Opaque) || u.Fragment != "" {
			return logging.Diagnostic("MATRIX_TURN_URIS must contain TURN or TURNS URIs")
		}
	}
	return nil
}

// Validate requires the sync runtime: a token key that decodes to at least 32 bytes, a positive long-poll cap, a
// positive poll shorter than that cap, and a positive typing horizon.
func (m MatrixSync) Validate(decodedKey []byte) error {
	if len(decodedKey) < 32 {
		return logging.Diagnostic("MATRIX_SYNC_TOKEN_KEY must decode to at least 32 bytes (hex/base64)")
	}
	if m.MaxWait <= 0 {
		return logging.Diagnostic("MATRIX_SYNC_MAX_WAIT is required: a positive duration")
	}
	if m.Poll <= 0 || m.Poll >= m.MaxWait {
		return logging.Diagnostic("MATRIX_SYNC_POLL is required: a positive duration shorter than MATRIX_SYNC_MAX_WAIT")
	}
	if m.TypingHorizon <= 0 {
		return logging.Diagnostic("MATRIX_SYNC_TYPING_HORIZON is required: a positive duration")
	}
	return nil
}
