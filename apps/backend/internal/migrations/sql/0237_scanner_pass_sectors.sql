-- +goose Up
SET LOCAL lock_timeout = '5s';
-- Fail immediately instead of waiting while holding one table against a sale
-- that has taken the two relations in the opposite order.
LOCK TABLE scanner_pass_sessions IN ACCESS EXCLUSIVE MODE NOWAIT;
LOCK TABLE seating_plan_versions IN SHARE ROW EXCLUSIVE MODE NOWAIT;
LOCK TABLE tickets, session_seats IN SHARE ROW EXCLUSIVE MODE NOWAIT;
ALTER TABLE scanner_pass_sessions
    ADD COLUMN sector_plan_version_id uuid REFERENCES seating_plan_versions(id),
    ADD COLUMN sector_keys text[],
    ADD CONSTRAINT scanner_pass_sector_scope_check CHECK (
        (sector_plan_version_id IS NULL AND sector_keys IS NULL) OR
        (sector_plan_version_id IS NOT NULL AND sector_keys IS NOT NULL AND cardinality(sector_keys) > 0 AND all_tiers));

CREATE TABLE scanner_pass_sector_seats (
    pass_id uuid NOT NULL,
    session_id uuid NOT NULL,
    seat_key text NOT NULL,
    PRIMARY KEY (pass_id, session_id, seat_key),
    FOREIGN KEY (pass_id, session_id) REFERENCES scanner_pass_sessions(pass_id, session_id) ON DELETE CASCADE
);

-- Preserve the identity verified at issuance even when a released GA unit is
-- later removed by quota shrink. Never infer GA from a textual key prefix.
CREATE TABLE scanner_ticket_seat_provenance (
    ticket_id uuid PRIMARY KEY REFERENCES tickets(id) ON DELETE CASCADE,
    session_id uuid NOT NULL,
    seat_key text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('seat', 'ga_unit'))
);

-- +goose StatementBegin
CREATE FUNCTION scanner_ticket_seat_provenance_refresh() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        DELETE FROM scanner_ticket_seat_provenance WHERE ticket_id=NEW.id;
    END IF;
    IF NEW.seat_key IS NOT NULL THEN
        INSERT INTO scanner_ticket_seat_provenance(ticket_id, session_id, seat_key, kind)
        SELECT NEW.id, NEW.session_id, NEW.seat_key, ss.kind FROM session_seats ss
        WHERE ss.session_id=NEW.session_id AND ss.seat_key=NEW.seat_key AND ss.kind IN ('seat','ga_unit');
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER scanner_ticket_seat_provenance_insert AFTER INSERT ON tickets
    FOR EACH ROW EXECUTE FUNCTION scanner_ticket_seat_provenance_refresh();
CREATE TRIGGER scanner_ticket_seat_provenance_update AFTER UPDATE OF seat_key, session_id ON tickets
    FOR EACH ROW WHEN (OLD.seat_key IS DISTINCT FROM NEW.seat_key OR OLD.session_id IS DISTINCT FROM NEW.session_id)
    EXECUTE FUNCTION scanner_ticket_seat_provenance_refresh();
INSERT INTO scanner_ticket_seat_provenance (ticket_id, session_id, seat_key, kind)
SELECT t.id, t.session_id, t.seat_key, ss.kind FROM tickets t
JOIN session_seats ss ON ss.session_id=t.session_id AND ss.seat_key=t.seat_key
WHERE t.seat_key IS NOT NULL AND ss.kind IN ('seat', 'ga_unit');

CREATE TRIGGER scanner_copy_journal_ticket_seat_key
    AFTER UPDATE OF seat_key ON tickets
    FOR EACH ROW WHEN (OLD.seat_key IS DISTINCT FROM NEW.seat_key)
    EXECUTE FUNCTION scanner_copy_journal_tickets();

-- Inventory identity changes can change whether a previously downloaded
-- ticket is in scope. Status-only changes do not affect this decision.
-- GA deletion preserves the already verified per-ticket provenance and does
-- not change eligibility; avoiding its fanout also keeps quota shrink cheap.
-- +goose StatementBegin
CREATE FUNCTION scanner_sector_inventory_journal() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE sid uuid; skey text; k text; ticket uuid;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        sid := OLD.session_id; skey := OLD.seat_key; k := OLD.kind;
        IF k <> 'ga_unit' OR TG_OP = 'UPDATE' THEN
            IF EXISTS (SELECT 1 FROM scanner_pass_sessions WHERE session_id=sid AND sector_plan_version_id IS NOT NULL) THEN
                FOR ticket IN SELECT id FROM tickets WHERE session_id=sid AND seat_key=skey LOOP
                    PERFORM scanner_copy_journal_note(sid, ticket);
                END LOOP;
            END IF;
        END IF;
    END IF;
    IF TG_OP <> 'DELETE' AND (TG_OP = 'UPDATE' OR NEW.kind <> 'ga_unit') THEN
        sid := NEW.session_id; skey := NEW.seat_key;
        IF EXISTS (SELECT 1 FROM scanner_pass_sessions WHERE session_id=sid AND sector_plan_version_id IS NOT NULL) THEN
            FOR ticket IN SELECT id FROM tickets WHERE session_id=sid AND seat_key=skey LOOP
                PERFORM scanner_copy_journal_note(sid, ticket);
            END LOOP;
        END IF;
    END IF;
    RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER scanner_sector_inventory_insert_delete AFTER INSERT OR DELETE ON session_seats
    FOR EACH ROW EXECUTE FUNCTION scanner_sector_inventory_journal();
CREATE TRIGGER scanner_sector_inventory_update AFTER UPDATE OF session_id, seat_key, kind ON session_seats
    FOR EACH ROW WHEN (OLD.session_id IS DISTINCT FROM NEW.session_id OR OLD.seat_key IS DISTINCT FROM NEW.seat_key OR OLD.kind IS DISTINCT FROM NEW.kind)
    EXECUTE FUNCTION scanner_sector_inventory_journal();

-- Sector seats are materialized from the immutable, bound geometry when
-- the pass is written. Unknown seat keys fail closed; GA is recognized from
-- the session's inventory rather than from a convention in its key.
-- +goose StatementBegin
CREATE FUNCTION scanner_pass_ticket_allowed(p_pass uuid, p_session uuid, p_tier uuid, p_seat text, p_ticket uuid)
RETURNS boolean LANGUAGE sql STABLE AS $$
SELECT CASE WHEN p_pass IS NULL THEN true ELSE COALESCE((
    SELECT CASE WHEN ps.sector_plan_version_id IS NULL THEN
        ps.all_tiers OR p_tier IS NULL OR EXISTS (
            SELECT 1 FROM scanner_pass_tiers pt WHERE pt.pass_id = p_pass
              AND pt.session_id = p_session AND pt.tier_id = p_tier)
    ELSE p_seat IS NULL OR EXISTS (
        SELECT 1 FROM scanner_ticket_seat_provenance prov
        LEFT JOIN session_seats ss ON ss.session_id = p_session AND ss.seat_key = p_seat
        WHERE prov.ticket_id = p_ticket AND prov.session_id = p_session AND prov.seat_key = p_seat
          AND ((prov.kind = 'ga_unit' AND (ss.kind IS NULL OR ss.kind = 'ga_unit')) OR (prov.kind = 'seat' AND ss.kind = 'seat'
               AND s.seating_plan_version_id = ps.sector_plan_version_id
               AND EXISTS (SELECT 1 FROM scanner_pass_sector_seats x
                           WHERE x.pass_id = p_pass AND x.session_id = p_session AND x.seat_key = p_seat))))
    END
    FROM scanner_pass_sessions ps JOIN sessions s ON s.id = ps.session_id
    WHERE ps.pass_id = p_pass AND ps.session_id = p_session), false) END
$$;
-- +goose StatementEnd

-- +goose Down
SET LOCAL lock_timeout = '5s';
LOCK TABLE scanner_passes, scanner_devices, scanner_pass_sessions, seating_plan_versions, tickets, session_seats IN ACCESS EXCLUSIVE MODE NOWAIT;
UPDATE scanner_passes SET revoked_at = COALESCE(revoked_at, now())
WHERE id IN (SELECT pass_id FROM scanner_pass_sessions WHERE sector_plan_version_id IS NOT NULL);
UPDATE scanner_devices SET revoked_at = COALESCE(revoked_at, now()),
    revoke_reason = COALESCE(revoke_reason, 'sector_scope_rollback')
WHERE pass_id IN (SELECT pass_id FROM scanner_pass_sessions WHERE sector_plan_version_id IS NOT NULL);
DELETE FROM scanner_pass_sessions WHERE sector_plan_version_id IS NOT NULL;
DROP FUNCTION scanner_pass_ticket_allowed(uuid, uuid, uuid, text, uuid);
DROP TRIGGER scanner_sector_inventory_update ON session_seats;
DROP TRIGGER scanner_sector_inventory_insert_delete ON session_seats;
DROP FUNCTION scanner_sector_inventory_journal();
DROP TRIGGER scanner_copy_journal_ticket_seat_key ON tickets;
DROP TRIGGER scanner_ticket_seat_provenance_update ON tickets;
DROP TRIGGER scanner_ticket_seat_provenance_insert ON tickets;
DROP FUNCTION scanner_ticket_seat_provenance_refresh();
DROP TABLE scanner_ticket_seat_provenance;
DROP TABLE scanner_pass_sector_seats;
ALTER TABLE scanner_pass_sessions DROP CONSTRAINT scanner_pass_sector_scope_check, DROP COLUMN sector_keys, DROP COLUMN sector_plan_version_id;
