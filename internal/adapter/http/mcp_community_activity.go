package http

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// communityActivityLimit is community_activity_summary's page maximum per community (#237): a larger limit is a full page
// of it and a cursor.
const communityActivityLimit = 500

func callCommunityActivity(w http.ResponseWriter, ctx context.Context, edit app.WhiteboardEditService, svc app.MCPResourceService, arguments json.RawMessage) *mcpResult {
	input := struct {
		AnalysisType    string
		Limit, DaysBack int64
		Types           []string
		Cursor          *string
	}{AnalysisType: "summary", Limit: 20, DaysBack: 30}
	if _, err := app.DecodeStrictJSON(arguments, &input, "analysisType", "limit", "daysBack", "types", "cursor"); err != nil || input.Limit < 1 ||
		!slices.Contains([]string{"summary", "detailed", "semantic"}, input.AnalysisType) {
		return mcpToolFailure(w, "VALIDATION", mcpArguments)
	}
	for _, kind := range input.Types {
		if !slices.Contains(svc.ActivityKinds, kind) {
			return mcpToolFailure(w, "VALIDATION", mcpArguments)
		}
	}
	query := app.MCPCommunityActivityQuery{PerRoot: int32(min(input.Limit, communityActivityLimit)), // #nosec G115 -- at most communityActivityLimit.
		WithExcerpts: input.AnalysisType != "summary"}
	if len(input.Types) != 0 {
		slices.Sort(input.Types)
		query.Types = slices.Compact(input.Types)
	}
	actor := app.ActorFrom(ctx).Effective
	var groups []app.MCPActivityGroup
	var next *string
	var descriptions map[uuid.UUID]string
	err := svc.Boot.Repository.WithReadScope(ctx, func(ctx context.Context) error {
		var err error
		// the day count held to an int32's range: a wider window already starts before year 1 (DaysBefore)
		groups, next, err = svc.CommunityActivityPage(ctx, edit.Guard, query, int(min(max(input.DaysBack, 1), math.MaxInt32)), input.Cursor)
		if err != nil || len(groups) == 0 || !query.WithExcerpts {
			return err
		}
		descriptions, err = communityActivityDescriptions(ctx, svc, groups)
		return err
	})
	if errors.Is(err, domain.ErrInvalid) {
		return mcpToolFailure(w, "VALIDATION", mcpArguments)
	}
	if err != nil {
		return mcpToolFailure(w, "UNAVAILABLE", mcpReadRetry)
	}
	result := communityActivityResult(input.AnalysisType, actor, groups, descriptions)
	result["hasMore"] = next != nil
	if next != nil {
		result["nextCursor"] = *next
	}
	return mcpJSONResult(w, result, false, mcpReadRetry)
}

func communityActivityDescriptions(ctx context.Context, svc app.MCPResourceService, groups []app.MCPActivityGroup) (map[uuid.UUID]string, error) {
	subjects := make(map[uuid.UUID]struct{})
	cards := make(map[app.NativeMessageRef][]uuid.UUID)
	for _, group := range groups {
		for _, row := range group.Rows {
			switch {
			case !communityMessageActivity(row.Type):
				subjects[row.SubjectID] = struct{}{}
			case row.Message != nil:
				cards[*row.Message] = append(cards[*row.Message], row.ID)
			}
		}
	}
	result, err := communityMessageDescriptions(ctx, svc.Comments, cards)
	if err != nil {
		return nil, err
	}
	if len(subjects) != 0 {
		page, err := svc.Boot.Reader.Page(ctx, app.SubtreeQuery{IDs: slices.Collect(maps.Keys(subjects)),
			Selection: app.SpaceSelection{Fields: []string{"id", "displayName", "about", "description"}, Parents: true}}, len(subjects), len(subjects), nil)
		if err != nil {
			return nil, err
		}
		for _, group := range groups {
			for _, row := range group.Rows {
				if !communityMessageActivity(row.Type) {
					result[row.ID] = communityActivityTitle(row, page.Headers)
				}
			}
		}
	}
	return result, nil
}

func communityMessageDescriptions(ctx context.Context, comments *app.NativeCommentsService, cards map[app.NativeMessageRef][]uuid.UUID) (map[uuid.UUID]string, error) {
	result := make(map[uuid.UUID]string)
	if len(cards) == 0 {
		return result, nil
	}
	messages, err := comments.ReadCurrentMessages(ctx, slices.Collect(maps.Keys(cards)))
	if err != nil {
		return nil, err
	}
	for ref, message := range messages {
		if message.Redacted {
			continue
		}
		var content struct{ Body *string }
		if err := json.Unmarshal(message.Payload, &content); err != nil {
			return nil, err
		}
		if content.Body == nil {
			return nil, errors.New("current activity message has no body")
		}
		for _, id := range cards[ref] {
			result[id] = *content.Body
		}
	}
	return result, nil
}

func communityMessageActivity(kind string) bool {
	return kind == "post-comment" || kind == "discussion-comment" || kind == "update-sent"
}

func communityActivityTitle(row app.MCPCommunityActivity, headers app.BootDocument) string {
	h := headers[row.SubjectID]
	if !h.FaceVisible() || h.DisplayName == nil {
		return ""
	}
	name := *h.DisplayName
	switch row.Type {
	case "post-created", "callout-published", "calendar-event-created":
		text := h.Description
		if h.Details.Meta != nil {
			text = h.Details.Meta.Description
		}
		if description := *cmp.Or(text, new(string)); description != "" {
			if row.Type == "calendar-event-created" {
				units := utf16.Encode([]rune(description))
				description = string(utf16.Decode(units[:min(len(units), 100)]))
			}
			return name + " - " + description
		}
	case "callout-link-added":
		if h.ParentID != nil {
			if parent := headers[*h.ParentID]; parent.FaceVisible() && parent.DisplayName != nil {
				return *parent.DisplayName + " - " + name
			}
		}
	}
	return name
}

func communityActivityResult(mode string, actor uuid.UUID, groups []app.MCPActivityGroup, descriptions map[uuid.UUID]string) map[string]any {
	if len(groups) == 0 {
		return map[string]any{"message": "You are not a member of any communities yet.", "hint": "Join spaces to see activity summaries."}
	}
	if mode == "detailed" {
		return detailedCommunityActivity(actor, groups, descriptions)
	}
	if mode == "semantic" {
		return semanticCommunityActivity(actor, groups, descriptions)
	}
	slices.SortStableFunc(groups, func(a, b app.MCPActivityGroup) int { return cmp.Compare(len(b.Rows), len(a.Rows)) })
	return summarizeCommunityActivity(actor, groups)
}

func summarizeCommunityActivity(actor uuid.UUID, groups []app.MCPActivityGroup) map[string]any {
	byType := make(map[string]int)
	spaces := make([]map[string]any, 0, len(groups))
	all, mine := 0, 0
	for _, group := range groups {
		types := make(map[string]int)
		counts := make(map[uuid.UUID]int)
		var people []uuid.UUID
		own := 0
		for _, row := range group.Rows {
			types[row.Type]++
			byType[row.Type]++
			if row.ActorID == actor {
				own++
			}
			if counts[row.ActorID] == 0 {
				people = append(people, row.ActorID)
			}
			counts[row.ActorID]++
		}
		all, mine = all+len(group.Rows), mine+own
		result := map[string]any{"spaceId": group.ID, "spaceName": group.Name, "role": group.Role,
			"activityCount": len(group.Rows), "myActivityCount": own, "recentActivityTypes": types}
		if len(people) > 0 {
			result["mostRecentActivity"] = group.Rows[0].CreatedAt
			slices.SortStableFunc(people, func(a, b uuid.UUID) int { return cmp.Compare(counts[b], counts[a]) })
			top := make([]map[string]any, 0, 3)
			for _, id := range people[:min(len(people), 3)] {
				top = append(top, map[string]any{"userId": id, "count": counts[id]})
			}
			result["topContributors"] = top
		}
		spaces = append(spaces, result)
	}
	hint := "No recent activity in your communities"
	switch {
	case all == 0:
	case mine*10 > all*3:
		hint = "You are highly active in your communities"
	case mine*10 > all:
		hint = "You have moderate engagement in your communities"
	case mine > 0:
		hint = "You have some participation in your communities"
	default:
		hint = "Communities are active but you have not contributed recently"
	}
	if len(groups[0].Rows) > 0 {
		hint += fmt.Sprintf(". Most active: %s (%d activities)", cmp.Or(groups[0].Name, "Unknown"), len(groups[0].Rows))
	}
	return map[string]any{"userId": actor, "totalSpaces": len(groups), "summary": map[string]any{"totalActivities": all, "myActivities": mine, "byType": byType}, "spaces": spaces, "hint": hint}
}

func detailedCommunityActivity(actor uuid.UUID, groups []app.MCPActivityGroup, descriptions map[uuid.UUID]string) map[string]any {
	type card struct {
		ID           uuid.UUID `json:"id"`
		TriggeredBy  uuid.UUID `json:"triggeredBy"`
		SpaceID      uuid.UUID `json:"spaceId"`
		Type         string    `json:"type"`
		Description  string    `json:"description,omitempty"`
		SpaceName    string    `json:"spaceName,omitempty"`
		CreatedDate  time.Time `json:"createdDate"`
		IsMyActivity bool      `json:"isMyActivity"`
		rowID        int64
	}
	all := []card{}
	bySpace := make(map[string][]card)
	for _, group := range groups {
		for _, row := range group.Rows {
			all = append(all, card{ID: row.ID, TriggeredBy: row.ActorID, SpaceID: group.ID, Type: row.Type, Description: descriptions[row.ID],
				SpaceName: group.Name, CreatedDate: row.CreatedAt, IsMyActivity: row.ActorID == actor, rowID: row.RowID})
		}
	}
	slices.SortStableFunc(all, func(a, b card) int {
		if order := b.CreatedDate.Compare(a.CreatedDate); order != 0 {
			return order
		}
		return cmp.Compare(b.rowID, a.rowID)
	})
	for _, item := range all {
		key := cmp.Or(item.SpaceName, item.SpaceID.String())
		bySpace[key] = append(bySpace[key], item)
	}
	return map[string]any{"userId": actor, "totalSpaces": len(groups), "totalActivities": len(all),
		"recentActivities": all[:min(len(all), 50)], "activitiesBySpace": bySpace}
}

type communitySemanticSpace struct {
	Name       string   `json:"name"`
	Role       string   `json:"role"`
	Activity   string   `json:"activity"`
	Types      string   `json:"types"`
	LastActive string   `json:"lastActive,omitempty"`
	Samples    []string `json:"samples"`
	total      int
}

func semanticCommunityActivity(actor uuid.UUID, groups []app.MCPActivityGroup, descriptions map[uuid.UUID]string) map[string]any {
	spaces := make([]communitySemanticSpace, 0, len(groups))
	highlights := make([]string, 0, 20)
	types := make([]string, 0)
	all, mine := 0, 0
	for _, group := range groups {
		groupTypes := []string{}
		samples := make([]string, 0, 3)
		own := 0
		for _, row := range group.Rows {
			if !slices.Contains(groupTypes, row.Type) {
				groupTypes = append(groupTypes, row.Type)
			}
			if !slices.Contains(types, row.Type) {
				types = append(types, row.Type)
			}
			if row.ActorID == actor {
				own++
			}
			if description := descriptions[row.ID]; description != "" {
				if len(samples) < 3 {
					samples = append(samples, description)
				}
				if len(highlights) < 20 {
					highlights = append(highlights, description)
				}
			}
		}
		entry := communitySemanticSpace{Name: cmp.Or(group.Name, group.ID.String()), Role: group.Role,
			Activity: fmt.Sprintf("%d total, %d by you", len(group.Rows), own), Types: strings.Join(groupTypes, ", "), Samples: samples, total: len(group.Rows)}
		if len(group.Rows) > 0 {
			entry.LastActive = group.Rows[0].CreatedAt.UTC().Format(time.DateOnly)
		}
		spaces = append(spaces, entry)
		all, mine = all+len(group.Rows), mine+own
	}
	// Highlights follow membership scan order; only the displayed spaces are ranked.
	slices.SortStableFunc(spaces, func(a, b communitySemanticSpace) int { return cmp.Compare(b.total, a.total) })
	hints := []string{fmt.Sprintf("Your participation rate: %.0f%%", math.Round(100*float64(mine)/float64(max(1, all))))}
	if len(spaces) > 1 {
		hint := "Activity distributed across multiple spaces"
		if spaces[0].total*2 > all {
			hint = "Activity concentrated in " + spaces[0].Name
		}
		hints = append(hints, hint)
	}
	for _, hint := range []struct{ kind, text string }{{"post-created", "Includes post creation activity"},
		{"whiteboard-created", "Includes collaborative whiteboard activity"}, {"member-joined", "New members joining communities"}} {
		if slices.Contains(types, hint.kind) {
			hints = append(hints, hint.text)
		}
	}
	return map[string]any{"stats": map[string]any{"spaces": len(groups), "totalActivities": all, "myActivities": mine, "activityTypes": types},
		"interpretation": hints, "spaces": spaces, "recentHighlights": highlights}
}
