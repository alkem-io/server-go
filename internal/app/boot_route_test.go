package app

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestBootURLUsesProjectedTypedParts(t *testing.T) {
	root, sub, opportunity, post, response, document, pack, template, body, actor := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	headers := map[uuid.UUID]*NodeHeader{
		root:        {ID: root, URLParts: []string{"root"}, URLRoot: true},
		sub:         {ID: sub, ParentID: &root, URLParts: []string{"challenges", "sub"}},
		opportunity: {ID: opportunity, ParentID: &sub, URLParts: []string{"opportunities", "opportunity"}},
		post:        {ID: post, ParentID: &opportunity, URLParts: []string{"collaboration", "callout"}},
		response:    {ID: response, ParentID: &post, URLParts: []string{"posts", "response"}},
		document:    {ID: document, ParentID: &response, URLParts: []string{"memo"}},
		pack:        {ID: pack, URLParts: []string{"innovation-packs", "pack"}, URLRoot: true},
		template:    {ID: template, ParentID: &pack, URLParts: []string{"template"}},
		body:        {ID: body, ParentID: &template, URLParts: []string{"body"}},
		actor:       {ID: actor, ParentID: &pack, URLParts: []string{"vc", "actor"}, URLRoot: true},
	}
	for _, test := range []struct {
		id   uuid.UUID
		want string
	}{
		{root, "/root"},
		{sub, "/root/challenges/sub"},
		{opportunity, "/root/challenges/sub/opportunities/opportunity"},
		{document, "/root/challenges/sub/opportunities/opportunity/collaboration/callout/posts/response/memo"},
		{template, "/innovation-packs/pack/template"},
		{body, "/innovation-packs/pack/template/body"},
		{actor, "/vc/actor"},
	} {
		t.Run(test.want, func(t *testing.T) {
			got := headers[test.id].URL(headers)
			require.NotNil(t, got)
			require.Equal(t, test.want, *got)
		})
	}
}

func TestBootURLHasExplicitAbsenceWithoutAnAddressableAncestry(t *testing.T) {
	parent, child := uuid.New(), uuid.New()
	headers := map[uuid.UUID]*NodeHeader{
		parent: {ID: parent},
		child:  {ID: child, ParentID: &parent, URLParts: []string{"memo"}},
	}
	require.Nil(t, headers[parent].URL(headers))
	require.Nil(t, headers[child].URL(headers))
	delete(headers, parent)
	require.Nil(t, headers[child].URL(headers))
	var missing *NodeHeader
	require.Nil(t, missing.URL(headers))
}

// The platform is its own parent; the upward URL walk ends there, from the platform and from a deep
// node under it, instead of looping.
func TestBootURLWalkStopsAtTheSelfParentedPlatform(t *testing.T) {
	platform, forum, category := uuid.New(), uuid.New(), uuid.New()
	headers := map[uuid.UUID]*NodeHeader{
		platform: {ID: platform, ParentID: &platform, URLParts: []string{"platform"}},
		forum:    {ID: forum, ParentID: &platform, URLParts: []string{"forum"}},
		category: {ID: category, ParentID: &forum, URLParts: []string{"category"}},
	}
	require.Nil(t, headers[platform].URL(headers))
	require.Nil(t, headers[category].URL(headers))
}
