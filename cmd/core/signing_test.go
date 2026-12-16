package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestCanSignIsContributeAndTheTypesSigningEntitlement: Document.can.sign is CONTRIBUTE on the
// document plus its type's signing entitlement in its space, on every document kind.
func TestCanSignIsContributeAndTheTypesSigningEntitlement(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	t.Run("can serves the selected flags", func(t *testing.T) {
		const direct = `query($id:UUID!){node(id:$id){... on Document{%s}}}`
		const nested = `query($id:UUID!){post(id:$id){content{... on DocumentContent{document{%s}}}}}`
		type flags struct{ Read, Edit, Rename, Delete, Share, Sign bool }
		type document struct {
			Can       flags
			ReadSide  flags
			WriteSide flags
		}
		read := func(actor uuid.UUID, format, fields string, id uuid.UUID) document {
			t.Helper()
			var data struct {
				Node document
				Post struct{ Content struct{ Document document } }
			}
			require.Empty(t, f.call(t, actor, fmt.Sprintf(format, fields), map[string]any{"id": id}, &data))
			if format == direct {
				return data.Node
			}
			return data.Post.Content.Document
		}
		for _, actor := range []uuid.UUID{f.admin, f.member} {
			for _, root := range []struct {
				format string
				id     uuid.UUID
			}{{direct, f.memo}, {nested, f.memoPost}} {
				full := read(actor, root.format, "can{privileges read edit rename delete share sign}", root.id)
				require.True(t, full.Can.Read)
				narrow := read(actor, root.format, "contentVersion readSide:can{read share} writeSide:can{... on DocumentCan{edit rename delete sign}}", root.id)
				got := narrow.WriteSide
				got.Read, got.Share = narrow.ReadSide.Read, narrow.ReadSide.Share
				require.Equal(t, full.Can, got)
			}
		}
	})
	documents := map[string]uuid.UUID{}
	for _, kind := range []string{"richtext", "excalidraw", "office_text", "office_sheet", "office_slides", "office_drawing", "pdf"} {
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,$2,NULL,NULL,$3,$4),$4,'standalone' RETURNING id`, f.space, "Signable "+kind, f.admin, kind).Scan(&id))
		documents[kind] = id
	}
	can := func(actor, document uuid.UUID) (privileges []string, sign bool) {
		t.Helper()
		var data struct {
			Node *struct {
				Can struct {
					Privileges []string
					Sign       bool
				}
			}
		}
		require.Empty(t, f.call(t, actor, `query($id:UUID!){node(id:$id){... on Document{can{privileges sign}}}}`, map[string]any{"id": document}, &data))
		require.NotNil(t, data.Node)
		full := data.Node.Can
		require.Empty(t, f.call(t, actor, `query($id:UUID!){node(id:$id){... on Document{can{sign}}}}`, map[string]any{"id": document}, &data))
		require.Equal(t, full.Sign, data.Node.Can.Sign)
		return full.Privileges, full.Sign
	}
	for kind, document := range documents {
		privileges, sign := can(f.admin, document)
		require.Contains(t, privileges, "CONTRIBUTE")
		require.False(t, sign, "%s: no signing entitlement in the space", kind)
	}
	_, err := f.pool.Exec(t.Context(), `WITH p AS (INSERT INTO license_plan(name,scope) VALUES($1,'space') RETURNING id),
 e AS (INSERT INTO plan_entitlement(plan_id,entitlement) SELECT id,'space-flag-memo-signing' FROM p)
 INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$2 FROM p`, "signing-"+uuid.NewString(), f.space)
	require.NoError(t, err)
	for kind, document := range documents {
		_, sign := can(f.admin, document)
		require.True(t, sign, "%s: a contributor in an entitled space signs", kind)
		privileges, sign := can(f.member, document)
		require.NotContains(t, privileges, "CONTRIBUTE")
		require.False(t, sign, "%s: a reader without CONTRIBUTE does not sign", kind)
	}
}

// TestSignedCopiesAndTheSignersOwnAttempt: a reader of the memo sees its valid copies, newest
// first, with their issuers, the payload occurrence and no claims, on the node and through its post; the signer sees their own attempts in
// any status beside them, which no other reader gets; a signer who lost READ gets no document, as any reader without it, and still reads
// their copy as its creator.
func TestSignedCopiesAndTheSignersOwnAttempt(t *testing.T) {
	t.Parallel()
	f := documentFixtureWithSQLStats(t, true)
	ctx := t.Context()
	older, newer := signedCopy(t, f, f.member, "valid", 2, []byte("older")), signedCopy(t, f, f.admin, "valid", 1, []byte("newer"))
	cancelled, pending := signedCopy(t, f, f.member, "cancelled", 3, nil), signedCopy(t, f, f.member, "pending", 0, nil)
	type attestation struct {
		ID, Status, Kind, Format, SubjectHash string
		IssuedAt                              time.Time
		Claims, Verification                  any
		Subject                               *struct{ ID uuid.UUID }
		Issuer                                *struct {
			ID    uuid.UUID
			About struct{ DisplayName string }
		}
		PayloadFile *struct{ URL, Mime string }
	}
	call := func(actor uuid.UUID, query string, vars map[string]any, into any) ([]string, int) {
		t.Helper()
		var answer struct {
			Data       json.RawMessage
			Errors     []struct{ Extensions struct{ Code string } }
			Extensions struct {
				SQL int `json:"sqlQueries"`
			}
		}
		body := f.graphql(t, ctx, actor, query, vars).Body.Bytes()
		require.NoError(t, json.Unmarshal(body, &answer), string(body))
		require.NoError(t, json.Unmarshal(answer.Data, into), string(body))
		codes := make([]string, 0, len(answer.Errors))
		for _, e := range answer.Errors {
			codes = append(codes, e.Extensions.Code)
		}
		return codes, answer.Extensions.SQL
	}
	const fields = `id status kind format subjectHash issuedAt claims verification subject{id} issuer{id about{displayName}} payloadFile{url mime}`
	copies := `query($id:UUID!){node(id:$id){... on Document{attestations{` + fields + `}}}}`
	var node struct {
		Node struct{ Attestations []attestation }
	}
	codes, sql := call(f.admin, copies, map[string]any{"id": f.memo}, &node)
	require.Empty(t, codes)
	t.Logf("signed copies with their issuers: sql=%d", sql)
	require.LessOrEqual(t, sql, testkit.Budget(t, copies).MaxSQL)
	got := node.Node.Attestations
	require.Len(t, got, 2, "valid copies only, never another actor's cancelled or pending attempt")
	require.Equal(t, []string{newer.String(), older.String()}, []string{got[0].ID, got[1].ID}, "newest first")
	require.Equal(t, f.admin, got[0].Issuer.ID)
	require.Equal(t, "Doc Opener", got[1].Issuer.About.DisplayName)
	for _, a := range got {
		require.Equal(t, []any{"valid", "trust.content_signature", "pades", "0a0b", nil, nil, f.memo, "application/pdf"},
			[]any{a.Status, a.Kind, a.Format, a.SubjectHash, a.Claims, a.Verification, a.Subject.ID, a.PayloadFile.Mime})
		require.True(t, strings.HasSuffix(a.PayloadFile.URL, "?owner="+f.memo.String()+"&slot=payload"), a.PayloadFile.URL)
	}
	var post struct {
		Post struct {
			Content struct {
				Document struct{ Attestations []attestation }
			}
		}
	}
	codes, _ = call(f.admin, `query($id:UUID!){post(id:$id){content{... on DocumentContent{document{attestations{id issuer{id about{displayName}}}}}}}}`,
		map[string]any{"id": f.memoPost}, &post)
	require.Empty(t, codes)
	require.Len(t, post.Post.Content.Document.Attestations, 2)
	require.Equal(t, "Doc Opener", post.Post.Content.Document.Attestations[1].Issuer.About.DisplayName, "the post's content names the issuer too")
	type can struct {
		Edit       bool
		Privileges []string
	}
	var direct struct{ Node struct{ Can can } }
	_, base := call(f.admin, `query($id:UUID!){node(id:$id){... on Document{can{edit privileges}}}}`, map[string]any{"id": f.memo}, &direct)
	var viaSubject struct {
		Node struct {
			Attestations []struct{ Subject struct{ Can can } }
		}
	}
	_, withSubject := call(f.admin, `query($id:UUID!){node(id:$id){... on Document{attestations{subject{... on Document{can{edit privileges}}}}}}}`,
		map[string]any{"id": f.memo}, &viaSubject)
	require.Equal(t, direct.Node.Can, viaSubject.Node.Attestations[0].Subject.Can, "fields selected only under subject answer as the node's own")
	require.Equal(t, base+1, withSubject, "the subject is the document already read: only the attestation batch is added")
	_, idsOnly := call(f.admin, `query($id:UUID!){node(id:$id){... on Document{docType attestations{id}}}}`, map[string]any{"id": f.memo}, &struct{}{})
	_, docOnly := call(f.admin, `query($id:UUID!){node(id:$id){... on Document{docType}}}`, map[string]any{"id": f.memo}, &struct{}{})
	require.Equal(t, docOnly+1, idsOnly, "attestations without issuer cost the one batch")
	authored := `query($id:UUID!){post(id:$id){author{id about{displayName}} content{... on DocumentContent{document{attestations{id%s}}}}}}`
	_, plain := call(f.member, fmt.Sprintf(authored, ""), map[string]any{"id": f.memoPost}, &struct{}{})
	_, issued := call(f.member, fmt.Sprintf(authored, " issuer{id about{displayName}}"), map[string]any{"id": f.memoPost}, &struct{}{})
	require.Equal(t, plain+1, issued, "the two copies' two issuers are one read of actor faces after the batch names them")
	as := app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin})
	for _, payloads := range []bool{false, true} { // the payload files are read only when payloadFile is selected
		faces, err := f.store.DocumentFaces(as, []app.PostFaceRow{{ID: f.memo, Allowed: []string{"attestations"}}}, app.DocumentFaceRead{Payloads: payloads})
		require.NoError(t, err)
		require.Len(t, faces[f.memo].Attestations, 2)
		require.Equal(t, payloads, faces[f.memo].Attestations[0].Payload != nil)
	}
	var outsider struct {
		Node *struct{ Attestations []attestation }
	}
	call(f.outsider, copies, map[string]any{"id": f.memo}, &outsider)
	require.Nil(t, outsider.Node, "a non-reader sees no copies")

	codes, sql = call(f.member, copies, map[string]any{"id": f.memo}, &node)
	require.Empty(t, codes)
	t.Logf("the signer's own attempts beside the copies: sql=%d", sql)
	require.LessOrEqual(t, sql, testkit.Budget(t, copies).MaxSQL)
	statuses := map[string]string{}
	ids := make([]string, 0, len(node.Node.Attestations))
	for _, a := range node.Node.Attestations {
		statuses[a.ID], ids = a.Status, append(ids, a.ID)
		require.Equal(t, []any{f.memo, nil}, []any{a.Subject.ID, a.Claims})
	}
	require.Equal(t, []string{pending.String(), newer.String(), older.String(), cancelled.String()}, ids, "the signer's own attempts, newest first")
	require.Equal(t, map[string]string{pending.String(): "pending", newer.String(): "valid", older.String(): "valid", cancelled.String(): "cancelled"},
		statuses)

	_, err := f.pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, f.member, f.space)
	require.NoError(t, err)
	var lost struct {
		Node *struct{ Attestations []attestation }
	}
	codes, _ = call(f.member, copies, map[string]any{"id": f.memo}, &lost)
	require.Empty(t, codes)
	require.Nil(t, lost.Node, "a signer who lost READ gets no document, as any reader without it")
	var copyID uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload_file_id FROM attestation WHERE id=$1`, older).Scan(&copyID))

	access := &app.FileAccessService{Repository: f.store}
	slot := "payload"
	occurrence := app.FileAccessRequest{Owner: &f.memo, Slot: &slot}
	read := func(actor uuid.UUID, at app.FileAccessRequest) bool {
		t.Helper()
		result, err := access.Check(app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor}), actor, copyID, at)
		require.NoError(t, err)
		return result.Allowed
	}
	require.Equal(t, []bool{true, false, true, false}, []bool{read(f.admin, occurrence), read(f.outsider, occurrence),
		read(f.member, app.FileAccessRequest{}), read(f.member, occurrence)},
		"a reader opens the occurrence; the signer who lost READ reads the bare file as its creator, never the occurrence")
	download, err := f.store.DownloadFile(ctx, copyID, occurrence, nil)
	require.NoError(t, err)
	require.Equal(t, "Memo.pdf", download.Name+download.Extension, "the occurrence names the copy after the memo")
}

// signedCopy is a content signature on the fixture's memo by issuer, issued age hours ago, its payload a PDF owned by the memo.
func signedCopy(t *testing.T, f *documentFixture, issuer uuid.UUID, status string, age int, payload []byte) uuid.UUID {
	t.Helper()
	var file *uuid.UUID
	if payload != nil {
		id, hash := uuid.New(), sha256.Sum256(payload)
		_, err := f.pool.Exec(t.Context(), `WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,$3,true))
 INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state,owner_entity_id)
 VALUES($4,entity_bucket($5),$1,'application/pdf',$3,'signed.pdf','{"format":"application/pdf","format_version":1}',$6,'attached',$5)`,
			hash[:], hex.EncodeToString(hash[:]), len(payload), id, f.memo, issuer)
		require.NoError(t, err)
		file = &id
	}
	var id uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO attestation(kind_id,subject_entity_id,subject_hash,issuer_actor_id,format,
 payload_file_id,claims,status,issued_at)
 SELECT id,$1,'\x0a0b'::bytea,$2,'pades',$3,'{"signer":"evidence"}',$4,now()-make_interval(hours=>$5) FROM attribute_type
 WHERE namespace='trust' AND name='content_signature' RETURNING id`, f.memo, issuer, file, status, age).Scan(&id))
	return id
}

// fakeTrustGateway is cmd/file's internal h2c listener as core's two signing calls use it: a document's
// signature, whose preview it writes to the test database as cmd/file writes it, and a file's verification, broken for the named one;
// answer "" is the contract's, else an HTTP status, "garbage" (JSON outside the contract) or "broken" (no JSON).
type fakeTrustGateway struct {
	mu       sync.Mutex
	pool     *pgxpool.Pool
	answer   string
	starts   []app.SigningStart
	tampered uuid.UUID
	refusal  string // the document's refusal, answered 422
}

func (g *fakeTrustGateway) set(answer string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.answer = answer
}

func (g *fakeTrustGateway) serve(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		require.Equal(t, 2, r.ProtoMajor, "core speaks h2c to the file container")
		path := r.URL.Path
		switch {
		case g.refusal != "":
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": g.refusal})
		case g.answer == "broken":
			_, _ = w.Write([]byte("{"))
		case g.answer != "" && g.answer != "garbage":
			status, err := strconv.Atoi(g.answer) // 503: no signer mounted
			require.NoError(t, err)
			w.WriteHeader(status)
		case g.answer == "garbage":
			_, _ = w.Write([]byte(`{"profile":"B-T"}`))
		case strings.HasPrefix(path, "/internal/document/"):
			var start app.SigningStart
			require.NoError(t, json.NewDecoder(r.Body).Decode(&start))
			g.starts = append(g.starts, start)
			content := []byte("%PDF- " + strings.TrimSuffix(strings.TrimPrefix(path, "/internal/document/"), "/signature"))
			_ = json.NewEncoder(w).Encode(map[string]any{"preview": g.preview(t, r, start, content), "size": len(content),
				"redirectUrl": "https://consent.example/authorize", "expiresAt": time.Now().Add(15 * time.Minute)})
		default:
			file := uuid.MustParse(strings.TrimSuffix(strings.TrimPrefix(path, "/internal/file/"), "/verification"))
			intact, reasons := file != g.tampered, []string{}
			if !intact {
				reasons = append(reasons, "signature_invalid")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"integrity": intact, "reasons": reasons})
		}
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	return server
}

// preview is the attempt's preview as cmd/file stores it: the named bucket, the stated creator, no owner, never attached.
func (g *fakeTrustGateway) preview(t *testing.T, r *http.Request, start app.SigningStart, content []byte) uuid.UUID {
	id, hash := uuid.New(), sha256.Sum256(content)
	_, err := g.pool.Exec(r.Context(), `WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,$3,true) ON CONFLICT DO NOTHING)
 INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 VALUES($4,$5,$1,'application/pdf',$3,'signing-preview.pdf','{"format":"application/pdf","format_version":1}',$6,'never')`, hash[:],
		hex.EncodeToString(hash[:]), len(content), id, start.Bucket, start.Creator)
	require.NoError(t, err)
	return id
}

// TestVerifyAttestationRecordsTheGatewaysAnswer: a reader of the memo has the gateway check a valid
// content signature's PDF and its answer recorded, VERIFIED or INVALID; an answer the gateway cannot give records nothing;
// a non-reader is refused, and anything but a valid content signature with a payload is not found.
func TestVerifyAttestationRecordsTheGatewaysAnswer(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	gateway := &fakeTrustGateway{}
	server := gateway.serve(t)
	t.Setenv("FILE_INTERNAL_URL", server.URL)
	f := newDocumentFixture(t)
	ctx := t.Context()
	intact, tampered := signedCopy(t, f, f.member, "valid", 1, []byte("%PDF- signed")), signedCopy(t, f, f.member, "valid", 1, []byte("%PDF- tampered"))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload_file_id FROM attestation WHERE id=$1`, tampered).Scan(&gateway.tampered))
	pending := signedCopy(t, f, f.member, "pending", 0, nil)
	var card uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO attestation(kind_id,subject_entity_id,format)
 SELECT id,$1,'jws' FROM attribute_type WHERE namespace='trust' AND name='agent_model_card' RETURNING id`, f.admin).Scan(&card))
	type answer struct {
		VerifyAttestation *struct {
			Verification struct{ Status string }
			VerifiedAt   *time.Time
			Subject      *struct{ ID uuid.UUID }
		}
	}
	verify := func(actor, id uuid.UUID) (answer, []string) {
		t.Helper()
		var data answer
		codes := f.call(t, actor, `mutation($id:UUID!){verifyAttestation(id:$id){verification verifiedAt subject{id}}}`, map[string]any{"id": id}, &data)
		return data, codes
	}
	stored := func(id uuid.UUID) *time.Time {
		t.Helper()
		var at *time.Time
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT verified_at FROM attestation WHERE id=$1`, id).Scan(&at))
		return at
	}
	for id, status := range map[uuid.UUID]string{intact: "VERIFIED", tampered: "INVALID"} {
		data, codes := verify(f.admin, id)
		require.Empty(t, codes)
		require.Equal(t, status, data.VerifyAttestation.Verification.Status)
		require.Equal(t, f.memo, data.VerifyAttestation.Subject.ID)
		require.WithinDuration(t, *stored(id), *data.VerifyAttestation.VerifiedAt, time.Millisecond, "the answer is what was recorded")
	}
	for answer, code := range map[string]string{"503": "UNAVAILABLE", "garbage": "UNAVAILABLE", "404": "NOT_FOUND"} {
		gateway.set(answer)
		before := stored(intact)
		_, codes := verify(f.admin, intact)
		require.Equal(t, []string{code}, codes, "no signer mounted, an answer outside the contract, an unknown file: %s", answer)
		require.Equal(t, before, stored(intact), "nothing recorded")
	}
	server.Close()
	_, codes := verify(f.admin, intact)
	require.Equal(t, []string{"UNAVAILABLE"}, codes, "cmd/file down")
	_, codes = verify(f.outsider, intact)
	require.Equal(t, []string{"FORBIDDEN"}, codes)
	for _, id := range []uuid.UUID{pending, card, uuid.New()} {
		_, codes = verify(f.admin, id)
		require.Equal(t, []string{"NOT_FOUND"}, codes)
	}
	t.Setenv("FILE_INTERNAL_URL", "")
	bare := newDocumentFixture(t)
	codes = bare.call(t, bare.admin, `mutation($id:UUID!){verifyAttestation(id:$id){verifiedAt}}`,
		map[string]any{"id": signedCopy(t, bare, bare.member, "valid", 1, []byte("%PDF- signed"))}, &answer{})
	require.Equal(t, []string{"UNAVAILABLE"}, codes, "no file container, no signer")
}

// TestRequestSignatureOpensAPendingAttemptOnItsPreview: a contributor
// in an entitled space with a Cleverbase identity gets the pending attestation, its preview and the consent URL from one call to the file
// container. The preview opens to its creator only. Each refusal writes nothing; a failed start, refused or unanswered, leaves
// the attempt pending without a journey.
func TestRequestSignatureOpensAPendingAttemptOnItsPreview(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	gateway := &fakeTrustGateway{}
	t.Setenv("FILE_INTERNAL_URL", gateway.serve(t).URL)
	signer := uuid.New()
	kratosAdmin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identifiers := []string{"linkedin:someone"}
		if strings.HasSuffix(r.URL.Path, signer.String()) {
			identifiers = append(identifiers, "cleverbase:signer-subject")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"credentials": map[string]any{"oidc": map[string]any{"identifiers": identifiers}}})
	}))
	t.Cleanup(kratosAdmin.Close)
	t.Setenv("AUTH_ORY_KRATOS_ADMIN_BASE_URL_SERVER", kratosAdmin.URL)
	f := newDocumentFixture(t)
	gateway.pool = f.pool
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2,'bound',now())`, f.admin, signer)
	require.NoError(t, err)
	type session struct {
		RequestSignature *struct {
			Attestation struct {
				ID, Status, SubjectHash string
				ExpiresAt               *time.Time
				Subject                 *struct{ ID uuid.UUID }
			}
			Preview struct {
				ID        uuid.UUID
				URL, Mime string
			}
			RedirectURL string
			ExpiresAt   time.Time
		}
	}
	const request = `mutation($subject:UUID!){requestSignature(subject:$subject){attestation{id status subjectHash expiresAt subject{id} payloadFile{id}}
 preview{id url mime} redirectUrl expiresAt}}`
	sign := func(actor, subject uuid.UUID) (session, []string) {
		t.Helper()
		var data session
		return data, f.call(t, actor, request, map[string]any{"subject": subject}, &data)
	}
	attempts := func() (n int) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM attestation WHERE subject_entity_id=$1`, f.memo).Scan(&n))
		return n
	}
	for _, refusal := range []struct {
		actor, subject uuid.UUID
		code           string
	}{{f.admin, f.space, "NOT_FOUND"}, {f.outsider, f.memo, "FORBIDDEN"}, {f.admin, f.memo, "ENTITLEMENT"}} {
		_, codes := sign(refusal.actor, refusal.subject)
		require.Equal(t, []string{refusal.code}, codes)
	}
	_, err = f.pool.Exec(ctx, `WITH p AS (INSERT INTO license_plan(name,scope) VALUES($1,'space') RETURNING id),
 e AS (INSERT INTO plan_entitlement(plan_id,entitlement) SELECT id,'space-flag-memo-signing' FROM p)
 INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$2 FROM p`, "signing-"+uuid.NewString(), f.space)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE identity_binding SET external_id=$2 WHERE actor_id=$1`, f.admin, uuid.New())
	require.NoError(t, err)
	_, codes := sign(f.admin, f.memo)
	require.Equal(t, []string{"VALIDATION"}, codes, "no Cleverbase identity")
	require.Contains(t, f.graphql(t, ctx, f.admin, request, map[string]any{"subject": f.memo}).Body.String(),
		"Link a Cleverbase identity before signing this memo", "the guidance reaches the caller")
	require.Equal(t, []any{0, 0}, []any{attempts(), len(gateway.starts)}, "each refusal writes nothing")

	_, err = f.pool.Exec(ctx, `UPDATE identity_binding SET external_id=$2 WHERE actor_id=$1`, f.admin, signer)
	require.NoError(t, err)
	data, codes := sign(f.admin, f.memo)
	require.Empty(t, codes)
	got := data.RequestSignature
	require.Equal(t, []any{"pending", f.memo, "/api/files/" + got.Preview.ID.String(), "https://consent.example/authorize"},
		[]any{got.Attestation.Status, got.Attestation.Subject.ID, got.Preview.URL, got.RedirectURL})
	var stored struct {
		status, claims string
		hash           []byte
		issuer         *uuid.UUID
		payload        *uuid.UUID
		expires        *time.Time
		deadline       time.Time
		journey        *string
		owner          *uuid.UUID
		creator        uuid.UUID
		attached       string
	}
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.status,a.claims::text,a.subject_hash,a.issuer_actor_id,a.payload_file_id,a.expires_at,
 (a.session->>'deadline')::timestamptz,a.session->>'gateway',f.owner_entity_id,f.created_by,f.attachment_state
 FROM attestation a CROSS JOIN file f WHERE a.id=$1 AND f.id=$2`, got.Attestation.ID, got.Preview.ID).Scan(&stored.status, &stored.claims,
		&stored.hash, &stored.issuer, &stored.payload, &stored.expires, &stored.deadline, &stored.journey, &stored.owner, &stored.creator, &stored.attached))
	require.Equal(t, []any{"pending", "{}", []byte(nil), f.admin, (*uuid.UUID)(nil), (*time.Time)(nil), (*string)(nil), (*uuid.UUID)(nil), f.admin, "never"},
		[]any{stored.status, stored.claims, stored.hash, *stored.issuer, stored.payload, stored.expires, stored.journey, stored.owner, stored.creator, stored.attached},
		"no journey yet: the deadline alone; the preview is a temporary of its creator")
	require.WithinDuration(t, time.Now().Add(app.TrustCallTimeout), stored.deadline, 15*time.Second, "the start call's own timeout")
	require.Nil(t, got.Attestation.ExpiresAt, "a content signature has no validity expiry")
	require.Empty(t, got.Attestation.SubjectHash)
	var bucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT entity_bucket($1)`, f.memo).Scan(&bucket))
	require.Equal(t, []app.SigningStart{{Attestation: uuid.MustParse(got.Attestation.ID), Bucket: bucket, Creator: f.admin,
		Signer: "signer-subject", Page: "/" + spaceHandle(t, f) + "/collaboration/memo-post/memo"}}, gateway.starts,
		"one call names the attempt, the preview's bucket and creator, the signer and the page the return lands on")

	access := &app.FileAccessService{Repository: f.store}
	for actor, reads := range map[uuid.UUID]bool{f.admin: true, f.member: false, f.outsider: false} {
		result, err := access.Check(app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor}), actor, got.Preview.ID, app.FileAccessRequest{})
		require.NoError(t, err)
		require.Equal(t, reads, result.Allowed, "the preview opens to its creator only")
	}

	// a template's document body is no signing subject, in the same entitled space and to the same contributor
	var body uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `WITH t AS (INSERT INTO template(id,kind)
 VALUES(create_entity_with_profile('template',$1,NULL,'Memo template',p_created_by=>$2),'document') RETURNING id)
 INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',t.id,NULL,'Memo body',NULL,NULL,$2,'richtext'),
 'richtext','standalone' FROM t RETURNING id`, f.space, f.admin).Scan(&body))
	var signable struct {
		Node struct{ Can struct{ Privileges []string } }
		Live struct{ Can struct{ Sign bool } }
		Body struct{ Can struct{ Sign bool } }
	}
	require.Empty(t, f.call(t, f.admin, `query($body:UUID!,$memo:UUID!){node(id:$body){... on Document{can{privileges}}}
 live:node(id:$memo){... on Document{can{sign}}} body:node(id:$body){... on Document{can{sign}}}}`,
		map[string]any{"body": body, "memo": f.memo}, &signable))
	require.Contains(t, signable.Node.Can.Privileges, "CONTRIBUTE")
	require.Equal(t, []bool{true, false}, []bool{signable.Live.Can.Sign, signable.Body.Can.Sign}, "the live memo signs, the template's body does not")
	starts := len(gateway.starts)
	_, codes = sign(f.admin, body)
	require.Equal(t, []string{"VALIDATION"}, codes)
	require.Contains(t, f.graphql(t, ctx, f.admin, request, map[string]any{"subject": body}).Body.String(), "A template's document is not signed")
	var bodyAttempts int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM attestation WHERE subject_entity_id=$1`, body).Scan(&bodyAttempts))
	require.Equal(t, []int{0, starts}, []int{bodyAttempts, len(gateway.starts)}, "nothing written, no call made")

	for failure, code := range map[string]string{"503": "UNAVAILABLE", "garbage": "UNAVAILABLE", "broken": "UNAVAILABLE", "404": "NOT_FOUND"} {
		gateway.set(failure)
		_, codes = sign(f.admin, f.memo)
		require.Equal(t, []string{code}, codes, "the start failed: %s", failure)
	}
	gateway.refusal = "Memo PDF supports at most 20 images" // the document's refusal reaches the signer
	require.Contains(t, f.graphql(t, ctx, f.admin, request, map[string]any{"subject": f.memo}).Body.String(), gateway.refusal)
	var pending int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM attestation WHERE subject_entity_id=$1 AND status='pending' AND session->'gateway' IS NULL`, f.memo).Scan(&pending))
	require.Equal(t, 6, pending, "a failed start's attempt has no journey and is over at its deadline")
}

// spaceHandle is the handle of the fixture's space, the first part of its pages.
func spaceHandle(t *testing.T, f *documentFixture) (handle string) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT handle FROM entity WHERE id=$1`, f.space).Scan(&handle))
	return handle
}

// signingJourney is a pending attempt as its row holds it: its deadline, its journey as the gateway left it ("" for none) and, once
// completed, the published result, its preview and result temporaries of the signer.
type signingJourney struct{ id, preview, result uuid.UUID }

func openJourney(t *testing.T, f *documentFixture, subject, issuer uuid.UUID, deadline time.Duration, journey, reason string) signingJourney {
	t.Helper()
	ctx := t.Context()
	file := func() uuid.UUID {
		id, hash := uuid.New(), sha256.Sum256([]byte(uuid.NewString()))
		_, err := f.pool.Exec(ctx, `WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,4,true))
 INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 VALUES($3,entity_bucket($4),$1,'application/pdf',4,'signed.pdf','{"format":"application/pdf","format_version":1}',$5,'never')`,
			hash[:], hex.EncodeToString(hash[:]), id, subject, issuer)
		require.NoError(t, err)
		return id
	}
	j := signingJourney{preview: file()}
	session := map[string]any{"deadline": time.Now().Add(deadline)}
	if journey != "" {
		session["correlationId"], session["previewFileId"], session["previewHash"] = uuid.NewString(), j.preview, strings.Repeat("ab", 32)
		gateway := map[string]any{"Status": journey, "Reason": reason}
		if journey == "completed" {
			j.result = file()
			session["resultFileId"], gateway["Evidence"] = j.result, []byte(`{"signer":"Signer Name"}`)
		}
		session["gateway"] = gateway
	}
	value, err := json.Marshal(session)
	require.NoError(t, err)
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO attestation(kind_id,subject_entity_id,issuer_actor_id,format,status,session)
 SELECT id,$1,$2,'pades','pending',$3 FROM attribute_type WHERE namespace='trust' AND name='content_signature' RETURNING id`,
		subject, issuer, value).Scan(&j.id))
	return j
}

// journeyRow is an attempt's row and which of its two files is still there.
type journeyRow struct {
	status, claims  string
	hash            []byte
	payload         *uuid.UUID
	session         []byte
	expires         *time.Time
	preview, result bool
}

func storedJourney(t *testing.T, f *documentFixture, j signingJourney) (r journeyRow) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status,claims::text,subject_hash,payload_file_id,session,expires_at,
 EXISTS(SELECT FROM file WHERE id=$2),EXISTS(SELECT FROM file WHERE id=$3) FROM attestation WHERE id=$1`, j.id, j.preview, j.result).Scan(
		&r.status, &r.claims, &r.hash, &r.payload, &r.session, &r.expires, &r.preview, &r.result))
	return r
}

// TestAStartOnADeletedDocumentOpensNothing: a document deleted after the admission (here, while the signer's identity is
// read) or before the pending write has no row to attest, so the start is NOT_FOUND, no attempt is left on its tombstone and the file
// container is not called.
func TestAStartOnADeletedDocumentOpensNothing(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	gateway := &fakeTrustGateway{}
	t.Setenv("FILE_INTERNAL_URL", gateway.serve(t).URL)
	signer := uuid.New()
	admitted := func() {}
	kratosAdmin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		admitted()
		_ = json.NewEncoder(w).Encode(map[string]any{"credentials": map[string]any{"oidc": map[string]any{"identifiers": []string{"cleverbase:signer-subject"}}}})
	}))
	t.Cleanup(kratosAdmin.Close)
	t.Setenv("AUTH_ORY_KRATOS_ADMIN_BASE_URL_SERVER", kratosAdmin.URL)
	f := newDocumentFixture(t)
	gateway.pool = f.pool
	ctx := t.Context()
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at) VALUES($1,'kratos',$2,'bound',now())`, []any{f.admin, signer}},
		{`WITH p AS (INSERT INTO license_plan(name,scope) VALUES($1,'space') RETURNING id),
 e AS (INSERT INTO plan_entitlement(plan_id,entitlement) SELECT id,'space-flag-memo-signing' FROM p)
 INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$2 FROM p`, []any{"signing-" + uuid.NewString(), f.space}},
	} {
		_, err := f.pool.Exec(ctx, statement.sql, statement.args...)
		require.NoError(t, err)
	}
	var deleted []string
	admitted = func() { // past the verdict and the entitlement, before the pending write
		var data map[string]any
		deleted = f.call(t, f.admin, `mutation($id:UUID!){deleteDocument(id:$id){deletedId}}`, map[string]any{"id": f.memo}, &data)
	}
	var data map[string]any
	codes := f.call(t, f.admin, `mutation($s:UUID!){requestSignature(subject:$s){attestation{id}}}`, map[string]any{"s": f.memo}, &data)
	require.Empty(t, deleted, "the document's deletion succeeds")
	require.Equal(t, []string{"NOT_FOUND"}, codes)
	require.Empty(t, gateway.starts, "no journey is started")
	as := app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin})
	_, _, err := f.store.OpenSigningAttempt(as, f.memo, []byte(`{}`))
	require.ErrorIs(t, err, domain.ErrNotFound, "the pending write itself matches no document row")
	var attempts int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM attestation WHERE subject_entity_id=$1`, f.memo).Scan(&attempts))
	require.Zero(t, attempts, "nothing is left on the tombstone")
}

// TestCompleteSignatureEndsTheAttemptOnce: the signer's own mutation ends an
// attempt whose journey is over, by its row alone, exactly once, with its session cleared; CONTRIBUTE on the subject is its one gate and
// the answer is the normal READ read, null without it; a running journey ends nothing.
func TestCompleteSignatureEndsTheAttemptOnce(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	type answer struct {
		CompleteSignature *struct {
			ID, Status  string
			Subject     *struct{ ID uuid.UUID }
			PayloadFile *struct{ ID uuid.UUID }
		}
	}
	complete := func(actor, id uuid.UUID) (answer, []string) {
		t.Helper()
		var data answer
		codes := f.call(t, actor, `mutation($id:UUID!){completeSignature(attestation:$id){id status subject{id} payloadFile{id}}}`, map[string]any{"id": id}, &data)
		return data, codes
	}
	ahead, past := 10*time.Minute, -time.Minute

	signed := openJourney(t, f, f.memo, f.admin, ahead, "completed", "")
	data, codes := complete(f.admin, signed.id)
	require.Empty(t, codes)
	require.Equal(t, []any{"valid", f.memo, signed.result}, []any{data.CompleteSignature.Status, data.CompleteSignature.Subject.ID, data.CompleteSignature.PayloadFile.ID})
	r := storedJourney(t, f, signed)
	require.Equal(t, []any{"valid", `{"signer": "Signer Name"}`, signed.result, []byte(nil), (*time.Time)(nil), false, true},
		[]any{r.status, r.claims, *r.payload, r.session, r.expires, r.preview, r.result}, "session cleared, preview removed, no validity expiry")
	require.Equal(t, strings.Repeat("ab", 32), hex.EncodeToString(r.hash), "the preview's digest, from the session")
	var owner uuid.UUID
	var attached string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT owner_entity_id,attachment_state FROM file WHERE id=$1`, signed.result).Scan(&owner, &attached))
	require.Equal(t, []any{f.memo, "attached"}, []any{owner, attached}, "the signed PDF is the memo's file")
	data, codes = complete(f.admin, signed.id)
	require.Empty(t, codes)
	require.Equal(t, "valid", data.CompleteSignature.Status, "a replay is answered as it stands")
	require.Equal(t, r, storedJourney(t, f, signed), "and writes nothing")

	for _, c := range []struct {
		journey, reason, end string
		deadline             time.Duration
	}{
		{"declined", "", "cancelled", ahead}, {"failed", "provider_error", "failed", ahead}, {"failed", "authorization_expired", "expired", ahead},
		{"failed", "session_expired", "expired", ahead}, {"authorizing", "", "expired", past}, {"completed", "", "expired", past},
		{"declined", "", "expired", past}, {"", "", "expired", past},
	} {
		j := openJourney(t, f, f.memo, f.admin, c.deadline, c.journey, c.reason)
		data, codes := complete(f.admin, j.id)
		require.Empty(t, codes, c.journey)
		require.Equal(t, c.end, data.CompleteSignature.Status, "%s %s %s", c.journey, c.reason, c.deadline)
		r := storedJourney(t, f, j)
		require.Equal(t, []any{c.end, (*uuid.UUID)(nil), []byte(nil)}, []any{r.status, r.payload, r.session}, c.journey)
		if c.journey != "" {
			require.False(t, r.preview || r.result, "%s: preview and any result released", c.journey)
		}
	}
	for _, journey := range []string{"", "authorizing"} {
		j := openJourney(t, f, f.memo, f.admin, ahead, journey, "")
		before := storedJourney(t, f, j)
		data, codes := complete(f.admin, j.id)
		require.Empty(t, codes)
		require.Equal(t, "pending", data.CompleteSignature.Status, "still running")
		require.Equal(t, before, storedJourney(t, f, j), "nothing ended")
	}

	// the gates: another actor's attempt, another kind, CONTRIBUTE lost; each leaves the row as it was
	foreign := openJourney(t, f, f.memo, f.member, ahead, "completed", "")
	_, codes = complete(f.admin, foreign.id)
	require.Equal(t, []string{"NOT_FOUND"}, codes, "another actor's attempt")
	var card uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO attestation(kind_id,subject_entity_id,issuer_actor_id,format)
 SELECT id,$1,$2,'jws' FROM attribute_type WHERE namespace='trust' AND name='agent_model_card' RETURNING id`, f.admin, f.admin).Scan(&card))
	_, codes = complete(f.admin, card)
	require.Equal(t, []string{"NOT_FOUND"}, codes, "another kind of attestation")
	_, codes = complete(f.admin, uuid.New())
	require.Equal(t, []string{"NOT_FOUND"}, codes, "no attestation")
	lost := openJourney(t, f, f.memo, f.outsider, ahead, "completed", "")
	_, codes = complete(f.outsider, lost.id)
	require.Equal(t, []string{"FORBIDDEN"}, codes, "CONTRIBUTE lost")
	require.Equal(t, "pending", storedJourney(t, f, lost).status)

	// the document's creator holds CONTRIBUTE without READ once they lose the space: the mutation ends the attempt and answers null, and no
	// status, subject or file of it is served
	var private uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Private memo',NULL,NULL,$2,'richtext'),'richtext','standalone' RETURNING id`,
		f.space, f.outsider).Scan(&private))
	unread := openJourney(t, f, private, f.outsider, ahead, "completed", "")
	data, codes = complete(f.outsider, unread.id)
	require.Empty(t, codes)
	require.Nil(t, data.CompleteSignature, "no READ, no row")
	require.Equal(t, "valid", storedJourney(t, f, unread).status, "the mutation ended it")
	_, codes = complete(f.outsider, unread.id)
	require.Empty(t, codes)
	var read struct{ Node *struct{ ID uuid.UUID } }
	f.call(t, f.outsider, `query($id:UUID!){node(id:$id){id}}`, map[string]any{"id": private}, &read)
	require.Nil(t, read.Node, "the document is not readable either")
}

// TestTheSignersOwnAttemptsReadAsTheyWouldEnd, row by row as Document.attestations serves it: a pending attempt reads as
// completeSignature would end it, except that a completed journey reads pending until the final transaction records it valid
// (TestOneReadingOfAPendingAttempt is the ends).
func TestTheSignersOwnAttemptsReadAsTheyWouldEnd(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ahead, past := 10*time.Minute, -time.Minute
	want := map[uuid.UUID]string{}
	for _, c := range []struct {
		journey, reason string
		deadline        time.Duration
		read            string
	}{
		{"", "", ahead, "pending"}, {"", "", past, "expired"}, {"authorizing", "", ahead, "pending"}, {"authorizing", "", past, "expired"},
		{"declined", "", ahead, "cancelled"}, {"declined", "", past, "expired"}, {"failed", "provider_error", ahead, "failed"},
		{"failed", "", ahead, "failed"}, {"failed", "authorization_expired", ahead, "expired"}, {"failed", "session_expired", ahead, "expired"},
		{"completed", "", ahead, "pending"}, {"completed", "", past, "expired"},
	} {
		want[openJourney(t, f, f.memo, f.admin, c.deadline, c.journey, c.reason).id] = c.read
	}
	var data struct {
		Node struct{ Attestations []struct{ ID, Status string } }
	}
	require.Empty(t, f.call(t, f.admin, `query($id:UUID!){node(id:$id){... on Document{attestations{id status}}}}`, map[string]any{"id": f.memo}, &data))
	got := map[uuid.UUID]string{}
	for _, a := range data.Node.Attestations {
		got[uuid.MustParse(a.ID)] = a.Status
	}
	require.Equal(t, want, got)
	var stored int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM attestation WHERE subject_entity_id=$1 AND status='pending'`, f.memo).Scan(&stored))
	require.Equal(t, len(want), stored, "a read writes nothing")
}

// TestTheFinalTransactionDecidesOnTheRowItWrites: an end decided before the deadline and written after it,
// on a journey that moved on, or on a result that is gone matches no row; of two racing ends exactly one writes.
func TestTheFinalTransactionDecidesOnTheRowItWrites(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	as := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	end := func(j signingJourney, journey, end string, past bool) bool {
		t.Helper()
		ended, err := f.store.EndSigningAttempt(as, app.SigningEnd{ID: j.id, Journey: journey, End: end, Past: past})
		require.NoError(t, err)
		return ended
	}
	boundary := openJourney(t, f, f.memo, f.admin, time.Minute, "completed", "")
	_, err := f.pool.Exec(t.Context(), `UPDATE attestation SET session=jsonb_set(session,'{deadline}',to_jsonb(now()-interval '1 second')) WHERE id=$1`, boundary.id)
	require.NoError(t, err)
	require.False(t, end(boundary, "completed", "valid", false), "read completed before the deadline, written after it")
	require.Equal(t, "pending", storedJourney(t, f, boundary).status)
	require.True(t, end(boundary, "completed", "expired", true), "the deadline decides")
	require.Equal(t, []any{"expired", false, false}, []any{storedJourney(t, f, boundary).status, storedJourney(t, f, boundary).preview, storedJourney(t, f, boundary).result})

	moved := openJourney(t, f, f.memo, f.admin, time.Minute, "completed", "")
	require.False(t, end(moved, "authorizing", "expired", true), "the journey is not as it was read")
	require.Equal(t, "pending", storedJourney(t, f, moved).status)
	require.False(t, end(signingJourney{id: uuid.New()}, "", "expired", true), "an attempt that is gone ends nothing")

	gone := openJourney(t, f, f.memo, f.admin, time.Minute, "completed", "")
	_, err = f.pool.Exec(t.Context(), `DELETE FROM file WHERE id=$1`, gone.result)
	require.NoError(t, err)
	require.False(t, end(gone, "completed", "valid", false), "its result is gone")
	require.Equal(t, "pending", storedJourney(t, f, gone).status, "it ends expired at its deadline")
	_, err = f.pool.Exec(t.Context(), `DELETE FROM file WHERE id=$1`, gone.preview)
	require.NoError(t, err)

	noPreview := openJourney(t, f, f.memo, f.admin, time.Minute, "completed", "")
	_, err = f.pool.Exec(t.Context(), `DELETE FROM file WHERE id=$1`, noPreview.preview)
	require.NoError(t, err)
	require.True(t, end(noPreview, "completed", "valid", false), "the digest is in the session, the preview is not needed")
	require.Equal(t, strings.Repeat("ab", 32), hex.EncodeToString(storedJourney(t, f, noPreview).hash))

	racing := openJourney(t, f, f.memo, f.admin, time.Minute, "declined", "")
	results := make(chan bool, 4)
	for range 4 {
		go func() {
			ended, err := f.store.EndSigningAttempt(as, app.SigningEnd{ID: racing.id, Journey: "declined", End: "cancelled"})
			results <- ended && err == nil
		}()
	}
	won := 0
	for range 4 {
		if <-results {
			won++
		}
	}
	require.Equal(t, 1, won, "one of the racing ends writes")
	require.Error(t, func() error {
		_, err := f.store.EndSigningAttempt(as, app.SigningEnd{ID: openJourney(t, f, f.memo, f.admin, time.Minute, "declined", "").id, Journey: "declined", End: "undeclared"})
		return err
	}(), "only declared transitions")
}

// TestTheAttestationFamilyExpiresWhatIsOverdue runs with the real families: each pending attempt past its deadline ends
// expired whatever its journey reached, its files released and its session cleared, and the offers are still swept; fresh attempts are
// untouched; a second pass finds nothing; the family is declared and active.
func TestTheAttestationFamilyExpiresWhatIsOverdue(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	families, err := f.store.RetentionFamilies(app.WithActor(ctx, app.ActorContext{Requester: f.coreActor, Effective: f.coreActor}))
	require.NoError(t, err)
	require.Equal(t, []string{"attestation", "credential", "offer"}, families)
	journeys := []string{"", "authorizing", "completed", "declined"}
	overdue := make([]signingJourney, 0, len(journeys))
	for _, journey := range journeys {
		overdue = append(overdue, openJourney(t, f, f.memo, f.admin, -time.Minute, journey, ""))
	}
	fresh := []signingJourney{openJourney(t, f, f.memo, f.admin, time.Minute, "authorizing", ""), openJourney(t, f, f.memo, f.admin, time.Minute, "completed", "")}
	core := app.WithActor(ctx, app.ActorContext{Requester: f.coreActor, Effective: f.coreActor})
	sweep := app.ExpireSigningAttempts(f.store)
	require.NoError(t, sweep(core))
	for _, j := range overdue {
		r := storedJourney(t, f, j)
		require.Equal(t, []any{"expired", []byte(nil), (*uuid.UUID)(nil), false}, []any{r.status, r.session, r.payload, r.result}, "ended, cleared, released")
	}
	for _, j := range fresh {
		r := storedJourney(t, f, j)
		require.Equal(t, []any{"pending", true}, []any{r.status, r.preview}, "a fresh attempt is untouched")
		require.NotEmpty(t, r.session)
	}
	require.NoError(t, sweep(core), "a second pass finds nothing")
}

// TestDocumentPage is where a signing return lands: the document's page, its post's for an Office document of a post.
func TestDocumentPage(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	ctx := t.Context()
	as := app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin})
	handle := spaceHandle(t, f)
	page, err := f.services.Boot.DocumentPage(as, f.memo)
	require.NoError(t, err)
	require.Equal(t, "/"+handle+"/collaboration/memo-post/memo", page)
	_, err = f.services.Boot.DocumentPage(as, uuid.New())
	require.ErrorIs(t, err, domain.ErrNotFound, "no document, no page")
	var officePost, office uuid.UUID
	officeHandle := "office-" + uuid.NewString()[:8]
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',$1,$3,
 'Office post',NULL,NULL,$2),'document' RETURNING id`, f.space, f.admin, officeHandle).Scan(&officePost))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',$1,NULL,
 'Office',NULL,NULL,$2,'office_text'),'office_text','content' RETURNING id`, officePost, f.admin).Scan(&office))
	officePage, err := f.services.Boot.DocumentPage(as, office)
	require.NoError(t, err)
	require.Equal(t, "/"+handle+"/collaboration/"+officeHandle, officePage, "an Office document of a post has no URL: it lands on its post's page")
}
