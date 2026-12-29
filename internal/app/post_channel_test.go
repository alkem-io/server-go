package app

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPostResponseChannelPreservesDefaultCursor(t *testing.T) {
	for _, example := range []struct {
		kind                      string
		defaultChannel, alternate PostResponseChannel
	}{
		{"form", PostResponsesSubmissions, PostResponsesOrdinary},
		{"task_board", PostResponsesOrdinary, PostResponsesSubmissions},
	} {
		t.Run(example.kind, func(t *testing.T) {
			parent := uuid.New()
			filter := PostFilter{Parent: &parent, Order: "MANUAL"}
			original, err := newPostReadRequest("old", filter, 3, nil)
			require.NoError(t, err)
			after, err := (PostCursor{ID: uuid.New(), Filter: original.Fingerprint}).Encode()
			require.NoError(t, err)
			for _, channel := range []PostResponseChannel{"", example.defaultChannel} {
				requests, err := appendResponseRequests(nil, map[string][]PostSelection{}, parent, example.kind, []PostSelection{{
					Key: "next", Filter: PostFilter{Order: "MANUAL", Channel: channel}, First: 3, After: &after,
				}})
				require.NoError(t, err)
				require.Len(t, requests, 1)
				require.Equal(t, example.defaultChannel, requests[0].ResponseChannel)
				require.Equal(t, original.Fingerprint, requests[0].Fingerprint)
			}
			_, err = appendResponseRequests(nil, map[string][]PostSelection{}, parent, example.kind, []PostSelection{{
				Key: "next", Filter: PostFilter{Order: "MANUAL", Channel: example.alternate}, First: 3, After: &after,
			}})
			require.Error(t, err)
		})
	}
}
