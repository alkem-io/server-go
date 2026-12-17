package postgres

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func presenceActivity(idle, wait time.Duration) float64 {
	return (min(app.MatrixDeliveryRefreshInterval, idle/2) + wait).Seconds()
}

func (s *Store) SetMatrixPresence(ctx context.Context, mode, text string, wait time.Duration) error {
	device, err := matrixPreferenceDevice(ctx)
	if err != nil {
		return err
	}
	status, _ := json.Marshal(map[string]string{"status_msg": text})
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		if err := bound.setMatrixPreference(ctx, "presence_status", "", status); err != nil {
			return err
		}
		purpose, idle, err := matrixDeliveryPolicy(ctx, bound)
		if err != nil {
			return err
		}
		rows, err := bound.q.ReadMatrixPresenceDeliveries(ctx, sqlc.ReadMatrixPresenceDeliveriesParams{
			Purpose: purpose, Device: device, IdleSeconds: idle.Seconds(), ActivitySeconds: presenceActivity(idle, wait),
		})
		if err != nil {
			return err
		}
		replacement, _ := json.Marshal(mode)
		for _, row := range rows {
			var delivery map[string]json.RawMessage
			if err := json.Unmarshal(row.Value, &delivery); err != nil {
				return err
			}
			if bytes.Equal(delivery["presence"], replacement) || (mode == "" && delivery["presence"] == nil) {
				continue
			}
			if mode == "" {
				delete(delivery, "presence")
			} else {
				delivery["presence"] = replacement
			}
			value, err := json.Marshal(delivery)
			if err != nil {
				return err
			}
			changed, err := bound.q.UpdateMatrixDelivery(ctx, sqlc.UpdateMatrixDeliveryParams{
				Purpose: purpose, DeliveryKey: row.DeliveryKey, Previous: row.Value, Value: value, IdleSeconds: idle.Seconds(),
			})
			if err != nil {
				return err
			}
			if changed == 0 {
				return domain.ErrConflict
			}
		}
		return bound.q.NotifyMatrixPresence(ctx)
	})
}

func readMatrixPresence(ctx context.Context, bound *BoundStore, rosters []app.RoomMembership, wait time.Duration) ([]app.MatrixPresence, error) {
	peers := map[uuid.UUID]struct{}{app.VerdictActor(ctx): {}}
	for _, roster := range rosters {
		if roster.IsConversation && roster.Joined {
			for _, member := range roster.Members {
				if member.Membership == "join" {
					peers[member.ActorID] = struct{}{}
				}
			}
		}
	}
	return readPeerPresence(ctx, bound, slices.SortedFunc(maps.Keys(peers), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }), wait)
}

// readPeerPresence reads the presence of the sorted peers, each offline unless a live session says otherwise.
func readPeerPresence(ctx context.Context, bound *BoundStore, ids []uuid.UUID, wait time.Duration) ([]app.MatrixPresence, error) {
	peers := make(map[uuid.UUID]app.MatrixPresence, len(ids))
	for _, id := range ids {
		peers[id] = app.MatrixPresence{Actor: id, Mode: "offline"}
	}
	idle := bound.deployment.Matrix.Session.DeviceIdle
	rows, err := bound.q.NativeMatrixPeerPresence(ctx, sqlc.NativeMatrixPeerPresenceParams{
		Actors: ids, IdleSeconds: idle.Seconds(), ActivitySeconds: presenceActivity(idle, wait),
	})
	if err != nil {
		return nil, err
	}
	hidden := make(map[uuid.UUID]bool)
	for _, row := range rows {
		peer := peers[row.ActorID]
		switch row.Name {
		case "chat_presence":
			hidden[row.ActorID] = row.Value == "false"
		case "presence_status":
			peer.Status = row.Value
		case "sync_delivery":
			if cmp.Or(cmp.Compare(presencePriority(row.Value), presencePriority(peer.Mode)), row.UpdatedAt.Compare(peer.LastActive)) > 0 {
				peer.Mode, peer.LastActive = row.Value, row.UpdatedAt
			}
		}
		peers[row.ActorID] = peer
	}
	out := make([]app.MatrixPresence, 0, len(ids))
	for _, id := range ids {
		peer := peers[id]
		if hidden[id] || peer.Mode == "offline" {
			peer = app.MatrixPresence{Actor: id, Mode: "offline"}
		}
		out = append(out, peer)
	}
	return out, nil
}

func presencePriority(mode string) int {
	switch mode {
	case "online":
		return 2
	case "unavailable":
		return 1
	default:
		return 0
	}
}
