package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/fileref"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMentionedFilesAreEachLinkOnceInOrder(t *testing.T) {
	t.Parallel()
	first, second := uuid.New(), uuid.New()
	text := "see ![a](/api/files/" + first.String() + ") and /api/files/" + second.String() + "?x"
	settings := `{"image":"/api/files/` + first.String() + `","other":"/api/files/not-a-uuid"}`
	require.Equal(t, []uuid.UUID{first, second}, mentionedFiles(text, settings, "/files/"+uuid.NewString()))
	firstPath, secondPath := "/api/files/"+first.String(), "/api/files/"+second.String()
	require.Equal(t, []uuid.UUID{first, second}, mentionedFiles("![label with /path]("+firstPath+")[next]("+secondPath+")"))
	require.Equal(t, []uuid.UUID{first, second}, mentionedFiles("[first](<"+firstPath+">)[second]("+secondPath+")"))
	require.Equal(t, []uuid.UUID{second}, mentionedFiles("[outside](https://example.org/page)[inside]("+secondPath+")"))
	require.Equal(t, []uuid.UUID{second}, mentionedFiles("[outside](https://example.org/p'"+firstPath+")[inside](<"+secondPath+">)"))
	require.Empty(t, mentionedFiles("[preview](<"+firstPath+"-preview>)"))
	require.Equal(t, []uuid.UUID{second}, mentionedFiles("read https://example.org/p'[outside]("+firstPath+") and [inside]("+secondPath+")"))
	require.Equal(t, []uuid.UUID{second}, mentionedFiles(`{"offsite":"https://files.example.net/p'`+firstPath+`","local":"`+secondPath+`"}`))
	require.Empty(t, mentionedFiles("https://files.example.net/p'"+firstPath, "mailto:p'"+secondPath))
	require.Empty(t, mentionedFiles("", "no links here"))
	empty, value := "", "a"
	require.Equal(t, []string{"", "a"}, texts(nil, &empty, &value), "absent texts are skipped")
}

func TestCachedUnavailableFileRejectsStrictSave(t *testing.T) {
	t.Parallel()
	owner, file := uuid.New(), uuid.New()
	s := &BoundStore{textFileCopies: map[textFileCopyKey]uuid.UUID{{owner, file}: uuid.Nil}}
	omitted := 1 // already counted when the automated copy cached the result
	ctx := fileref.Automated(t.Context(), &omitted)
	copies, err := s.copyTextFiles(ctx, owner, []uuid.UUID{file})
	require.NoError(t, err)
	require.Equal(t, map[uuid.UUID]uuid.UUID{file: uuid.Nil}, copies)
	require.Equal(t, 1, omitted)
	_, err = s.copyTextFiles(fileref.Strict(ctx), owner, []uuid.UUID{file})
	require.ErrorIs(t, err, domain.ErrInvalid)
	require.ErrorContains(t, err, file.String())
}

type mentionFixture struct {
	pool   *pgxpool.Pool
	store  *Store
	writer uuid.UUID
}

func newMentionFixture(t *testing.T) *mentionFixture {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	f := &mentionFixture{pool: pool, store: NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())}
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		name := "mention-" + uuid.NewString()
		return tx.QueryRow(t.Context(), `SELECT (create_user_graph($1,$2,'Mention','Writer','Mention Writer')->>'user_id')::uuid`, name, name+"@test.invalid").Scan(&f.writer)
	}))
	return f
}

// bound is ctx bound to the writer.
func (f *mentionFixture) bound(ctx context.Context) context.Context {
	return app.WithActor(ctx, app.ActorContext{Requester: f.writer, Effective: f.writer})
}

// plant stores a file of content in the bucket of entity, uploaded by creator (none when nil).
func (f *mentionFixture) plant(t *testing.T, entity uuid.UUID, content string, creator *uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	hash := sha256.Sum256([]byte(content))
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,7,true) ON CONFLICT DO NOTHING`, hash[:], hex.EncodeToString(hash[:]))
		if err == nil {
			_, err = tx.Exec(t.Context(), `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by)
 VALUES($1,entity_bucket($2),$3,'image/png',7,$4,'{"format":"image/png","format_version":1,"imageWidth":3}',$5)`,
				id, entity, hash[:], "f-"+id.String()[:8]+".png", creator)
		}
		return err
	}))
	return id
}

// post is a post in a space the writer created (and so administers).
func (f *mentionFixture) post(t *testing.T) uuid.UUID {
	t.Helper()
	var post uuid.UUID
	require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
		var space uuid.UUID
		err := tx.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,'Mentions',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "mentions-"+uuid.NewString(), f.writer).Scan(&space)
		if err == nil {
			err = tx.QueryRow(t.Context(), `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,'mentioning','Mentioning',NULL,NULL,$2),'text') RETURNING id`, space, f.writer).Scan(&post)
		}
		return err
	}))
	return post
}

func (f *mentionFixture) describe(t *testing.T, post uuid.UUID, description string) error {
	return f.store.WithTx(f.bound(t.Context()), func(ctx context.Context, tx app.Transaction) error {
		return tx.Posts().Update(ctx, post, app.UpdatePostInput{Profile: &app.ProfilePatch{Description: &description}})
	})
}

func (f *mentionFixture) query(t *testing.T, sql string, args ...any) []string {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), sql, args...)
	require.NoError(t, err)
	values, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return values
}

func TestSaveRefusesUnavailableFilesAndCopyRemovesThem(t *testing.T) {
	t.Parallel()
	f := newMentionFixture(t)
	owner := f.query(t, `SELECT platform_id()::text`)[0]
	platform := uuid.MustParse(owner)
	own, deleted := f.plant(t, platform, "own", &f.writer), uuid.New()
	unreadable, foreign := f.plant(t, platform, "unreadable", nil), f.plant(t, f.writer, "foreign", &f.writer)
	text := "/api/files/" + own.String() + " /api/files/" + foreign.String() + " /api/files/" + deleted.String() + " /api/files/" + unreadable.String()
	var refused *fileref.UnavailableReference
	err := writeOnly(f.bound(t.Context()), f.store, func(ctx context.Context, b *BoundStore) error {
		_, err := b.ownFileTexts(ctx, platform, []string{text})
		return err
	})
	require.ErrorAs(t, err, &refused)
	require.Equal(t, deleted, refused.ID)
	var saved []uuid.UUID
	var removed int
	require.NoError(t, writeOnly(f.bound(t.Context()), f.store, func(ctx context.Context, b *BoundStore) error {
		owned, err := b.ownFileTexts(fileref.Automated(ctx, &removed), platform, []string{text})
		if err != nil {
			return err
		}
		saved = mentionedFiles(owned...)
		return nil
	}))
	require.Len(t, saved, 2)
	require.Equal(t, 2, removed)
	require.NotEqual(t, own, saved[0])
	require.NotEqual(t, foreign, saved[1])
	require.ElementsMatch(t, []string{saved[0].String(), saved[1].String()}, f.query(t, `SELECT id::text FROM file
 WHERE owner_entity_id=$1 AND id=ANY($2)`, platform, saved))
	require.Equal(t, []string{"never", "never", "never"}, f.query(t, `SELECT attachment_state FROM file WHERE id=ANY($1)`,
		[]uuid.UUID{own, unreadable, foreign}))
}

// TestOwnFilesRefusesASecondOwnerAndAForeignBucket: a file has one owner. Naming a file that
// another owner holds, or one outside the owner's bucket (AKF01, now checked by the writer alone), fails the write instead of
// adding a use, and the file keeps its owner.
func TestOwnFilesRefusesASecondOwnerAndAForeignBucket(t *testing.T) {
	t.Parallel()
	f := newMentionFixture(t)
	first := f.post(t)
	second := uuid.MustParse(f.query(t, `INSERT INTO post(id,content_kind) VALUES(create_entity_with_profile('post',
 (SELECT parent_id FROM entity WHERE id=$1),'second','Second',NULL,NULL,$2),'text') RETURNING id::text`, first, f.writer)[0])
	held, foreign := f.plant(t, first, "held", &f.writer), f.plant(t, f.writer, "foreign", &f.writer)
	own := func(owner, file uuid.UUID) error {
		return writeOnly(f.bound(t.Context()), f.store, func(ctx context.Context, b *BoundStore) error {
			return ownFiles(ctx, b.q, sqlc.ReferenceAdmittedFilesParams{Owner: owner, Files: []uuid.UUID{file}})
		})
	}
	require.NoError(t, own(first, held))
	require.NoError(t, own(first, held), "the owner's own file stays its own")
	require.Error(t, own(second, held), "a second owner in the same bucket is refused")
	require.Error(t, own(first, foreign), "a file in another bucket is refused")
	require.Equal(t, []string{first.String(), ""}, f.query(t, `SELECT COALESCE(owner_entity_id::text,'') FROM file
 WHERE id=ANY($1) ORDER BY id=$2 DESC`, []uuid.UUID{held, foreign}, held))
}

func TestCopyFilesKeepsAnOwnedSourceAndCopiesWithoutAnActor(t *testing.T) {
	t.Parallel()
	f := newMentionFixture(t)
	post := f.post(t)
	platform := uuid.MustParse(f.query(t, `SELECT platform_id()::text`)[0])
	foreign, again := f.plant(t, f.writer, "picture", &f.writer), f.plant(t, f.writer, "picture", &f.writer)
	unreadable, local := f.plant(t, platform, "secret", nil), f.plant(t, post, "local", &f.writer)
	owned := f.plant(t, post, "owned", &f.writer)
	require.NoError(t, writeOnly(f.bound(t.Context()), f.store, func(ctx context.Context, b *BoundStore) error {
		values, err := b.ownFileTexts(ctx, post, []string{"/api/files/" + owned.String()})
		if err != nil {
			return err
		}
		owned = mentionedFiles(values...)[0]
		return nil
	}))
	_, err := f.pool.Exec(t.Context(), `UPDATE file SET mime='application/octet-stream',content_metadata='{"format":"yjs","format_version":1}' WHERE id=$1`, unreadable)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `UPDATE storage_bucket SET max_file_size=1,allowed_mime='{application/pdf}' WHERE entity_id=entity_bucket($1)`, post)
	require.NoError(t, err)
	var copies map[uuid.UUID]uuid.UUID
	require.NoError(t, f.store.source.PlatformWrite(t.Context(), f.store.transactionBound, func(ctx context.Context, view *pgscope.View) error {
		var err error
		copies, err = f.store.BindView(view).CopyFiles(ctx, post, []uuid.UUID{foreign, unreadable, local, again, owned, uuid.New()})
		return err
	}))
	require.Len(t, copies, 5, "only the missing file is left out")
	require.Equal(t, []string{"application/octet-stream"}, f.query(t, `SELECT mime FROM file WHERE id=$1`, copies[unreadable]))
	require.Equal(t, []string{"true"}, f.query(t, `SELECT (a.content_hash=b.content_hash)::text FROM file a,file b WHERE a.id=$1 AND b.id=$2`, unreadable, copies[unreadable]))
	require.NotEqual(t, local, copies[local], "a same-bucket source without this owner's reference is copied")
	require.Equal(t, owned, copies[owned], "the reference identifies the owner's existing use")
	copied := copies[foreign]
	require.NotContains(t, []uuid.UUID{foreign, again, copies[again]}, copied, "each foreign file is its own copy")
	require.Equal(t, []string{"image/png|7|" + f.query(t, `SELECT name FROM file WHERE id=$1`, foreign)[0] + `|{"format": "image/png", "imageWidth": 3, "format_version": 1}|` +
		f.writer.String() + "|attached|t"},
		f.query(t, `SELECT concat_ws('|',mime,size,name,content_metadata,created_by,attachment_state,bucket_id=entity_bucket($2)) FROM file WHERE id=$1`, copied, post),
		"the actor-free copy preserves the source facts and creator in the owner's bucket")
	require.Equal(t, []string{"never"}, f.query(t, `SELECT attachment_state FROM file WHERE id=$1`, foreign), "the source stays as it was")
}

func TestTextEditCopiesEachUnownedSourceOnceAndPreservesOwnedAddresses(t *testing.T) {
	t.Parallel()
	f := newMentionFixture(t)
	post := f.post(t)
	space := uuid.MustParse(f.query(t, `SELECT parent_id::text FROM entity WHERE id=$1`, post)[0])
	foreign := f.plant(t, f.writer, "picture", &f.writer)
	local, spaced := f.plant(t, post, "local", &f.writer), f.plant(t, space, "spaced", &f.writer)
	link := func(id uuid.UUID) string { return "/api/files/" + id.String() }
	text := "![a](" + link(foreign) + ") ![b](" + link(local) + ") ![c](" + link(spaced) + ") ![repeat](" + link(foreign) + ")"
	require.NoError(t, f.describe(t, post, text))
	body := f.query(t, `SELECT description FROM profile WHERE entity_id=$1`, post)[0]
	copies := mentionedFiles(body)
	require.Len(t, copies, 3)
	require.NotEqual(t, foreign, copies[0])
	require.NotEqual(t, local, copies[1])
	require.NotEqual(t, spaced, copies[2])
	require.Equal(t, 2, strings.Count(body, link(copies[0])), "both addresses name the one file owned by the post")
	require.ElementsMatch(t, []string{copies[0].String(), copies[1].String(), copies[2].String()},
		f.query(t, `SELECT id::text FROM file WHERE owner_entity_id=$1`, post))
	require.NoError(t, f.describe(t, post, body))
	require.Equal(t, []string{body}, f.query(t, `SELECT description FROM profile WHERE entity_id=$1`, post))
	edited := "![new label](" + link(copies[1]) + ") " + body
	require.NoError(t, f.describe(t, post, edited))
	require.Equal(t, []string{edited}, f.query(t, `SELECT description FROM profile WHERE entity_id=$1`, post))
	require.Equal(t, []string{"true"}, f.query(t, `SELECT (content_hash=(SELECT content_hash FROM file WHERE id=$2))::text FROM file WHERE id=$1`, copies[1], local))
	require.NoError(t, writeOnly(f.bound(t.Context()), f.store, func(ctx context.Context, b *BoundStore) error {
		return patchProfile(ctx, b, space, &app.ProfilePatch{Description: &text})
	}))
	inSpace := mentionedFiles(f.query(t, `SELECT description FROM profile WHERE entity_id=$1`, space)[0])
	require.Len(t, inSpace, 3)
	require.NotContains(t, []uuid.UUID{foreign, copies[0]}, inSpace[0])
	require.NotEqual(t, local, inSpace[1])
	require.NotEqual(t, spaced, inSpace[2])
	require.NoError(t, writeOnly(f.bound(t.Context()), f.store, func(ctx context.Context, b *BoundStore) error {
		return patchProfile(ctx, b, space, nil)
	}), "no edit writes nothing")
}

// TestACreatedOwnersMentionOfAnotherBucketsFileNamesItsCopy: creation writers (an organization, a template) name another
// bucket's file they may READ; the owner's bucket exists only after the insert, so the file is copied there right after it
// and the texts just written (the description, the template's settings) name the copy, which the owner references.
func TestACreatedOwnersMentionOfAnotherBucketsFileNamesItsCopy(t *testing.T) {
	t.Parallel()
	f := newMentionFixture(t)
	foreign := f.plant(t, f.writer, "logo", &f.writer)
	platform := uuid.MustParse(f.query(t, `SELECT platform_id()::text`)[0])
	organization, template := uuid.New(), uuid.New()
	description := "about ![logo](/api/files/" + foreign.String() + ")"
	require.NoError(t, f.store.WithCreation(f.bound(t.Context()), func(ctx context.Context, tx app.CreationTx) error {
		err := tx.Organization(ctx, app.NewEntity{ID: organization, Author: f.writer, Profile: app.CreationProfile{Name: "Mentioning org", Description: &description}}, uuid.New(), nil)
		if err == nil {
			err = tx.Template(ctx, app.NewEntity{ID: template, Parent: platform, Author: f.writer, Profile: app.CreationProfile{Name: "Mentioning template", Description: &description}},
				"document", []byte(`{"image":"/api/files/`+foreign.String()+`"}`))
		}
		return err
	}))
	for _, owner := range []uuid.UUID{organization, template} {
		body := f.query(t, `SELECT description FROM profile WHERE entity_id=$1`, owner)[0]
		if owner == template {
			body += " " + f.query(t, `SELECT settings::text FROM template WHERE id=$1`, owner)[0]
		}
		uses := mentionedFiles(body)
		require.Len(t, uses, 1, "all fields of the owner share one file for this source")
		if owner == template {
			require.Equal(t, 2, strings.Count(body, "/api/files/"+uses[0].String()))
		}
		var ids []string
		for _, id := range uses {
			require.NotEqual(t, foreign, id)
			ids = append(ids, id.String())
		}
		require.ElementsMatch(t, ids, f.query(t, `SELECT id::text FROM file WHERE bucket_id=entity_bucket($1)
 AND content_hash=(SELECT content_hash FROM file WHERE id=$2)`, owner, foreign))
		require.ElementsMatch(t, ids, f.query(t, `SELECT id::text FROM file WHERE owner_entity_id=$1`, owner))
	}
}

// A copy that would exceed the bucket quota rolls back the entire write, including any new owner.
func TestARefusedCopyRefusesEveryWritersWrite(t *testing.T) {
	t.Parallel()
	f := newMentionFixture(t)
	post, foreign := f.post(t), f.plant(t, f.writer, "typed", &f.writer)
	_, err := f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=0 WHERE entity_id=entity_bucket($1)`, post)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `ALTER TABLE storage_bucket ALTER COLUMN quota_bytes SET DEFAULT 0`)
	require.NoError(t, err)
	text := "![x](/api/files/" + foreign.String() + ")"
	value := json.RawMessage(`{"image":"/api/files/` + foreign.String() + `"}`)
	creation := func(write func(context.Context, app.CreationTx) error) func() error {
		return func() error { return f.store.WithCreation(f.bound(t.Context()), write) }
	}
	for name, write := range map[string]func() error{
		"created attribute": creation(func(ctx context.Context, tx app.CreationTx) error {
			return tx.Attribute(ctx, post, f.writer, "any", value)
		}),
		"choices": creation(func(ctx context.Context, tx app.CreationTx) error {
			_, err := tx.Choices(ctx, post, f.writer, "stage", value, nil)
			return err
		}),
		"copied space description": creation(func(ctx context.Context, tx app.CreationTx) error {
			return tx.SpaceCopy(ctx, post, uuid.Nil, &text)
		}),
		"created organization": creation(func(ctx context.Context, tx app.CreationTx) error {
			return tx.Organization(ctx, app.NewEntity{ID: uuid.New(), Author: f.writer, Profile: app.CreationProfile{Name: "Refused org", Description: &text}}, uuid.New(), nil)
		}),
	} {
		err := write()
		require.ErrorIs(t, err, app.ErrFileQuota, name)
	}
	require.Equal(t, []string{""}, f.query(t, `SELECT COALESCE(description,'') FROM profile WHERE entity_id=$1`, post))
	require.Empty(t, f.query(t, `SELECT id::text FROM file WHERE content_hash=(SELECT content_hash FROM file WHERE id=$1) AND id<>$1`, foreign), "nothing is copied")
	require.Empty(t, f.query(t, `SELECT id::text FROM organization WHERE id IN (SELECT entity_id FROM profile WHERE display_name='Refused org')`))
}

func TestCreationQuotaRollsBackEveryFileCopy(t *testing.T) {
	t.Parallel()
	f := newMentionFixture(t)
	first := f.plant(t, f.writer, "first", &f.writer)
	second := f.plant(t, f.writer, "second", &f.writer)
	description := "![first](/api/files/" + first.String() + ") ![second](/api/files/" + second.String() + ")"
	create := func(id uuid.UUID) error {
		return f.store.WithCreation(f.bound(t.Context()), func(ctx context.Context, tx app.CreationTx) error {
			return tx.Organization(ctx, app.NewEntity{ID: id, Author: f.writer,
				Profile: app.CreationProfile{Name: "Quota organization", Description: &description}}, uuid.New(), nil)
		})
	}
	_, err := f.pool.Exec(t.Context(), `ALTER TABLE storage_bucket ALTER COLUMN quota_bytes SET DEFAULT 13`)
	require.NoError(t, err)
	id := uuid.New()
	require.ErrorIs(t, create(id), app.ErrFileQuota, "each seven-byte row fits alone but the pair does not")
	require.Empty(t, f.query(t, `SELECT id::text FROM entity WHERE id=$1 UNION ALL SELECT id::text FROM file WHERE bucket_id=$1`, id))
	_, err = f.pool.Exec(t.Context(), `ALTER TABLE storage_bucket ALTER COLUMN quota_bytes SET DEFAULT 14`)
	require.NoError(t, err)
	require.NoError(t, create(id))
	require.Len(t, f.query(t, `SELECT id::text FROM file WHERE bucket_id=$1`, id), 2)
}

func TestConcurrentFirstFileUsesHaveDistinctIDs(t *testing.T) {
	t.Parallel()
	f := newMentionFixture(t)
	owner := f.post(t)
	local := f.plant(t, owner, "first use", &f.writer)
	type result struct {
		ids []uuid.UUID
		err error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for range 2 {
		go func() {
			<-start
			var outcome result
			outcome.err = writeOnly(f.bound(t.Context()), f.store, func(ctx context.Context, b *BoundStore) error {
				ids, err := b.copyFileUses(ctx, owner, []uuid.UUID{local}, nil)
				outcome.ids = ids
				return err
			})
			results <- outcome
		}()
	}
	close(start)
	first, second := <-results, <-results
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.Len(t, first.ids, 1)
	require.Len(t, second.ids, 1)
	require.NotEqual(t, uuid.Nil, first.ids[0])
	require.NotEqual(t, uuid.Nil, second.ids[0])
	require.NotEqual(t, first.ids[0], second.ids[0])
	require.Contains(t, append(first.ids, second.ids...), local, "one of the uses keeps the upload")
}

func TestCopyFilesReservesIDsInTheSharedQuotaCheckedWriter(t *testing.T) {
	t.Parallel()
	f := newMentionFixture(t)
	owner := f.post(t)
	source := f.plant(t, f.writer, "snapshot asset", &f.writer)
	automatic := f.plant(t, f.writer, "another asset", &f.writer)
	reserved, err := uuid.NewV7()
	require.NoError(t, err)
	copyInto := func(destinations ...map[uuid.UUID]uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
		t.Helper()
		var copies map[uuid.UUID]uuid.UUID
		err := writeOnly(f.bound(t.Context()), f.store, func(ctx context.Context, bound *BoundStore) error {
			var err error
			copies, err = bound.CopyFiles(ctx, owner, []uuid.UUID{source, automatic, source}, destinations...)
			return err
		})
		return copies, err
	}
	_, err = copyInto(map[uuid.UUID]uuid.UUID{source: uuid.Nil})
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = copyInto(map[uuid.UUID]uuid.UUID{source: source})
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = copyInto(nil, nil)
	require.ErrorIs(t, err, domain.ErrInvalid)

	copies, err := copyInto(map[uuid.UUID]uuid.UUID{source: reserved})
	require.NoError(t, err)
	require.Len(t, copies, 2)
	require.Equal(t, reserved, copies[source])
	require.NotEqual(t, uuid.Nil, copies[automatic])
	require.NotEqual(t, automatic, copies[automatic])
	require.Equal(t, []string{"true"}, f.query(t, `SELECT (a.content_hash=b.content_hash AND b.bucket_id=entity_bucket($3))::text
 FROM file a,file b WHERE a.id=$1 AND b.id=$2`, source, reserved, owner))

	_, err = f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=(SELECT sum(size) FROM file WHERE bucket_id=entity_bucket($1))
 WHERE entity_id=entity_bucket($1)`, owner)
	require.NoError(t, err)
	refused := uuid.New()
	_, err = copyInto(map[uuid.UUID]uuid.UUID{source: refused})
	require.ErrorIs(t, err, app.ErrFileQuota)
	require.Empty(t, f.query(t, `SELECT id::text FROM file WHERE id=$1`, refused), "the reserved ID is not published on quota refusal")
}
