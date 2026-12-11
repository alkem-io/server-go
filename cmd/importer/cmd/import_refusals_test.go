package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// legacyEnvelope encrypts plain as @hedger/nestjs-encryption 0.1.5 does (AES-256-CBC, HMAC-SHA256 over ciphertext || IV,
// base64 JSON); pad false leaves a block-aligned plaintext unpadded, as a corrupted envelope.
func legacyEnvelope(t *testing.T, key, plain []byte, pad bool) string {
	t.Helper()
	block, err := aes.NewCipher(key)
	require.NoError(t, err)
	iv := bytes.Repeat([]byte{0x07}, aes.BlockSize)
	text := append([]byte{}, plain...)
	if pad {
		padding := aes.BlockSize - len(plain)%aes.BlockSize
		text = append(text, bytes.Repeat([]byte{byte(padding)}, padding)...)
	}
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(text, text)
	mac := hmac.New(sha256.New, key)
	mac.Write(text)
	mac.Write(iv)
	envelope, err := json.Marshal(map[string][]byte{"iv": iv, "cipherText": text, "hmac": mac.Sum(nil)})
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(envelope)
}

// VCA02: each persona carries its prompts, prompt graph and model; an assistant id is decrypted into the
// configuration and an API key resealed as a secret; a prompt or envelope the legacy decoder rejects refuses the persona
// with its reason and leaves the rest of the import standing.
func TestImporterPersonaEnvelopesPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Persona envelopes")
	legacyKey := bytes.Repeat([]byte{0x23}, 32)
	personas := map[string]struct {
		prompt, external string
		graph            *string
	}{
		"refused-prompt": {prompt: "not json"},
		"graph-model":    {prompt: `["be brief"]`, external: `{"model":"fixture-model"}`, graph: new(`{"nodes":[]}`)},
		"assistant":      {prompt: "[]", external: `{"assistantId":"` + legacyEnvelope(t, legacyKey, []byte("asst-fixture"), true) + `"}`},
		"bad-assistant":  {prompt: "[]", external: `{"assistantId":"not an envelope"}`},
		"bad-padding":    {prompt: "[]", external: `{"apiKey":"` + legacyEnvelope(t, legacyKey, bytes.Repeat([]byte{0}, 16), false) + `"}`},
		"bad-text":       {prompt: "[]", external: `{"apiKey":"` + legacyEnvelope(t, legacyKey, []byte{0xff, 0xfe}, true) + `"}`},
	}
	ids := map[string]uuid.UUID{}
	for name, p := range personas {
		ids[name] = uuid.New()
		f.exec(t, `INSERT INTO ai_persona(id,version,engine,prompt,"externalConfig","promptGraph")
 VALUES($1,1,'generic-openai',$2,nullif($3,''),$4::jsonb)`, ids[name], p.prompt, p.external, p.graph)
	}
	legacyPath, targetPath := filepath.Join(f.dir, "legacy.key"), filepath.Join(f.dir, "target.keys")
	require.NoError(t, os.WriteFile(legacyPath, legacyKey, 0o600))
	keyring, err := json.Marshal(map[string]string{"2": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32))})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(targetPath, keyring, 0o600))
	t.Setenv("SECRETBOX_ACTIVE_VERSION", "2")
	f.bindDSNs(t)
	output, err := f.run(t, "--legacy-encryption-key-file", legacyPath, "--target-secretbox-key-file", targetPath)
	require.NoError(t, err, "%s", output)

	configs := map[uuid.UUID]map[string]any{}
	rows, err := f.target.Query(t.Context(), `SELECT id,config FROM ai_persona WHERE id=ANY($1)`, []uuid.UUID{ids["graph-model"], ids["assistant"]})
	require.NoError(t, err)
	for rows.Next() {
		var id uuid.UUID
		var config map[string]any
		require.NoError(t, rows.Scan(&id, &config))
		configs[id] = config
	}
	require.NoError(t, rows.Err())
	require.Equal(t, map[string]any{"prompts": []any{"be brief"}, "prompt_graph": map[string]any{"nodes": []any{}}, "model": "fixture-model"},
		configs[ids["graph-model"]])
	require.Equal(t, map[string]any{"prompts": []any{}, "external": map[string]any{"assistant_id": "asst-fixture"}}, configs[ids["assistant"]])
	refusals := f.report(t)["VCA02"].Refusals
	require.Equal(t, []uuid.UUID{ids["refused-prompt"]}, refusals["invalid_persona_prompt"].IDs)
	require.Equal(t, []uuid.UUID{ids["bad-assistant"]}, refusals["invalid_persona_assistant_envelope"].IDs)
	require.ElementsMatch(t, []uuid.UUID{ids["bad-padding"], ids["bad-text"]}, refusals["invalid_persona_key_envelope"].IDs)
	var refusedRows int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM entity WHERE id=ANY($1)`,
		[]uuid.UUID{ids["refused-prompt"], ids["bad-assistant"], ids["bad-padding"], ids["bad-text"]}).Scan(&refusedRows))
	require.Zero(t, refusedRows)
}

// MEM01: a mapped credential lands only on a loaded resource of its declared kind; otherwise it is refused with the
// reason, counted, and the import goes on.
func TestImporterCredentialResourceRefusalsPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Credential holder", "Credential other")
	unloaded, mismatch, refused := uuid.New(), uuid.New(), f.spaces[5]
	// The importer refuses a space without its privacy setting (missing_space_facts); the source still holds it.
	f.exec(t, `UPDATE space SET settings=settings #- '{privacy,mode}' WHERE id=$1;
 INSERT INTO credential(id,version,type,"resourceID","actorId") VALUES
 ($2,1,'space-member',$1::uuid::text,$4),($3,1,'space-member',$5::uuid::text,$4)`,
		refused, unloaded, mismatch, f.users[0].ID, f.users[1].ID)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, "%s", output)
	refusals := f.report(t)["MEM01"].Refusals
	require.Equal(t, []uuid.UUID{unloaded}, refusals["unloaded_resource"].IDs)
	require.Equal(t, []uuid.UUID{mismatch}, refusals["resource_kind_mismatch"].IDs)
	var landed int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE id=ANY($1)`,
		[]uuid.UUID{unloaded, mismatch}).Scan(&landed))
	require.Zero(t, landed)
}

// A framing or document type outside the declared correspondence, or a starting board
// the legacy encoding cannot decode, stops the import before anything is committed.
func TestImporterUndeclaredPostSourceStopsPublicCommand(t *testing.T) {
	notZlib := base64.StdEncoding.EncodeToString([]byte("plain text"))
	full, err := base64.StdEncoding.DecodeString(startingBoardFixture(t))
	require.NoError(t, err)
	truncated := base64.StdEncoding.EncodeToString(full[:len(full)-6])
	for name, c := range map[string]struct {
		framing, document, board, want string
	}{
		"framing":         {framing: "hologram", want: "framing outside the declared kind correspondence"},
		"document":        {framing: "collabora_document", document: "hologram", want: "document source: type outside the declared correspondence"},
		"board-base64":    {framing: "none", board: "not base64!", want: "starting board of post"},
		"board-zlib":      {framing: "none", board: notZlib, want: "zlib: invalid header"},
		"board-truncated": {framing: "none", board: truncated, want: "unexpected EOF"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newImportFixture(t, "Undeclared author")
			post := f.framedCallout(t, f.spaces[0], c.framing)
			if c.document != "" {
				document, profile := uuid.New(), uuid.New()
				f.exec(t, `INSERT INTO profile(id,version,type,"displayName") VALUES($1,1,'collabora-document','Undeclared');
 INSERT INTO collabora_document(id,version,"documentType","originalMimeType","profileId") VALUES($2,1,$3,'text/plain',$1);
 UPDATE callout_framing SET "collaboraDocumentId"=$2 WHERE id=(SELECT "framingId" FROM callout WHERE id=$4)`, profile, document, c.document, post)
			}
			if c.board != "" {
				defaults := uuid.New()
				f.exec(t, `INSERT INTO callout_contribution_defaults(id,version,"whiteboardContent") VALUES($1,1,$2);
 UPDATE callout SET "contributionDefaultsId"=$1 WHERE id=$3`, defaults, c.board, post)
			}
			f.bindDSNs(t)
			output, err := f.run(t)
			require.ErrorContains(t, err, c.want, "%s", output)
			_, err = os.Stat(f.output)
			require.ErrorIs(t, err, os.ErrNotExist)
			var committed bool
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM entity WHERE entity_type='post')`).Scan(&committed))
			require.False(t, committed)
		})
	}
}

func startingBoardFixture(t *testing.T) string {
	t.Helper()
	return startingBoard(t, bytes.Repeat([]byte("board"), 64))
}

// A legacy post name outside the handle grammar is re-minted; its served URL changes and the receipt lists it.
func TestImporterPostServedURLChangePublicCommand(t *testing.T) {
	f := newImportFixture(t, "Served URL author")
	body := "Served URL body"
	post := f.textCallout(t, f.spaces[0], &f.users[0].ID, "published", &body)
	f.exec(t, `UPDATE callout SET "nameID"='Legacy_Callout_Name' WHERE id=$1`, post)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, "%s", output)
	require.Contains(t, f.report(t)["PST01/served_url"].AlteredIDs, post)
	var handle string
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT handle FROM entity WHERE id=$1`, post).Scan(&handle))
	require.Regexp(t, `^[a-z0-9](-?[a-z0-9])*$`, handle)
}

// The private operands are read before anything is written: a missing or malformed key file or Synapse DSN file, or no
// legacy storage file, stops the run on an untouched target; a receipt path that cannot be written fails the run after the
// import committed.
func TestImporterOperatorOperandsPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Operand author")
	f.bindDSNs(t)
	short, ring, missing := filepath.Join(f.dir, "short.key"), filepath.Join(f.dir, "ring.keys"), filepath.Join(f.dir, "absent")
	require.NoError(t, os.WriteFile(short, make([]byte, 31), 0o600))
	require.NoError(t, os.WriteFile(ring, []byte("not a keyring"), 0o600))
	t.Setenv("SECRETBOX_ACTIVE_VERSION", "2")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--legacy-encryption-key-file", missing}, "--legacy-encryption-key-file: open"},
		{[]string{"--legacy-encryption-key-file", short}, "exactly 32 raw bytes"},
		{[]string{"--target-secretbox-key-file", ring}, "--target-secretbox-key-file: SECRETBOX_KEYS must contain"},
		{[]string{"--synapse-dsn-file", missing}, "open Synapse capture"},
		{[]string{"--legacy-storage-file="}, "import: -legacy-storage-file is required"},
	} {
		_, err := f.run(t, c.args...)
		require.ErrorContains(t, err, c.want)
	}
	require.NoError(t, os.WriteFile(ring, []byte(`{"2":"malformed-fixture-key"}`), 0o600))
	output, err := f.run(t, "--target-secretbox-key-file", ring)
	require.ErrorContains(t, err, "SECRETBOX_KEYS requires base64-encoded keys")
	require.NotContains(t, string(output), "malformed-fixture-key")
	var untouched bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT to_regclass('public.entity') IS NULL`).Scan(&untouched))
	require.True(t, untouched)
	f.output = filepath.Join(missing, "import.json")
	_, err = f.run(t)
	require.ErrorContains(t, err, "no such file or directory")
	var committed bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM entity WHERE entity_type='space')`).Scan(&committed))
	require.True(t, committed, "the receipt is written after the commit")
}

// Storage targets are named uniquely; a configuration that names two targets alike stops the run before
// the import commits.
func TestImporterStorageTargetNamesPublicCommand(t *testing.T) {
	f := newImportFixture(t, "Storage operand author")
	f.bindDSNs(t)
	config := filepath.Join(f.dir, "duplicate-storage.json")
	targets, err := json.Marshal([]map[string]string{
		{"Name": "fixture", "Kind": "fs", "Endpoint": filepath.Join(f.dir, "targets", "fixture")},
		{"Name": "fixture", "Kind": "fs", "Endpoint": t.TempDir()},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config, targets, 0o600))
	_, err = f.run(t, "--file-storage-config", config)
	require.ErrorContains(t, err, "file storage target names must be nonempty and unique")
	var committed bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM entity WHERE entity_type='space')`).Scan(&committed))
	require.False(t, committed)
}
