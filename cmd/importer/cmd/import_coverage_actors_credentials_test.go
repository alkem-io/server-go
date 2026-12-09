package main

import "testing"

func TestImporterCoverageActorsRejectsUnrepresentableCredentialDate(t *testing.T) {
	f := newImportFixture(t, "Coverage actor")
	f.bindDSNs(t)
	f.exec(t, `UPDATE credential SET "createdDate"='10000-01-01 00:00:00+00'
 WHERE "actorId"=$1 AND type='user-self'`, f.users[0].ID)
	output, err := f.run(t)
	requireActorImportAbort(t, f, output, err, "year outside of range")
}
