package http

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
)

var mcpAuditAnomalies = []audit.Outcome{
	audit.OutcomeFailed, audit.OutcomeRefused, audit.OutcomeDriftDetected,
	audit.OutcomeDriftResolutionFailed, audit.OutcomeSecuritySignalFailed,
	// The history importer preserves these outcomes outside email_change.
	"new_address_notification_failed", "global_admin_notification_failed", "space_admin_notification_failed",
	"session_invalidation_failed", "second_factor_reset_failed", "rejected_validation", "rejected_conflict",
}

func callAnalyzeAudit(w http.ResponseWriter, ctx context.Context, _ app.WhiteboardEditService, svc app.MCPResourceService, arguments json.RawMessage) *mcpResult {
	input := struct {
		Action         string
		SubjectUserID  uuid.UUID
		Category       *string
		WindowDays     float64
		Limit          float64
		IncludeDetails bool
	}{WindowDays: 30, Limit: 50}
	if _, err := app.DecodeStrictJSON(arguments, &input, "action", "subjectUserId", "category", "windowDays", "limit", "includeDetails"); err != nil || input.Limit < 1 {
		return mcpToolFailure(w, "VALIDATION", mcpArguments)
	}
	var result map[string]any
	var err error
	query := app.AuditQuery{Category: input.Category}
	switch input.Action {
	case "summary":
		days := int(min(max(input.WindowDays, 1), math.MaxInt32)) // the float's day count held to an int's range before the conversion
		since := app.DaysBefore(time.Now().UTC().Truncate(time.Millisecond), days)
		var summary app.AuditSummary
		summary, err = svc.Audit.Summary(ctx, input.Category, since)
		if err == nil {
			result = mcpAuditSummary(summary, *cmp.Or(input.Category, new("all")), days, since)
		}
	case "user_history":
		if input.SubjectUserID == uuid.Nil {
			return mcpToolFailure(w, "VALIDATION", "Set subjectUserId to the UUID of the user whose audit history you want to read.")
		}
		query.Subject = &input.SubjectUserID
		result, err = mcpAuditHistory(ctx, svc.Audit, query, int32(min(input.Limit, app.AuditHistoryLimit)), input.IncludeDetails)
	default:
		return mcpToolFailure(w, "VALIDATION", mcpArguments)
	}
	if errors.Is(err, domain.ErrForbidden) {
		return mcpToolFailure(w, "FORBIDDEN", "Use an account that can read the platform audit log.")
	}
	if err != nil {
		return mcpToolFailure(w, "UNAVAILABLE", mcpReadRetry)
	}
	return mcpJSONResult(w, result, false, mcpReadRetry)
}

func mcpAuditSummary(summary app.AuditSummary, category string, days int, since time.Time) map[string]any {
	byCategory, byOutcome, byRole, timeline := map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
	anomalies := 0
	for _, group := range summary.Groups {
		outcome, role := *cmp.Or(group.Outcome, new("null")), *cmp.Or(group.InitiatorRole, new("null"))
		byCategory[group.Category] += group.Count
		byOutcome[outcome] += group.Count
		byRole[role] += group.Count
		timeline[group.Day.UTC().Format(time.DateOnly)] += group.Count
		if slices.Contains(mcpAuditAnomalies, audit.Outcome(outcome)) {
			anomalies += group.Count
		}
	}
	interpretation := "No failure, rejection, or unresolved-drift outcomes in this window"
	if anomalies > 0 {
		entries := "entries"
		if anomalies == 1 {
			entries = "entry"
		}
		interpretation = fmt.Sprintf("%d %s flagged as failure/rejection/unresolved-drift — review byOutcome", anomalies, entries)
	}
	return map[string]any{
		"window":     map[string]any{"days": days, "since": since.Format("2006-01-02T15:04:05.000Z"), "category": category},
		"totals":     map[string]int{"entries": summary.Entries, "uniqueSubjects": summary.UniqueSubjects, "anomalies": anomalies},
		"byCategory": byCategory, "byOutcome": byOutcome, "byInitiatorRole": byRole, "timeline": timeline,
		"interpretation": []string{fmt.Sprintf("%d audit entries across %d users in the last %d days", summary.Entries, summary.UniqueSubjects, days), interpretation},
	}
}

func mcpAuditHistory(ctx context.Context, service *app.AuditReadService, query app.AuditQuery, limit int32, includeDetails bool) (map[string]any, error) {
	page, err := service.History(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(page.Entries))
	for _, entry := range page.Entries {
		var details map[string]any
		decoder := json.NewDecoder(bytes.NewReader(entry.Payload))
		decoder.UseNumber()
		if err := decoder.Decode(&details); err != nil {
			return nil, err
		}
		reason := details["failure_reason"]
		if reason == nil {
			reason = details["failureReason"]
		}
		outcome := audit.Outcome(*cmp.Or(entry.Outcome, new("")))
		item := map[string]any{
			"id": entry.ID, "createdDate": entry.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
			"category": entry.Category, "outcome": entry.Outcome, "initiatorRole": entry.InitiatorRole, "initiatorUserId": entry.Initiator,
			"failureReason": reason, "correlationId": entry.Correlation, "isAnomaly": slices.Contains(mcpAuditAnomalies, outcome),
		}
		if includeDetails && details != nil {
			for key, source := range map[string]string{
				"old_email": "old_email", "new_email": "new_email", "oldEmail": "old_email", "newEmail": "new_email", "email": "email",
			} {
				if details[key] == nil {
					continue
				}
				if slices.Contains(entry.MaskKeys, source) {
					details[key] = nil
					continue
				}
				address, ok := details[key].(string)
				if !ok {
					return nil, fmt.Errorf("invalid audit address field %s", key)
				}
				masked := "***"
				if at := strings.LastIndexByte(address, '@'); at > 0 {
					masked += address[at:]
				}
				details[key] = masked
			}
			item["details"] = details
		}
		items = append(items, item)
	}
	return map[string]any{"subjectUserId": query.Subject, "category": *cmp.Or(query.Category, new("all")),
		"returned": len(items), "total": page.Total, "truncated": page.HasNext, "entries": items}, nil
}
