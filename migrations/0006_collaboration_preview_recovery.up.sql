-- An unchanged checkpoint is only attempted again after its retry time. Infinity records an intrinsic refusal.
ALTER TABLE public.document ADD COLUMN preview_retry_at timestamptz;
CREATE INDEX idx_document_missing_collaboration_preview ON public.document(preview_retry_at,id)
 WHERE doc_type IN ('excalidraw','richtext') AND content_file_id IS NOT NULL AND preview_file_id IS NULL;
