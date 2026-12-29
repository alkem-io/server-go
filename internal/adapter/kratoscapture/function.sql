DECLARE
    captured_id uuid;
    credential text;
BEGIN
    IF TG_TABLE_NAME = 'identities' THEN
        IF TG_OP = 'DELETE' THEN captured_id := OLD.id; ELSE captured_id := NEW.id; END IF;
    ELSE
        IF TG_OP = 'DELETE' THEN captured_id := OLD.identity_id; ELSE captured_id := NEW.identity_id; END IF;
    END IF;
    IF TG_TABLE_NAME = 'identity_credentials' THEN
        -- What changed: the credential's type and its row before and after, a WebAuthn credential with its keys' metadata.
        SELECT name INTO credential FROM public.identity_credential_types
        WHERE id IN (OLD.identity_credential_type_id, NEW.identity_credential_type_id);
        INSERT INTO public.kratos_outbox(identity_id, source, op, credential_type, old_created_at, new_created_at, old_keys, new_keys)
        VALUES (captured_id, TG_TABLE_NAME, TG_OP, credential, OLD.created_at, NEW.created_at,
            CASE WHEN credential = 'webauthn' THEN OLD.config->'credentials' END,
            CASE WHEN credential = 'webauthn' THEN NEW.config->'credentials' END);
    ELSE
        INSERT INTO public.kratos_outbox(identity_id, source, op) VALUES (captured_id, TG_TABLE_NAME, TG_OP);
    END IF;
    PERFORM pg_notify('kratos_capture', '');
    RETURN NULL;
END;
