package redis

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/session"
)

const appHandoffPrefix = "alkemio:apphandoff:"

type AppHandoffStore struct{ rdb *goredis.Client }

func NewAppHandoffStore(rdb *goredis.Client) *AppHandoffStore {
	return &AppHandoffStore{rdb: rdb}
}

func (s *AppHandoffStore) Put(ctx context.Context, handoff session.AppHandoff) (string, error) {
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", fmt.Errorf("app handoff code: %w", err)
	}
	code := base64.RawURLEncoding.EncodeToString(random[:])
	raw, err := json.Marshal(handoff)
	if err != nil {
		return "", fmt.Errorf("encode app handoff: %w", err)
	}
	stored, err := s.rdb.SetNX(ctx, appHandoffPrefix+code, raw, time.Minute).Result()
	if err != nil {
		return "", fmt.Errorf("store app handoff: %w", err)
	}
	if !stored {
		return "", errors.New("app handoff was not stored")
	}
	return code, nil
}

func (s *AppHandoffStore) Take(ctx context.Context, code string) (session.AppHandoff, error) {
	var handoff session.AppHandoff
	raw, err := s.rdb.GetDel(ctx, appHandoffPrefix+code).Bytes()
	if errors.Is(err, goredis.Nil) {
		return handoff, domain.ErrNotFound
	}
	if err != nil {
		return handoff, fmt.Errorf("consume app handoff: %w", err)
	}
	if err := json.Unmarshal(raw, &handoff); err != nil {
		return handoff, fmt.Errorf("decode app handoff: %w", err)
	}
	return handoff, nil
}
