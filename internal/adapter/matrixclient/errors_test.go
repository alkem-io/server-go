package matrixclient

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

func TestWriteErrorEnvelopes(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		body   string
		retry  string
	}{
		{UnknownToken(false), 401, `{"errcode":"M_UNKNOWN_TOKEN","error":"unknown access token","soft_logout":false}`, ""},
		{Unavailable(1500 * time.Millisecond), 503, `{"errcode":"M_UNKNOWN","error":"temporarily unavailable","retry_after_ms":1500}`, "2"},
		{fmt.Errorf("read room: %w", domain.ErrForbidden), 403, `{"errcode":"M_FORBIDDEN","error":"forbidden"}`, ""},
		{fmt.Errorf("x: %w", domain.ErrInvalid), 400, `{"errcode":"M_INVALID_PARAM","error":"invalid request"}`, ""},
		{fmt.Errorf("db down"), 500, `{"errcode":"M_UNKNOWN","error":"internal error"}`, ""},
	} {
		rec := httptest.NewRecorder()
		WriteError(rec, tc.err)
		assert.Equal(t, tc.status, rec.Code)
		assert.JSONEq(t, tc.body, rec.Body.String())
		assert.Equal(t, tc.retry, rec.Header().Get("Retry-After"))
		assert.True(t, json.Valid(rec.Body.Bytes()))
	}
}

// The design's canonical vectors (cs-subset-design §1, astra-native 0b58113).
func TestMatrixIDCodecDesignVectors(t *testing.T) {
	ids := MatrixIDs{Server: "example.com"}
	id := uuid.MustParse("00112233-4455-6677-8899-aabbccddeeff")
	assert.Equal(t, "@00112233-4455-6677-8899-aabbccddeeff:example.com", ids.User(id))
	assert.Equal(t, "!00112233-4455-6677-8899-aabbccddeeff:example.com", ids.Room(id))
	assert.Equal(t, "$00112233-4455-6677-8899-aabbccddeeff", Event(id))
	actor, err := ids.ParseUser("@00112233-4455-6677-8899-aabbccddeeff:example.com")
	require.NoError(t, err)
	assert.Equal(t, id, actor, "the user localpart reverses directly to the actor UUID")
}

func TestMatrixIDCodecIsStrictAndRoundTrips(t *testing.T) {
	ids := MatrixIDs{Server: "alkemio.test"}
	id := uuid.New()
	for _, tc := range []struct {
		encode func(uuid.UUID) string
		parse  func(string) (uuid.UUID, error)
		sigil  string
		suffix string
	}{
		{ids.User, ids.ParseUser, "@", ":alkemio.test"},
		{ids.Room, ids.ParseRoom, "!", ":alkemio.test"},
		{Event, ParseEvent, "$", ""},
	} {
		got, err := tc.parse(tc.encode(id))
		require.NoError(t, err)
		assert.Equal(t, id, got)
		upper := strings.ToUpper(id.String())
		for _, bad := range []string{
			tc.sigil + upper + tc.suffix,
			tc.sigil + strings.ReplaceAll(id.String(), "-", "") + tc.suffix,
			tc.sigil + "{" + id.String() + "}" + tc.suffix,
			tc.sigil + "urn:uuid:" + id.String() + tc.suffix,
			id.String() + tc.suffix,
			tc.sigil + "nope" + tc.suffix,
		} {
			_, err := tc.parse(bad)
			assert.ErrorIs(t, err, ErrForeignID, bad)
		}
	}
	for _, foreign := range []string{"@" + id.String() + ":evil.test", "!" + id.String() + ":evil.test", "!" + id.String()} {
		_, err := ids.ParseRoom(foreign)
		assert.ErrorIs(t, err, ErrForeignID, foreign)
	}
	_, err := ids.ParseUser("!" + id.String() + ":alkemio.test")
	assert.ErrorIs(t, err, ErrForeignID, "a room is not a user")
}
