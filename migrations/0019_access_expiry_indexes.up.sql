-- Read access deadlines by the interval since the last completed sweep.
CREATE INDEX idx_guest_access_expiry ON public.guest(expires_at);
CREATE INDEX idx_credential_access_expiry ON public.credential(expires_at) WHERE expires_at IS NOT NULL;
