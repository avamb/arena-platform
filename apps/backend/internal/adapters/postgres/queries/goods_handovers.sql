-- Ticket goods handover records (spec 71 §4.4).

-- name: MarkGoodsHandedOver :exec
INSERT INTO goods_handovers (ticket_id, org_id, handed_by, via)
VALUES ($1, $2, $3, $4)
ON CONFLICT (ticket_id) DO NOTHING;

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
