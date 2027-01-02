package matrixclient

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestSyncDeliveryStoresTheBrowserSessionEnd(t *testing.T) {
	tokens, err := NewSyncTokens([]byte(strings.Repeat("k", 32)))
	require.NoError(t, err)
	end := time.Now().Add(30 * 24 * time.Hour)
	for _, session := range []*app.SessionResolution{nil, {State: app.SessionValid, ExpiresAt: time.Now().Add(time.Hour), AbsoluteExpiresAt: end}} {
		ctx := t.Context()
		if session != nil {
			ctx = app.WithSessionResolution(ctx, *session)
		}
		delivery := &syncDelivery{id: uuid.New()}
		_, err := delivery.seal(ctx, tokens, tokenConversationSnapshot, conversationCursor{})
		require.NoError(t, err)
		if session == nil {
			require.NotContains(t, string(delivery.value), "expires_at_unix")
			continue
		}
		var stored expiringDelivery
		require.NoError(t, json.Unmarshal(delivery.value, &stored))
		require.Equal(t, end.Unix(), stored.ExpiresAtUnix, "the fixed session end, not a moving deadline")
	}
}

// A stale position of the same connection names the record its new one replaces; a position that names another
// connection's record replaces nothing (#411).
func TestSyncDeliveryReplacesOnlyTheRecordItsPositionNamed(t *testing.T) {
	ctx := t.Context()
	tokens, err := NewSyncTokens([]byte(strings.Repeat("k", 32)))
	require.NoError(t, err)
	store := slidingDeliveryFixture{rows: make(map[uuid.UUID][]byte)}
	first, err := startSyncDelivery(ctx, store, conversationCursor{}, "device", "classic", "")
	require.NoError(t, err)
	token, err := first.seal(ctx, tokens, tokenConversationSnapshot, conversationCursor{})
	require.NoError(t, err)
	require.NoError(t, first.save(ctx))
	var stale conversationCursor
	require.NoError(t, tokens.open(token, tokenConversationSnapshot, &stale))
	stale.DeliveryHash = "lost response"
	other, err := startSyncDelivery(ctx, store, stale, "laptop", "classic", "")
	require.NoError(t, err)
	require.Equal(t, uuid.Nil, other.replaces)
	retry, err := startSyncDelivery(ctx, store, stale, "device", "classic", "")
	require.NoError(t, err)
	require.Equal(t, first.id, retry.replaces)
	_, err = retry.seal(ctx, tokens, tokenConversationSnapshot, conversationCursor{})
	require.NoError(t, err)
	require.NoError(t, retry.save(ctx))
	require.NotContains(t, store.rows, first.id)
	require.Contains(t, store.rows, retry.id)
}

// A read room records its peers in roster order, which follows a map; the same state must give the same hash, or a
// sliding position whose response was lost stops resuming after a retry (#22).
func TestSyncDeliveryHashIgnoresPeerOrder(t *testing.T) {
	tokens, err := NewSyncTokens([]byte(strings.Repeat("k", 32)))
	require.NoError(t, err)
	room, a, b := uuid.New(), uuid.New(), uuid.New()
	hash := func(peers ...uuid.UUID) string {
		delivery := &syncDelivery{id: uuid.New()}
		delivery.next.Rooms = []deliveredRoom{{ID: room, Peers: peers}}
		token, err := delivery.seal(t.Context(), tokens, tokenConversationSnapshot, conversationCursor{})
		require.NoError(t, err)
		var position conversationCursor
		require.NoError(t, tokens.open(token, tokenConversationSnapshot, &position))
		return position.DeliveryHash
	}
	require.Equal(t, hash(a, b), hash(b, a))
}

func TestSyncDeliveryKeepsTheCursorWhenOnlyBrowserExpiryChanges(t *testing.T) {
	ctx := t.Context()
	tokens, err := NewSyncTokens([]byte(strings.Repeat("k", 32)))
	require.NoError(t, err)
	store := slidingDeliveryFixture{rows: make(map[uuid.UUID][]byte)}
	first, err := startSyncDelivery(ctx, store, conversationCursor{}, "device", "classic", "")
	require.NoError(t, err)
	browser := app.SessionResolution{State: app.SessionValid, AbsoluteExpiresAt: time.Now().Add(time.Hour)}
	ctx = app.WithSessionResolution(ctx, browser)
	token, err := first.seal(ctx, tokens, tokenConversationSnapshot, conversationCursor{})
	require.NoError(t, err)
	require.NoError(t, first.save(ctx))
	var position conversationCursor
	require.NoError(t, tokens.open(token, tokenConversationSnapshot, &position))
	second, err := startSyncDelivery(ctx, store, position, "device", "classic", "")
	require.NoError(t, err)
	browser.AbsoluteExpiresAt = browser.AbsoluteExpiresAt.Add(time.Hour)
	ctx = app.WithSessionResolution(ctx, browser)
	_, err = second.seal(ctx, tokens, tokenConversationSnapshot, conversationCursor{})
	require.NoError(t, err)
	require.NotEqual(t, first.value, second.value)
	require.NoError(t, second.save(ctx))
	retry, err := startSyncDelivery(ctx, store, position, "device", "classic", "")
	require.NoError(t, err)
	require.Equal(t, first.id, retry.id)
	require.NotEmpty(t, retry.previous)
	require.Len(t, store.rows, 1)
}

func TestUnchangedSyncDeliveryRefreshWritesOnlyTheTimestamp(t *testing.T) {
	base := t.Context()
	tokens, err := NewSyncTokens([]byte(strings.Repeat("k", 32)))
	require.NoError(t, err)
	now := time.Now()
	// A month-long session: the stored end must not move with each refresh of unchanged state (#410).
	browser := app.SessionResolution{State: app.SessionValid, ExpiresAt: now.Add(30 * 24 * time.Hour),
		AbsoluteExpiresAt: now.Add(30 * 24 * time.Hour)}
	for _, name := range []string{"stock", "browser"} {
		t.Run(name, func(t *testing.T) {
			ctx := base
			if name == "browser" {
				ctx = app.WithSessionResolution(base, browser)
			}
			calls := 0
			store := slidingDeliveryFixture{rows: make(map[uuid.UUID][]byte), refreshAt: now.Add(time.Minute), saves: &calls}
			first, err := startSyncDelivery(ctx, store, conversationCursor{}, "device", "classic", "")
			require.NoError(t, err)
			token, err := first.seal(ctx, tokens, tokenConversationSnapshot, conversationCursor{})
			require.NoError(t, err)
			require.NoError(t, first.save(ctx))
			before := store.rows[first.id]
			var position conversationCursor
			require.NoError(t, tokens.open(token, tokenConversationSnapshot, &position))
			resume := func() {
				t.Helper()
				delivery, err := startSyncDelivery(ctx, store, position, "device", "classic", "")
				require.NoError(t, err)
				next, err := delivery.seal(ctx, tokens, tokenConversationSnapshot, conversationCursor{})
				require.NoError(t, err)
				require.NoError(t, delivery.save(ctx))
				require.NoError(t, tokens.open(next, tokenConversationSnapshot, &position))
				require.Equal(t, first.id, position.Delivery)
			}
			resume()
			require.Equal(t, 1, calls)
			if name == "browser" {
				browser.AbsoluteExpiresAt = now.Add(30 * time.Minute)
				ctx = app.WithSessionResolution(base, browser)
				resume()
				require.Equal(t, 2, calls)
				var stored expiringDelivery
				require.NoError(t, json.Unmarshal(store.rows[first.id], &stored))
				require.Equal(t, browser.AbsoluteExpiresAt.Unix(), stored.ExpiresAtUnix)
				before = store.rows[first.id]
			}
			saved := calls
			store.refreshAt = now.Add(-time.Second)
			resume()
			require.Equal(t, saved+1, calls)
			require.Equal(t, before, store.rows[first.id])
		})
	}
}

func TestSyncTokensRoundTripAndRejectTampering(t *testing.T) {
	tokens, err := NewSyncTokens([]byte(strings.Repeat("k", 32)))
	require.NoError(t, err)
	actor, intruder := uuid.New(), uuid.New()
	room := uuid.New()
	const timestamp = "1720000000123"

	tok, err := tokens.SealBackfill(actor, room, timestamp)

	require.NoError(t, err)
	got, err := tokens.OpenBackfill(actor, room, tok)
	require.NoError(t, err)
	assert.Equal(t, timestamp, got)

	body, sig, _ := strings.Cut(tok, ".")
	forged := b64.EncodeToString([]byte(strings.Replace(mustDecode(t, body), actor.String(), intruder.String(), 1))) + "." + sig
	_, err = tokens.OpenBackfill(intruder, room, forged)
	assert.ErrorIs(t, err, ErrSyncToken, "a changed body fails the MAC: no rebinding to another actor")

	other, _ := NewSyncTokens([]byte(strings.Repeat("x", 32)))
	_, err = other.OpenBackfill(actor, room, tok)
	assert.ErrorIs(t, err, ErrSyncToken, "another key cannot open it")

	for _, bad := range []string{"", body, body + ".!!", "x.y"} {
		_, err = tokens.OpenBackfill(actor, room, bad)
		assert.ErrorIs(t, err, ErrSyncToken, bad)
	}
	_, err = NewSyncTokens([]byte("short"))
	assert.Error(t, err, "short keys are refused")
}

func mustDecode(t *testing.T, body string) string {
	raw, err := b64.DecodeString(body)
	require.NoError(t, err)
	return string(raw)
}
