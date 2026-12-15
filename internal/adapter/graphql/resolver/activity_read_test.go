package resolver

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestActivityModelMasksDocumentPostAndCollection(t *testing.T) {
	document, post, collection := uuid.New(), uuid.New(), uuid.New()
	row := app.ActivityRow{SubjectID: document}
	for _, tt := range []struct {
		name                string
		post, collection    []string
		wantPost, wantOuter bool
	}{
		{"holding post lacks READ", []string{"READ_META"}, []string{"READ"}, false, false},
		{"both posts readable", []string{"READ"}, []string{"READ"}, true, true},
		{"collection lacks READ", []string{"READ"}, []string{"READ_META"}, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			headers := app.BootDocument{
				document: {ID: document, Type: "document", ParentID: &post, Privileges: []string{"READ"},
					Details: app.NodeDetails{BootSupported: true}},
				post: {ID: post, Type: "post", Privileges: tt.post,
					Details: app.NodeDetails{ParentPostID: &collection}},
				collection: {ID: collection, Type: "post", Privileges: tt.collection},
			}
			activity, err := activityModel(row, headers)
			require.NoError(t, err)
			require.NotNil(t, activity.Subject)
			if !tt.wantPost {
				require.Nil(t, activity.ParentPost)
				return
			}
			require.NotNil(t, activity.ParentPost)
			require.Equal(t, post, activity.ParentPost.ID)
			if tt.wantOuter {
				require.NotNil(t, activity.ParentPost.ParentPost)
				require.Equal(t, collection, activity.ParentPost.ParentPost.ID)
			} else {
				require.Nil(t, activity.ParentPost.ParentPost)
			}
		})
	}
}
