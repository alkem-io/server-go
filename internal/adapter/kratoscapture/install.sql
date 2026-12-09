CREATE TABLE IF NOT EXISTS public.kratos_outbox (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    identity_id uuid NOT NULL,
    source text NOT NULL CHECK (source IN ('identities', 'identity_verifiable_addresses', 'identity_credentials')),
    op text NOT NULL CHECK (op IN ('INSERT', 'UPDATE', 'DELETE')),
    changed_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS public.kratos_capture_state (
    key text PRIMARY KEY,
    value text,
    updated_at timestamptz
);
