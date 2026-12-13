-- +goose Up
SET LOCAL lock_timeout = '5s';
ALTER TABLE tickets ADD COLUMN scanner_message text CHECK (char_length(scanner_message) <= 500);
ALTER TABLE orders ADD COLUMN scanner_message text CHECK (char_length(scanner_message) <= 500);

-- Serialize ticket assignment and moves with even a raw order UPDATE, whose
-- NO KEY UPDATE lock would otherwise not conflict with the FK key-share lock.
-- +goose StatementBegin
CREATE FUNCTION scanner_message_lock_order_on_move() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.order_id IS NOT NULL AND TG_OP = 'INSERT' THEN
        -- A newly inserted row is invisible to an order-first reissue: wait
        -- rather than failing issuance during a concurrent note update.
        PERFORM 1 FROM orders WHERE id = NEW.order_id FOR SHARE;
    ELSIF NEW.order_id IS NOT NULL AND (OLD.order_id IS DISTINCT FROM NEW.order_id OR OLD.session_id IS DISTINCT FROM NEW.session_id) THEN
        -- A ticket move already holds the ticket row, while reissue locks the
        -- order first and then the ticket. Fail promptly for caller retry
        -- instead of waiting in the opposite order and producing a deadlock.
        PERFORM 1 FROM orders WHERE id = NEW.order_id FOR SHARE NOWAIT;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER scanner_message_lock_order_on_move BEFORE INSERT OR UPDATE OF order_id, session_id ON tickets
    FOR EACH ROW EXECUTE FUNCTION scanner_message_lock_order_on_move();

-- +goose StatementBegin
CREATE FUNCTION scanner_message_ticket_journal() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM scanner_copy_journal_note(NEW.session_id, NEW.id);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER scanner_message_ticket_updated AFTER UPDATE OF scanner_message ON tickets
    FOR EACH ROW WHEN (OLD.scanner_message IS DISTINCT FROM NEW.scanner_message)
    EXECUTE FUNCTION scanner_message_ticket_journal();
CREATE TRIGGER scanner_message_ticket_order_updated AFTER UPDATE OF order_id, session_id ON tickets
    FOR EACH ROW WHEN (OLD.order_id IS DISTINCT FROM NEW.order_id OR OLD.session_id IS DISTINCT FROM NEW.session_id)
    EXECUTE FUNCTION scanner_message_ticket_journal();

-- +goose StatementBegin
CREATE FUNCTION scanner_message_order_journal() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO scanner_copy_journal (session_id, ticket_id)
    SELECT t.session_id, t.id FROM tickets t WHERE t.order_id = NEW.id AND t.session_id IS NOT NULL
    ON CONFLICT (xid, session_id, ticket_id) DO NOTHING;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER scanner_message_order_updated AFTER UPDATE OF scanner_message ON orders
    FOR EACH ROW WHEN (OLD.scanner_message IS DISTINCT FROM NEW.scanner_message)
    EXECUTE FUNCTION scanner_message_order_journal();

-- +goose Down
SET LOCAL lock_timeout = '5s';
DROP TRIGGER scanner_message_order_updated ON orders;
DROP FUNCTION scanner_message_order_journal();
DROP TRIGGER scanner_message_lock_order_on_move ON tickets;
DROP FUNCTION scanner_message_lock_order_on_move();
DROP TRIGGER scanner_message_ticket_updated ON tickets;
DROP TRIGGER scanner_message_ticket_order_updated ON tickets;
DROP FUNCTION scanner_message_ticket_journal();
ALTER TABLE orders DROP COLUMN scanner_message;
ALTER TABLE tickets DROP COLUMN scanner_message;
