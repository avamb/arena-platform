-- Ticket goods handover records (spec 71 §4.4).

-- name: LockHandoverTicket :one
SELECT t.id
FROM tickets t
JOIN ticket_tiers tt ON tt.id = t.tier_id AND tt.session_id = t.session_id
JOIN sessions s ON s.id = t.session_id
JOIN events e ON e.id = s.event_id
WHERE e.org_id = $1 AND e.id = $2 AND s.id = $3 AND t.id = $4
  AND s.deleted_at IS NULL AND e.deleted_at IS NULL
  AND t.status = 'active' AND NOT tt.admits
FOR UPDATE OF t;

-- name: MarkGoodsHandedOver :execrows
INSERT INTO goods_handovers (ticket_id, org_id, handed_by, via)
VALUES ($1, $2, $3, $4)
ON CONFLICT (ticket_id) DO NOTHING;

-- name: UnmarkGoodsHandover :execrows
DELETE FROM goods_handovers WHERE ticket_id = $1 AND org_id = $2;

-- name: GetGoodsHandover :one
SELECT ticket_id, org_id, handed_at, handed_by, via
FROM goods_handovers
WHERE ticket_id = $1;

-- name: ListGoodsHandoversBySession :many
SELECT gh.ticket_id, gh.org_id, gh.handed_at, gh.handed_by, gh.via
FROM goods_handovers gh
JOIN tickets t ON t.id = gh.ticket_id
WHERE t.session_id = $1
ORDER BY gh.handed_at, gh.ticket_id;
