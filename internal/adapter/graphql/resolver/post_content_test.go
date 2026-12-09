package resolver

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// Each content kind maps its stored values to its arm; an arm without values (a documentless post) answers null.
func TestPostContentMapsEachArm(t *testing.T) {
	link, image := uuid.New(), uuid.New()
	got, err := postContent(app.ActorLink{ID: link, Role: "cta", URI: "https://cta.example"}, nil)
	require.NoError(t, err)
	require.Equal(t, "https://cta.example", got.(*model.LinkContent).Link.URI)
	got, err = postContent([]app.PostGalleryItem{{ID: image, Mime: "image/png", Size: 4}}, nil)
	require.NoError(t, err)
	require.Equal(t, "/api/files/"+image.String(), got.(*model.GalleryContent).Images[0].File.URL)
	got, err = postContent(app.PollDocument{Question: "Q", Status: "closed"}, nil)
	require.NoError(t, err)
	poll := got.(*model.PollContent)
	require.Equal(t, model.PollStatusClosed, poll.Status)
	require.Equal(t, []uuid.UUID{}, poll.MyVotes)
	dayOne, dayTwo := "2026-12-01", "2026-12-02"
	got, err = postContent(app.EventDocument{StartsOn: &dayOne, EndsOn: &dayTwo, Title: "Fair", RollUp: true}, nil)
	require.NoError(t, err)
	event := got.(*model.EventContent)
	require.True(t, event.AllDay)
	require.True(t, event.RollUp)
	require.Equal(t, "2026-12-02", event.EndsOn.Format("2006-01-02"))
	require.Len(t, event.CalendarLinks, 2)
	require.Nil(t, event.Location)
	got, err = postContent(nil, nil)
	require.NoError(t, err)
	require.Nil(t, got)
	_, err = postContent(app.EventDocument{Title: "no schedule"}, nil)
	require.Error(t, err)
	questions := json.RawMessage(`[{"question":"Why?"}]`)
	got, err = postContent(app.PostFormContent{Questions: questions, ResponseCount: 2, MyCount: 1}, nil)
	require.NoError(t, err)
	require.Equal(t, &model.FormContent{Questions: questions, ResponseCount: 2, MyResponseCount: 1}, got)
	answers := json.RawMessage(`[{"question":"Why?","answer":"Because"}]`)
	got, err = postContent(app.PostFormResponseContent{Answers: answers}, nil)
	require.NoError(t, err)
	require.Equal(t, answers, got.(*model.FormResponseContent).Answers)
	settings := json.RawMessage(`{"view":"cards"}`)
	got, err = postContent(app.PostContributorsContent{Settings: settings}, nil)
	require.NoError(t, err)
	require.Equal(t, &model.ContributorsContent{Settings: settings}, got, "settings-only projection")
	// a content document by its own READ (unreadable or missing, the content is null)
	doc := uuid.New()
	readable := app.BootDocument{doc: &app.NodeHeader{ID: doc, Type: "document", Privileges: []string{"READ"}, Details: app.NodeDetails{BootSupported: true},
		Document: &app.DocumentFace{DocType: "memo", Role: "content", Privileges: []string{"READ"}}}}
	got, err = postContent(app.PostContentDocument(doc), readable)
	require.NoError(t, err)
	require.Equal(t, doc, got.(*model.DocumentContent).Document.ID)
	hidden := app.BootDocument{doc: &app.NodeHeader{ID: doc, Type: "document", Privileges: []string{"READ_META"}}}
	for _, headers := range []app.BootDocument{hidden, {}} {
		got, err = postContent(app.PostContentDocument(doc), headers)
		require.NoError(t, err)
		require.Nil(t, got)
	}
	_, err = postContent(app.PostFormResponseContent{}, nil)
	require.ErrorIs(t, err, domain.ErrUnavailable, "a submission without its answers is an error")
}
