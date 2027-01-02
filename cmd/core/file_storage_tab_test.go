package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

const storageTabDocument = `query($resource:UUID!,$subspaces:Boolean,$first:Int,$after:String){
 files(resource:$resource,includeSubspaces:$subspaces,first:$first,after:$after){totalCount
  pageInfo{hasNextPage hasPreviousPage endCursor}
  edges{cursor node{id url mime size name createdAt uploadedBy{id} folder{id ... on Space{about{displayName}} ... on Post{about{displayName}}} can{delete}}}}}`

type storageTab struct {
	Files struct {
		TotalCount int
		PageInfo   struct {
			HasNextPage, HasPreviousPage bool
			EndCursor                    *string
		}
		Edges []struct {
			Node struct {
				ID         uuid.UUID
				URL        string
				Name       *string
				CreatedAt  *time.Time
				UploadedBy *struct{ ID uuid.UUID }
				Folder     *struct {
					ID    uuid.UUID
					About struct{ DisplayName string }
				}
				Can struct{ Delete bool }
			}
		}
	}
}

func (f *fileFixture) storageTab(t *testing.T, actor uuid.UUID, variables map[string]any) (storageTab, fileAnswer) {
	t.Helper()
	answer := f.do(t, actor, storageTabDocument, variables)
	var tab storageTab
	if len(answer.Errors) == 0 {
		require.NoError(t, json.Unmarshal(answer.Data, &tab))
	}
	return tab, answer
}

func listedIDs(tab storageTab) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(tab.Files.Edges))
	for _, edge := range tab.Files.Edges {
		ids = append(ids, edge.Node.ID)
	}
	return ids
}

// TestStorageTabListsFilesUnderTheirItems is a witness over core's served GraphQL: a
// space administrator sees each live file under the item it was uploaded for, a never-attached upload included, with
// its name and the delete answer; a reader sees the files they may read, folder null and the name only of their own uploads;
// the sender of a chat attachment has can.delete false; a deleted file and a document's content are not listed; a subspace's
// files only when asked; pages follow upload order with opaque cursors and a stable total; an outsider sees the space absent.
func TestStorageTabListsFilesUnderTheirItems(t *testing.T) {
	t.Parallel()
	f := newFileFixture(t)
	var sub, room uuid.UUID
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,'Sub files','{"allow_subspaces":false,"allow_callouts":false,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',NULL,$3)`,
			f.space, "sub-"+uuid.NewString(), f.admin).Scan(&sub); err != nil {
			return err
		}
		return tx.QueryRow(t.Context(), `WITH e AS MATERIALIZED (SELECT create_entity_with_profile('room',$1,NULL,'Comments',p_created_by=>$2) AS id)
 INSERT INTO room(id,kind) SELECT id,'comments' FROM e RETURNING id`, f.post, f.admin).Scan(&room)
	}))
	notes := f.upload(t, f.space, f.member, "application/pdf", 0, 0)
	require.Empty(t, f.attach(t, f.member, f.space, notes, "attachment", nil))
	// A file whose last use ended has no row; an upload not attached yet is listed.
	staged := f.upload(t, f.post, f.admin, "image/png", 400, 400)
	deleted := f.upload(t, f.space, f.member, "application/pdf", 0, 0)
	require.Empty(t, f.attach(t, f.member, f.space, deleted, "attachment", nil))
	const deleteFile = `mutation($id:UUID!){deleteFile(id:$id){deletedId parent{id}}}`
	require.Equal(t, []string{"NOT_FOUND"}, f.do(t, f.outsider, deleteFile, map[string]any{"id": deleted}).codes(), "a reader without READ")
	removed := f.do(t, f.member, deleteFile, map[string]any{"id": deleted})
	require.Empty(t, removed.Errors)
	var deletion struct {
		DeleteFile struct {
			DeletedID uuid.UUID `json:"deletedId"`
			Parent    *struct{ ID uuid.UUID }
		}
	}
	require.NoError(t, json.Unmarshal(removed.Data, &deletion))
	require.Equal(t, deleted, deletion.DeleteFile.DeletedID)
	require.NotNil(t, deletion.DeleteFile.Parent)
	require.Equal(t, f.space, deletion.DeleteFile.Parent.ID, "the item the file was listed under")
	require.Equal(t, []string{"NOT_FOUND"}, f.do(t, f.member, deleteFile, map[string]any{"id": deleted}).codes(), "a deleted file is closed to its creator too")
	content := f.upload(t, f.space, f.admin, "application/pdf", 0, 0)
	inSubspace := f.upload(t, sub, f.admin, "application/pdf", 0, 0)
	require.Empty(t, f.attach(t, f.admin, sub, inSubspace, "attachment", nil))
	chat := f.upload(t, f.post, f.member, "image/png", 0, 0)
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica;
 INSERT INTO document(id,doc_type,content_file_id) VALUES(gen_random_uuid(),'office_text','`+content.String()+`');
 INSERT INTO message(scope_id,origin_server_ts,kind_id,payload,media_file_id,media_locator_id)
  VALUES('`+room.String()+`',1,gen_random_uuid(),'{}','`+chat.String()+`',gen_random_uuid());
 UPDATE file SET attachment_state='attached',owner_entity_id='`+room.String()+`' WHERE id='`+chat.String()+`'`)
		return err
	}))

	tab, answer := f.storageTab(t, f.admin, map[string]any{"resource": f.space})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.Equal(t, []uuid.UUID{notes, staged, chat}, listedIDs(tab), "upload order; deleted, content and subspace files not listed")
	require.Equal(t, 3, tab.Files.TotalCount)
	byID := map[uuid.UUID]int{}
	for i, edge := range tab.Files.Edges {
		byID[edge.Node.ID] = i
		require.NotNil(t, edge.Node.Name, "a FILE_DELETE holder on the bucket's owner sees the upload name")
		require.NotNil(t, edge.Node.CreatedAt)
		require.Equal(t, "/api/files/"+edge.Node.ID.String(), edge.Node.URL)
		require.NotNil(t, edge.Node.Folder, "a storage administrator sees the item")
	}
	listed := func(id uuid.UUID) int { return byID[id] }
	require.Equal(t, f.space, tab.Files.Edges[listed(notes)].Node.Folder.ID)
	require.Equal(t, f.post, tab.Files.Edges[listed(staged)].Node.Folder.ID, "listed under the item it was uploaded for")
	require.Equal(t, "Gallery post", tab.Files.Edges[listed(staged)].Node.Folder.About.DisplayName)
	require.Equal(t, f.member, tab.Files.Edges[listed(notes)].Node.UploadedBy.ID)
	require.True(t, tab.Files.Edges[listed(notes)].Node.Can.Delete)
	require.True(t, tab.Files.Edges[listed(staged)].Node.Can.Delete)
	require.False(t, tab.Files.Edges[listed(chat)].Node.Can.Delete, "a chat attachment lives and dies with its message")

	tab, answer = f.storageTab(t, f.admin, map[string]any{"resource": f.space, "subspaces": true})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.Equal(t, []uuid.UUID{notes, staged, inSubspace, chat}, listedIDs(tab))

	tab, answer = f.storageTab(t, f.member, map[string]any{"resource": f.space})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.Equal(t, []uuid.UUID{notes, chat}, listedIDs(tab), "a reader lists what they may read")
	for _, edge := range tab.Files.Edges {
		require.Nil(t, edge.Node.Folder, "folder is a storage administrator's")
		require.NotNil(t, edge.Node.Name, "the uploader sees their own upload name")
		require.Equal(t, f.member, edge.Node.UploadedBy.ID)
	}
	require.True(t, tab.Files.Edges[0].Node.Can.Delete, "the creator deletes their own file")
	require.False(t, tab.Files.Edges[1].Node.Can.Delete, "the sender of a chat attachment is refused")
	require.Empty(t, f.attach(t, f.admin, f.post, chat, "gallery", nil))
	var reattached uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT file_id FROM gallery_item WHERE owner_entity_id=$1`, f.post).Scan(&reattached))
	require.NotEqual(t, chat, reattached, "another owner's file becomes a new use with its own id")
	require.Equal(t, f.fileHash(t, chat), f.fileHash(t, reattached))
	tab, answer = f.storageTab(t, f.member, map[string]any{"resource": f.space})
	require.Empty(t, answer.Errors)
	require.Equal(t, []uuid.UUID{notes, chat, reattached}, listedIDs(tab))
	require.Nil(t, tab.Files.Edges[2].Node.Name, "another's upload name is masked")
	require.False(t, tab.Files.Edges[2].Node.Can.Delete)
	require.Equal(t, []string{"FORBIDDEN"}, f.do(t, f.member, deleteFile, map[string]any{"id": reattached}).codes(),
		"a reader who neither uploaded the file nor holds FILE_DELETE")

	_, answer = f.storageTab(t, f.outsider, map[string]any{"resource": f.space})
	require.Equal(t, []string{"NOT_FOUND"}, answer.codes())

	page, answer := f.storageTab(t, f.admin, map[string]any{"resource": f.space, "first": 2})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.Equal(t, []uuid.UUID{notes, staged}, listedIDs(page))
	require.True(t, page.Files.PageInfo.HasNextPage)
	require.False(t, page.Files.PageInfo.HasPreviousPage)
	next, answer := f.storageTab(t, f.admin, map[string]any{"resource": f.space, "first": 2, "after": *page.Files.PageInfo.EndCursor})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.Equal(t, []uuid.UUID{chat, reattached}, listedIDs(next))
	require.False(t, next.Files.PageInfo.HasNextPage)
	require.True(t, next.Files.PageInfo.HasPreviousPage)
	require.Equal(t, 4, next.Files.TotalCount)
	past, answer := f.storageTab(t, f.admin, map[string]any{"resource": f.space, "after": *next.Files.PageInfo.EndCursor})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.Empty(t, listedIDs(past))
	require.Equal(t, 4, past.Files.TotalCount, "the total stands on an empty page")
	_, answer = f.storageTab(t, f.admin, map[string]any{"resource": f.space, "after": "not-a-cursor"})
	require.Equal(t, []string{"VALIDATION"}, answer.codes())
	_, answer = f.storageTab(t, f.admin, map[string]any{"resource": f.space, "first": 0})
	require.Equal(t, []string{"VALIDATION"}, answer.codes())
}

// TestStorageTabBudget measures the files root (budgets.tsv files): the resource's READ with its buckets and the selected
// total, one listing round of first+1 files with their file verdicts, and one face batch for the folders and uploaders.
func TestStorageTabBudget(t *testing.T) {
	// Serial: asserts a latency budget.
	f := newFileFixture(t)
	for i := range 30 {
		owner, uploader := f.space, f.member
		if i%3 == 0 {
			owner, uploader = f.post, f.admin
		}
		file := f.upload(t, owner, uploader, "application/pdf", 0, 0)
		require.Empty(t, f.attach(t, uploader, owner, file, "attachment", nil))
	}
	limit := testkit.Budget(t, storageTabDocument)
	testkit.AnalyzeBeforeBudget(t, f.pool)
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range testkit.BudgetWarmups + testkit.BudgetMeasurements {
		start := time.Now()
		tab, answer := f.storageTab(t, f.admin, map[string]any{"resource": f.space, "first": 20})
		elapsed := time.Since(start)
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		require.Len(t, tab.Files.Edges, 20)
		require.LessOrEqual(t, answer.Extensions.SQLQueries, limit.MaxSQL)
		require.Equal(t, 4, answer.Extensions.SQLQueries, "one actor bind, resource gate, listing and face read")
		require.Equal(t, 2, answer.Extensions.SQLControls, "listing and faces share the same transaction")
		t.Logf("files sql=%d controls=%d elapsed=%s", answer.Extensions.SQLQueries, answer.Extensions.SQLControls, elapsed)
		samples = append(samples, testkit.BudgetSample{SQLQueries: answer.Extensions.SQLQueries, SQLControls: answer.Extensions.SQLControls, Elapsed: elapsed})
	}
	testkit.AssertBudget(t, storageTabDocument, "files of a space with 30 files on two items, page 20, as its administrator", samples)
}
