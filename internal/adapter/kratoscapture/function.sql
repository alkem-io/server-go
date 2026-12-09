DECLARE
    captured_id uuid;
BEGIN
    IF TG_TABLE_NAME = 'identities' THEN
        IF TG_OP = 'DELETE' THEN captured_id := OLD.id; ELSE captured_id := NEW.id; END IF;
    ELSE
        IF TG_OP = 'DELETE' THEN captured_id := OLD.identity_id; ELSE captured_id := NEW.identity_id; END IF;
    END IF;
    INSERT INTO public.kratos_outbox(identity_id, source, op) VALUES (captured_id, TG_TABLE_NAME, TG_OP);
    PERFORM pg_notify('kratos_capture', '');
    RETURN NULL;
END;
