package app_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// Legacy poll.service.ts:210-267 row by row: two options, three voters, 2/1 split.
func TestPollResultsFollowLegacyVisibilityMatrix(t *testing.T) {
	a, b, me := uuid.New(), uuid.New(), uuid.New()
	poll := func(visibility, detail string, voted bool) app.PollDocument {
		p := app.PollDocument{ResultsVisible: visibility, ResultsDetail: detail, Voters: 3, Options: []app.PollChoice{
			{ID: a, Votes: 2, VoterIDs: []uuid.UUID{me, uuid.New()}}, {ID: b, Votes: 1, VoterIDs: []uuid.UUID{uuid.New()}}}}
		if voted {
			p.MyVotes = []uuid.UUID{a}
		}
		return p
	}
	type want struct {
		total                bool
		count, percent, list bool
	}
	for _, c := range []struct {
		visibility, detail string
		voted              bool
		want               want
	}{
		{"visible", "full", false, want{true, true, true, true}},
		{"visible", "percentage", false, want{true, false, true, false}},
		{"visible", "count", false, want{true, true, false, false}},
		{"hidden", "full", false, want{false, false, false, false}},
		{"hidden", "full", true, want{true, true, true, true}},
		{"total-only", "full", false, want{true, false, false, false}},
		{"total-only", "count", true, want{true, true, false, false}},
	} {
		total, options := app.PollResults(poll(c.visibility, c.detail, c.voted))
		require.Equal(t, c.want.total, total != nil, c)
		require.Equal(t, c.want.count, options[0].Count != nil, c)
		require.Equal(t, c.want.percent, options[0].Percentage != nil, c)
		require.Equal(t, c.want.list, options[0].Voters != nil, c)
		require.Equal(t, c.voted, options[0].Mine, c)
		require.False(t, options[1].Mine, c)
		if c.want.percent {
			require.Equal(t, 67, *options[0].Percentage)
			require.Equal(t, 33, *options[1].Percentage)
		}
	}
	empty := poll("visible", "full", false)
	empty.Voters, empty.Options[0].Votes, empty.Options[1].Votes = 0, 0, 0
	_, options := app.PollResults(empty)
	require.Nil(t, options[0].Percentage) // no denominator
	require.Equal(t, 0, *options[0].Count)
}

// Legacy calendar.event.calendar-links.ts: timed instants in UTC; an all-day end is the day after the last day.

// A poll's stored settings omit what they leave at the declared default (attribute_type_settings core/poll_option).
func TestPollAppliesTheDeclaredDefaults(t *testing.T) {
	yes := uuid.New()
	poll, err := (app.PollDocument{Settings: []byte(`{"question":"Which?"}`), Voters: 1, Options: []app.PollChoice{{ID: yes, Value: "Yes", Votes: 1}}}).WithSettings()
	require.NoError(t, err)
	require.Equal(t, "Which?", poll.Question)
	require.Equal(t, []string{"open", "visible", "full"}, []string{poll.Status, poll.ResultsVisible, poll.ResultsDetail})
	require.Equal(t, 1, poll.Voters)
	require.Len(t, poll.Options, 1)
	hidden, err := (app.PollDocument{Settings: []byte(`{"status":"closed","results_visibility":"hidden","results_detail":"count"}`)}).WithSettings()
	require.NoError(t, err)
	require.Equal(t, []string{"closed", "hidden", "count"}, []string{hidden.Status, hidden.ResultsVisible, hidden.ResultsDetail})
	_, err = (app.PollDocument{Settings: []byte(`[]`)}).WithSettings()
	require.Error(t, err)
}

func TestCalendarLinksFollowLegacyFormats(t *testing.T) {
	timed := app.CalendarLinks(app.CalendarEvent{Title: "Team sync", Description: "a & b", Location: "Delft",
		Start: time.Date(2026, 3, 2, 9, 30, 0, 0, time.UTC), End: time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)})
	require.Equal(t, "https://calendar.google.com/calendar/render?action=TEMPLATE&text=Team%20sync&dates=20260302T093000Z/20260302T100000Z&details=a%20%26%20b&location=Delft", timed[0].URL)
	require.Equal(t, "https://outlook.office.com/calendar/deeplink/compose?subject=Team%20sync&startdt=2026-03-02T09:30:00.000Z&enddt=2026-03-02T10:00:00.000Z&body=a%20%26%20b&location=Delft", timed[1].URL)
	allDay := app.CalendarLinks(app.CalendarEvent{Title: "Retreat", AllDay: true,
		Start: time.Date(2026, 3, 30, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC)})
	require.Contains(t, allDay[0].URL, "&dates=20260330/20260401&")
	require.Contains(t, allDay[1].URL, "&startdt=2026-03-30&enddt=2026-04-01&")
	require.True(t, strings.HasSuffix(allDay[1].URL, "&allday=true"))
	require.Equal(t, []string{"google", "outlook"}, []string{allDay[0].Provider, allDay[1].Provider})
}

// Legacy converts the event description by rendering its markdown to HTML (inline HTML as elements) and taking the text.
func TestMarkdownPlainTextIsTheRenderedText(t *testing.T) {
	for markdown, want := range map[string]string{
		"":    "",
		"   ": "",
		"**Bold** and _em_ &amp; [link](https://x.test)":         "Bold and em & link",
		"Line one<br>still one\n\n\n\nPara <strong>two</strong>": "Line onestill one\nPara two",
		"# Title\n\n- one\n- two":                                "Title\none\ntwo",
	} {
		got, err := app.MarkdownPlainText(markdown)
		require.NoError(t, err)
		require.Equal(t, want, got, markdown)
	}
}

// An event's calendar: an all-day event's dates (no end: its first day), a timed event's instants (no end: no duration).
func TestEventCalendarFromItsOneSchedulePair(t *testing.T) {
	day, description := "2026-12-01", "**Agenda**"
	allDay, err := app.EventDocument{StartsOn: &day, Title: "Day", Description: &description}.Calendar()
	require.NoError(t, err)
	require.True(t, allDay.AllDay)
	require.Equal(t, allDay.Start, allDay.End)
	require.Equal(t, "Agenda", allDay.Description)
	start := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	timed, err := app.EventDocument{StartsAt: &start, Title: "Timed"}.Calendar()
	require.NoError(t, err)
	require.False(t, timed.AllDay)
	require.Equal(t, start, timed.End)
	_, err = app.EventDocument{Title: "None"}.Calendar()
	require.Error(t, err)
	bad := "2026-13-40"
	_, err = app.EventDocument{StartsOn: &bad}.Calendar()
	require.Error(t, err)
}

// Legacy formatLocation (calendar.event.calendar-links.ts): the non-blank address parts in order, joined by ", ".
func TestEventLocationJoinsTheAddressPartsAsLegacy(t *testing.T) {
	full := app.EventLocation([]byte(`{"addressLine1":"Main 1","addressLine2":" ","city":"Amsterdam","stateOrProvince":"",` +
		`"postalCode":"1011","country":"NL","geoLocation":{"latitude":52.37}}`))
	require.Equal(t, "Main 1, Amsterdam, 1011, NL", *full)
	// the column holds any JSON its writers accept: another shape gives no location, never an error
	for _, stored := range []string{"", `{}`, `{"city":"  "}`, `{"city":7}`, `"Amsterdam"`, `[1]`, `null`} {
		require.Nil(t, app.EventLocation([]byte(stored)), stored)
	}
	require.Equal(t, "NL", *app.EventLocation([]byte(`{"city":7,"postalCode":1011,"country":"NL"}`)))
	city := "Utrecht"
	event, err := app.EventDocument{StartsAt: new(time.Now()), Location: &city}.Calendar()
	require.NoError(t, err)
	require.Equal(t, city, event.Location)
}
