CREATE TABLE IF NOT EXISTS public.kratos_outbox (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    identity_id uuid NOT NULL,
    source text NOT NULL CHECK (source IN ('identities', 'identity_verifiable_addresses', 'identity_credentials')),
    op text NOT NULL CHECK (op IN ('INSERT', 'UPDATE', 'DELETE')),
    changed_at timestamptz NOT NULL DEFAULT now()
);
-- A credential notice says what changed, so Core tells each second-factor change from the notices of the Kratos
-- transaction (tx) that made it; a v1 install gains the columns in place.
ALTER TABLE public.kratos_outbox
    ADD COLUMN IF NOT EXISTS tx xid8 NOT NULL DEFAULT pg_current_xact_id(),
    ADD COLUMN IF NOT EXISTS credential_type text,
    ADD COLUMN IF NOT EXISTS old_created_at timestamp,
    ADD COLUMN IF NOT EXISTS new_created_at timestamp,
    ADD COLUMN IF NOT EXISTS old_keys jsonb,
    ADD COLUMN IF NOT EXISTS new_keys jsonb;
-- The hint read and its acknowledgement select one identity's rows; without this index each scans the queue.
CREATE INDEX IF NOT EXISTS kratos_outbox_identity_id_id ON public.kratos_outbox (identity_id, id);
CREATE TABLE IF NOT EXISTS public.kratos_capture_state (
    key text PRIMARY KEY,
    value text,
    updated_at timestamptz
);
