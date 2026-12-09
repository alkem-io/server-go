package reporting

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

// Handler is registered even when the deployment leaves its reporting binding inactive.
type Handler struct {
	writer  *writer
	env     string
	payload func(context.Context, app.OutboxMessage) ([]byte, error)
}

func New(cfg *config.Reporting, payload func(context.Context, app.OutboxMessage) ([]byte, error)) (*Handler, error) {
	h := &Handler{payload: payload}
	if cfg == nil {
		return h, nil
	}
	w, err := newWriter(*cfg)
	if err != nil {
		return nil, err
	}
	h.writer, h.env = w, cfg.Environment
	return h, nil
}

func (*Handler) ChecksRetainedSource() {}

func (h *Handler) Handle(ctx context.Context, msg app.OutboxMessage) error {
	err := h.write(ctx, msg)
	if err != nil {
		app.RequestLogger(ctx).Warn("reporting attempt failed", zap.String("kind", msg.Kind), zap.Int64("outboxID", msg.ID), zap.Error(err))
	}
	return err
}

func (h *Handler) write(ctx context.Context, msg app.OutboxMessage) error {
	if h.writer == nil {
		return fmt.Errorf("reporting destination is not configured")
	}
	payload, err := h.payload(ctx, msg)
	if err != nil {
		return err
	}
	msg.Payload = payload
	f, eligible, err := decode(msg)
	if err != nil || !eligible {
		return err
	}
	if f.Reporting == nil {
		return nil // Previously committed facts have no observation and are outside reporting activation.
	}
	r := rows{chain: f.Reporting.Chain, actors: f.ActorFacts, docs: f.Reporting.Docs, links: f.Reporting.Links}
	documents, built := mapFact(msg, f, r, h.env, time.Now())
	if !built {
		return fmt.Errorf("reporting fact lacks its event-time subject observation")
	}
	for _, d := range documents {
		body, _ := json.Marshal(d.body) // typed scalars and groups always encode
		if err := h.writer.create(ctx, d.key, body); err != nil {
			return err
		}
	}
	return nil
}
