CREATE TABLE IF NOT EXISTS public.kratos_outbox (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    identity_id uuid NOT NULL,
    source text NOT NULL CHECK (source IN ('identities', 'identity_verifiable_addresses', 'identity_credentials')),
    op text NOT NULL CHECK (op IN ('INSERT', 'UPDATE', 'DELETE')),
    changed_at timestamptz NOT NULL DEFAULT now()
);
-- The hint read and its acknowledgement select one identity's rows; without this index each scans the queue.
CREATE INDEX IF NOT EXISTS kratos_outbox_identity_id_id ON public.kratos_outbox (identity_id, id);
CREATE TABLE IF NOT EXISTS public.kratos_capture_state (
    key text PRIMARY KEY,
    value text,
    updated_at timestamptz
);
