package resolver

import (
	"bytes"
	"slices"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// bootForumNode is a forum or forum category as its document, any other remaining type as a GenericNode; null when its
// face is not visible.
func bootForumNode(n *app.NodeHeader, headers app.BootDocument) (model.Node, error) {
	switch {
	case !n.FaceVisible():
		return nil, nil
	case n.Type == "forum":
		return bootForum(n, headers)
	case n.Type == "forum_category":
		return bootForumCategory(n, headers)
	}
	return genericNode(n), nil
}

// bootForum is a Forum document: its categories are null without its READ, otherwise every readable
// one that is not archived, in fixed-id order, each with its readable posts.
func bootForum(n *app.NodeHeader, headers app.BootDocument) (*model.Forum, error) {
	result := &model.Forum{ID: n.ID, EntityType: n.Type, Can: &model.ForumCan{Privileges: orEmpty(n.Privileges)}}
	if !n.Has("READ") {
		return result, nil
	}
	result.Categories = []model.ForumCategory{}
	for _, child := range forumChildren(n, headers, "forum_category") {
		if child.Archived {
			continue
		}
		category, err := bootForumCategory(child, headers)
		if err != nil {
			return nil, err
		}
		result.Categories = append(result.Categories, *category)
	}
	return result, nil
}

// bootForumCategory is a ForumCategory document: without its READ, archived and posts are null (masked);
// otherwise archived is its type's declaration of it and posts every readable one.
func bootForumCategory(n *app.NodeHeader, headers app.BootDocument) (*model.ForumCategory, error) {
	if n.Handle == nil {
		return nil, domain.ErrUnavailable
	}
	result := &model.ForumCategory{ID: n.ID, EntityType: n.Type, Handle: *n.Handle, Can: &model.ForumCan{Privileges: orEmpty(n.Privileges)}}
	if !n.Has("READ") {
		return result, nil
	}
	result.Archived = &n.Archived
	result.Posts = []model.Post{}
	for _, child := range forumChildren(n, headers, "post") {
		post, err := bootPost(child, headers)
		if err != nil {
			return nil, err
		}
		if post != nil { // a post faced without READ is not listed
			result.Posts = append(result.Posts, *post)
		}
	}
	return result, nil
}

// forumChildren is a node's direct children of one type the page faces, in id order.
func forumChildren(n *app.NodeHeader, headers app.BootDocument, entityType string) []*app.NodeHeader {
	children := []*app.NodeHeader{}
	for _, header := range headers {
		if header.ParentID != nil && *header.ParentID == n.ID && header.Type == entityType && header.FaceVisible() {
			children = append(children, header)
		}
	}
	slices.SortFunc(children, func(a, b *app.NodeHeader) int { return bytes.Compare(a.ID[:], b.ID[:]) })
	return children
}
