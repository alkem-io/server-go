package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// A platform invitation address is trimmed and lower-cased
// as legacy does before save; one that then equals an earlier one on the same resource is refused, the earliest by
// (created_at, id) staying; an exact duplicate already in the source is bug data (one per address and role set in legacy)
// and refused the same way.
func TestImporterPlatformInvitationAddressesPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Invitation author")
	roles := uuid.New()
	f.exec(t, `INSERT INTO role_set(id,version,"entryRoleName",type) VALUES($1,1,'global-registered','platform');
 UPDATE platform SET "roleSetId"=$1`, roles)
	first, twin, other, exact, exactTwin := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	f.exec(t, `INSERT INTO platform_invitation(id,version,"createdDate","roleSetId","createdBy",email,"roleSetExtraRoles") VALUES
 ($1,1,'2020-01-01T00:00:00Z',$4,$5,' Mixed@Example.TEST ',''),($2,1,'2020-02-01T00:00:00Z',$4,$5,'mixed@example.test',''),
 ($3,1,'2020-03-01T00:00:00Z',$4,$5,'Other@Example.test',''),($6,1,'2020-04-01T00:00:00Z',$4,$5,'same@example.test',''),
 ($7,1,'2020-05-01T00:00:00Z',$4,$5,'same@example.test','')`, first, twin, other, roles, f.users[0].ID, exact, exactTwin)
	f.bindDSNs(t)
	out, err := f.run(t)
	require.NoError(t, err, string(out))
	emails := map[uuid.UUID]string{}
	rows, err := f.target.Query(t.Context(), `SELECT id,email FROM membership_request WHERE kind='platform_invitation'`)
	require.NoError(t, err)
	for rows.Next() {
		var id uuid.UUID
		var email string
		require.NoError(t, rows.Scan(&id, &email))
		emails[id] = email
	}
	require.NoError(t, rows.Err())
	require.Equal(t, map[uuid.UUID]string{first: "mixed@example.test", other: "other@example.test", exact: "same@example.test"}, emails)
	counts := f.report(t)
	require.ElementsMatch(t, []uuid.UUID{first, other}, counts["platform_invitation/lowercased"].AlteredIDs)
	require.ElementsMatch(t, []uuid.UUID{twin, exactTwin}, counts["membership_request/duplicate_invitation"].SkippedIDs)
}

// A user whose display name is empty or blank takes its handle as display name.
func TestImporterBlankUserNameTakesHandlePublicCommand(t *testing.T) {
	f := newImportFixture(t, "Named user", "   ")
	f.bindDSNs(t)
	out, err := f.run(t)
	require.NoError(t, err, string(out))
	var name, handle string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT p.display_name,e.handle FROM profile p JOIN entity e ON e.id=p.entity_id WHERE e.id=$1`,
		f.users[1].ID).Scan(&name, &handle))
	require.NotEmpty(t, handle)
	require.Equal(t, handle, name)
	require.Equal(t, []uuid.UUID{f.users[1].ID}, f.report(t)["USR01/handle_as_display_name"].AlteredIDs)
}

// An empty comma-delimited tag entry is skipped and counted; the other tags
// import as they are, in order, and a tagset of empty entries only imports no tags.
func TestImporterEmptyTagEntriesDroppedPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Tagged user")
	skills, empty := uuid.New(), uuid.New()
	f.exec(t, `INSERT INTO tagset(id,version,name,type,tags,"profileId")
 SELECT $1::uuid,1,'skills','freeform','alpha,,beta,',"profileId" FROM actor WHERE id=$3
 UNION ALL SELECT $2::uuid,1,'keywords','freeform',',',"profileId" FROM actor WHERE id=$3`, skills, empty, f.users[0].ID)
	f.bindDSNs(t)
	out, err := f.run(t)
	require.NoError(t, err, string(out))
	tags := map[string][]string{}
	rows, err := f.target.Query(t.Context(), `SELECT a.name,array_agg(c.value ORDER BY l.sort_order) FROM label l JOIN choice c ON c.id=l.value_id
 JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE l.entity_id=$1 AND a.name IN ('skills','keywords') GROUP BY a.name`, f.users[0].ID)
	require.NoError(t, err)
	for rows.Next() {
		var name string
		var values []string
		require.NoError(t, rows.Scan(&name, &values))
		tags[name] = values
	}
	require.NoError(t, rows.Err())
	require.Equal(t, map[string][]string{"skills": {"alpha", "beta"}}, tags)
	dropped := f.report(t)["PRO03/empty_tag_dropped"]
	require.EqualValues(t, 4, dropped.Skipped, "two empty entries in each tagset")
	require.ElementsMatch(t, []uuid.UUID{skills, skills, empty, empty}, dropped.SkippedIDs)
}
