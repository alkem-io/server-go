package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yuin/goldmark/v2/parser"
	gmhtml "github.com/yuin/goldmark/v2/renderer/html"
	"golang.org/x/net/html"
)

// PostContentDocument is the stored entity reference for the document union arm.
type PostContentDocument uuid.UUID

type PostGalleryItem struct {
	ID   uuid.UUID
	Mime string
	Size int64
	Alt  *string
}

type PostContributorsContent struct {
	SelectedIDs    []uuid.UUID // ordered custom references, for an editor only
	Settings       json.RawMessage
	Entries        []PostContributor
	Counts         []PostContributorCount
	ReferencesOnly bool
}

type PostContributor struct {
	ActorID    uuid.UUID
	ActorType  string
	Lead       bool
	JoinedDate *time.Time
}

type PostContributorCount struct {
	Type  string
	Count int
}

// PostSpacesContent is a spaces post's collection: the admitted space ids in order, and whether a CUSTOM selection
// withheld a space of the host's account from the reader.
type PostSpacesContent struct {
	SelectedIDs     []uuid.UUID // ordered custom references, for an editor only
	Settings        json.RawMessage
	Spaces          []uuid.UUID
	HasHiddenSpaces bool
}

type PostFormContent struct {
	Questions              json.RawMessage
	ResponseCount, MyCount int
}

type PostFormResponseContent struct{ Answers any }

// PollDocument is a poll post's stored state as the posts read projects it: the core.poll_option choice set's
// settings, its options with their raw tallies, and whether the reading actor has voted.
type PollDocument struct {
	Question       string          `json:"question"`
	Status         string          `json:"status"`
	Deadline       *time.Time      `json:"deadline"`
	Settings       json.RawMessage `json:"settings"`
	ResultsVisible string          `json:"results_visibility"` // hidden | total-only | visible
	ResultsDetail  string          `json:"results_detail"`     // percentage | count | full
	Voters         int             `json:"voters"`             // distinct voting actors
	Options        []PollChoice    `json:"options"`
	MyVotes        []uuid.UUID     `json:"my_votes"`
}

type PollChoice struct {
	ID        uuid.UUID   `json:"id"`
	Value     string      `json:"value"`
	SortOrder int         `json:"sort_order"`
	Votes     int         `json:"votes"`
	VoterIDs  []uuid.UUID `json:"voter_ids"` // nil unless the reader may name voters
}

// PollOptionResult is one option as the reading actor may see it; nil means hidden.
type PollOptionResult struct {
	PollChoice
	Count, Percentage *int
	Voters            []uuid.UUID
	Mine              bool
}

// PollResults applies legacy's visibility matrix (server poll.service.ts:189-191, :210-243, :255-267): results show when
// visible, or hidden/total-only after the actor voted; percentage detail hides counts and voters, count detail hides
// percentages and voters, full shows all; the total is hidden only when hidden and not voted; a zero total has no percentage.
func PollResults(p PollDocument) (total *int, options []PollOptionResult) {
	voted := len(p.MyVotes) > 0
	show := p.ResultsVisible == "visible" || voted && (p.ResultsVisible == "hidden" || p.ResultsVisible == "total-only")
	if p.ResultsVisible != "hidden" || voted {
		total = &p.Voters
	}
	options = make([]PollOptionResult, len(p.Options))
	for i, o := range p.Options {
		r := PollOptionResult{PollChoice: o, Mine: slices.Contains(p.MyVotes, o.ID)}
		if show {
			count := o.Votes
			if p.ResultsDetail != "percentage" {
				r.Count = &count
			}
			if p.ResultsDetail != "count" && p.Voters > 0 {
				percentage := int(math.Round(float64(o.Votes) / float64(p.Voters) * 100))
				r.Percentage = &percentage
			}
			if p.ResultsDetail == "full" {
				r.Voters = o.VoterIDs
			}
		}
		options[i] = r
	}
	return total, options
}

// WithSettings applies a poll option set's stored settings over its declared defaults.
func (p PollDocument) WithSettings() (PollDocument, error) {
	settings := PollDocument{Status: "open", ResultsVisible: "visible", ResultsDetail: "full"}
	if len(p.Settings) > 0 {
		if err := json.Unmarshal(p.Settings, &settings); err != nil {
			return PollDocument{}, err
		}
	}
	p.Question, p.Status, p.Deadline = settings.Question, settings.Status, settings.Deadline
	p.ResultsVisible, p.ResultsDetail = settings.ResultsVisible, settings.ResultsDetail
	return p, nil
}

// CalendarEvent is what an event's add-to-calendar links carry.
type CalendarEvent struct {
	Title, Description, Location string
	Start, End                   time.Time // a timed event's instants, or an all-day event's first and last day
	AllDay                       bool
}

type CalendarLink struct {
	Provider, URL string
}

// CalendarLinks builds legacy's add-to-calendar links (server calendar.event.calendar-links.ts generateCalendarUrls and
// formatDatesForCalendar): an all-day end is exclusive, the day after the last covered day.
func CalendarLinks(e CalendarEvent) []CalendarLink {
	title, details, location := url.QueryEscape(e.Title), url.QueryEscape(e.Description), url.QueryEscape(e.Location)
	google := e.Start.UTC().Format("20060102T150405Z") + "/" + e.End.UTC().Format("20060102T150405Z")
	outlookStart, outlookEnd, allDay := e.Start.UTC().Format("2006-01-02T15:04:05.000Z"), e.End.UTC().Format("2006-01-02T15:04:05.000Z"), ""
	if e.AllDay {
		end := e.End.AddDate(0, 0, 1)
		google = e.Start.Format("20060102") + "/" + end.Format("20060102")
		outlookStart, outlookEnd, allDay = e.Start.Format(time.DateOnly), end.Format(time.DateOnly), "&allday=true"
	}
	escape := func(s string) string { return strings.ReplaceAll(s, "+", "%20") } // encodeURIComponent, not form encoding
	return []CalendarLink{
		{"google", "https://calendar.google.com/calendar/render?action=TEMPLATE&text=" + escape(title) + "&dates=" + google +
			"&details=" + escape(details) + "&location=" + escape(location)},
		{"outlook", "https://outlook.office.com/calendar/deeplink/compose?subject=" + escape(title) + "&startdt=" + outlookStart +
			"&enddt=" + outlookEnd + "&body=" + escape(details) + "&location=" + escape(location) + allDay},
	}
}

// EventDocument is an event post's stored schedule: exactly one pair, a timed instant pair with its IANA zone or an
// all-day date pair (post CHECK), its roll-up flag and type, and the post's title, description and location for the calendar.
type EventDocument struct {
	StartsAt    *time.Time `json:"starts_at"`
	EndsAt      *time.Time `json:"ends_at"`
	StartsOn    *string    `json:"starts_on"`
	EndsOn      *string    `json:"ends_on"`
	Timezone    *string    `json:"timezone"`
	RollUp      bool       `json:"roll_up"`
	Type        *string    `json:"type"`
	Title       string     `json:"title"`
	Description *string    `json:"description"`
	Location    *string    `json:"location"`
}

// EventLocation is legacy's formatLocation (calendar.event.calendar-links.ts): the stored profile location's address
// parts that are non-blank strings, joined by ", "; nil when none is. The column holds whatever JSON its writers
// accept, so a value of another shape gives no location rather than a failed read.
func EventLocation(stored []byte) *string {
	var l map[string]any
	_ = json.Unmarshal(stored, &l) // not an object: no parts
	parts := []string{}
	for _, key := range []string{"addressLine1", "addressLine2", "city", "stateOrProvince", "postalCode", "country"} {
		if part, ok := l[key].(string); ok && strings.TrimSpace(part) != "" {
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 {
		return nil
	}
	location := strings.Join(parts, ", ")
	return &location
}

// Days reads an all-day event's first and last day; an event without an end covers its first day only.
func (e EventDocument) Days() (first, last *time.Time, err error) {
	if e.StartsOn == nil {
		return nil, nil, nil
	}
	start, err := time.Parse(time.DateOnly, *e.StartsOn)
	if err != nil {
		return nil, nil, fmt.Errorf("event start day: %w", err)
	}
	end := start
	if e.EndsOn != nil {
		if end, err = time.Parse(time.DateOnly, *e.EndsOn); err != nil {
			return nil, nil, fmt.Errorf("event end day: %w", err)
		}
	}
	return &start, &end, nil
}

// Calendar is the event as its add-to-calendar links carry it: the description as plain text, a timed event without an
// end lasting no time.
func (e EventDocument) Calendar() (CalendarEvent, error) {
	description := ""
	if e.Description != nil {
		plain, err := MarkdownPlainText(*e.Description)
		if err != nil {
			return CalendarEvent{}, err
		}
		description = plain
	}
	event := CalendarEvent{Title: e.Title, Description: description}
	if e.Location != nil {
		event.Location = *e.Location
	}
	first, last, err := e.Days()
	switch {
	case err != nil:
		return CalendarEvent{}, err
	case first != nil:
		event.Start, event.End, event.AllDay = *first, *last, true
	case e.StartsAt != nil:
		event.Start, event.End = *e.StartsAt, *e.StartsAt
		if e.EndsAt != nil {
			event.End = *e.EndsAt
		}
	default:
		return CalendarEvent{}, errors.New("event without a schedule")
	}
	return event, nil
}

var blankLines = regexp.MustCompile(`\n\s*\n`)

// MarkdownPlainText is legacy's convertMarkdownToPlainText (library/markdown/markdown.to.plaintext.ts): the markdown
// rendered to HTML with its inline HTML as elements, the text content with entities decoded, blank lines collapsed, trimmed.
func MarkdownPlainText(markdown string) (string, error) {
	if strings.TrimSpace(markdown) == "" {
		return "", nil
	}
	source := []byte(markdown)
	var rendered bytes.Buffer
	if err := gmhtml.New(gmhtml.WithUnsafe()).Render(&rendered, source, parser.New().Parse(source)); err != nil {
		return "", err
	}
	tokens := html.NewTokenizer(&rendered)
	var text strings.Builder
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			if !errors.Is(tokens.Err(), io.EOF) {
				return "", tokens.Err()
			}
			return strings.TrimSpace(blankLines.ReplaceAllString(text.String(), "\n")), nil
		case html.TextToken:
			text.Write(tokens.Text())
		}
	}
}
