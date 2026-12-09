CREATE TEMP TABLE import_documents ON COMMIT DROP AS
 SELECT s.*,d.id document_id,entity_bucket(d.id) bucket,
  CASE WHEN pg_input_is_valid(s.locator,'uuid') THEN s.locator::uuid END file_id
 FROM jsonb_to_recordset($1::jsonb->'bodies') s(id uuid,locator text,version integer,policy text,preview jsonb,draft timestamptz,is_memo boolean)
 LEFT JOIN document d ON d.id=s.id;

CREATE TEMP TABLE import_signing ON COMMIT DROP AS
 SELECT s.*,CASE WHEN s.status<>'signed' THEN 'not_signed/'||s.status
  WHEN d.id IS NULL THEN 'unmapped_document' WHEN e.id IS NULL THEN 'unmapped_signer'
  WHEN s.digest IS NULL OR s.digest!~'^[0-9a-fA-F]{64}$' THEN 'unmapped_digest'
  WHEN s.file_id IS NULL THEN 'missing_signed_pdf' END refusal,entity_bucket(d.id) bucket
 FROM jsonb_to_recordset($1::jsonb->'signing') s(id uuid,document_id uuid,actor_id uuid,created_at timestamptz,issued_at timestamptz,
  status text,digest text,file_id uuid,evidence jsonb)
 LEFT JOIN document d ON d.id=s.document_id LEFT JOIN entity e ON e.id=s.actor_id;
