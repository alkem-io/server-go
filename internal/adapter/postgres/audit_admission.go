package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
)

// auditForbiddenDetail holds the writers' outcome-detail refusals in code: the seed declares each audit category with its
// read rule only; actions, outcomes and payload shapes stay in the code that writes them.
var auditForbiddenDetail = map[audit.Category]map[string]map[audit.Outcome][]string{
	audit.CategoryEmailChange: {"email_change": {audit.OutcomeCompleted: {"identity_unavailable"}}},
}

func admitAudit(ctx context.Context, q *sqlc.Queries, e *audit.Write, outcome audit.Outcome) (json.RawMessage, error) {
	raw, err := q.AuditCategoryPolicy(ctx, string(e.Category))
	if err != nil {
		return nil, mapErr(err)
	}
	return admitAuditPolicy(raw, e, outcome)
}

func admitAuditPolicy(raw json.RawMessage, e *audit.Write, outcome audit.Outcome) (json.RawMessage, error) {
	var policy map[string]json.RawMessage
	if err := json.Unmarshal(raw, &policy); err != nil || policy == nil || e.Action == "" || outcome == "" {
		return nil, fmt.Errorf("undeclared audit category %s: %w", e.Category, domain.ErrInvalid)
	}
	payload := e.Payload
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	forbidden := auditForbiddenDetail[e.Category][e.Action][outcome]
	if len(forbidden) == 0 {
		return payload, nil
	}
	var detail struct {
		OutcomeDetail string `json:"outcome_detail"`
	}
	if err := json.Unmarshal(payload, &detail); err != nil {
		return nil, err
	}
	if slices.Contains(forbidden, detail.OutcomeDetail) {
		return nil, fmt.Errorf("audit outcome detail refused: %w", domain.ErrInvalid)
	}
	return payload, nil
}
