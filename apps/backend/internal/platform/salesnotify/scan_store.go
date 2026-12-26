package salesnotify

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// VIPEntry implements ScanStore.
func (s *PGStore) VIPEntry(ctx context.Context, ticketID string) (VIPEntry, error) {
	id, err := uuid.Parse(ticketID)
	if err != nil {
		return VIPEntry{}, ErrNotFound
	}
	var v VIPEntry
	err = s.pool.QueryRow(ctx, `
		SELECT ev.org_id::text, org.name, ev.name, COALESCE(v.name, ''), s.start_at, COALESCE(v.timezone, ''),
		       t.system_ticket_id, COALESCE(tt.name, ''), t.vip,
		       CASE WHEN ev.scanner_privacy THEN '' ELSE COALESCE(NULLIF(btrim(t.holder_name), ''), NULLIF(btrim(o.buyer_name), ''), NULLIF(btrim(c.display_name), ''), '') END
		  FROM tickets t
		  JOIN sessions s ON s.id = t.session_id
		  JOIN events ev ON ev.id = s.event_id
		  JOIN organizations org ON org.id = ev.org_id
		  LEFT JOIN venues v ON v.id = s.venue_id
		  LEFT JOIN ticket_tiers tt ON tt.id = t.tier_id
		  LEFT JOIN orders o ON o.id = t.order_id
		  LEFT JOIN customers c ON c.id = o.customer_id
		 WHERE t.id = $1`, id).Scan(&v.OrgID, &v.OrgName, &v.EventName, &v.VenueName, &v.StartAt, &v.TimeZone,
		&v.TicketNumber, &v.Category, &v.VIP, &v.HolderName)
	if errors.Is(err, pgx.ErrNoRows) {
		return VIPEntry{}, ErrNotFound
	}
	return v, err
}

// ScanConflict implements ScanStore. The first entry is the earlier of the
// app's own first entry and an entry recorded outside the app (the legacy
// used_at, with the gate of the old scanner when it has one).
func (s *PGStore) ScanConflict(ctx context.Context, recordID string) (ScanConflict, error) {
	id, err := uuid.Parse(recordID)
	if err != nil {
		return ScanConflict{}, ErrNotFound
	}
	var (
		c                           ScanConflict
		appAt, storedAt, seAt       *time.Time
		appGate, appCtl, legacyGate *string
		seCtl                       *string
	)
	err = s.pool.QueryRow(ctx, `
		SELECT ev.org_id::text, org.name, ev.name, COALESCE(v.name, ''), s.start_at, COALESCE(v.timezone, ''),
		       t.system_ticket_id, x.effective_at, x.gate, x.controller_name,
		       f.effective_at, f.gate, f.controller_name,
		       st.legacy_used_at, le.scanned_at, le.gate, le.scanner_label
		  FROM scanner_scans x
		  JOIN tickets t ON t.id = x.ticket_id
		  JOIN sessions s ON s.id = t.session_id
		  JOIN events ev ON ev.id = s.event_id
		  JOIN organizations org ON org.id = ev.org_id
		  LEFT JOIN venues v ON v.id = s.venue_id
		  LEFT JOIN scanner_ticket_states st ON st.ticket_id = t.id
		  LEFT JOIN scanner_scans f ON f.id = st.first_entry_scan
		  LEFT JOIN LATERAL (
		       SELECT se.scanned_at, COALESCE(NULLIF(btrim(se.gate), ''), se.scanner_label) AS gate, se.scanner_label
		         FROM scan_events se
		        WHERE se.ticket_id = t.id AND se.result = 'admitted' AND se.org_id = ev.org_id
		        ORDER BY se.scanned_at, se.id LIMIT 1) le ON true
		 WHERE x.id = $1 AND x.conflict`, id).Scan(&c.OrgID, &c.OrgName, &c.EventName, &c.VenueName, &c.StartAt, &c.TimeZone,
		&c.TicketNumber, &c.Second.At, &c.Second.Gate, &c.Second.Controller,
		&appAt, &appGate, &appCtl, &storedAt, &seAt, &legacyGate, &seCtl)
	if errors.Is(err, pgx.ErrNoRows) {
		return ScanConflict{}, ErrNotFound
	}
	if err != nil {
		return ScanConflict{}, err
	}
	// The entry outside the app is the earlier of the stored legacy time and
	// the first admitted scan event, as the scan decision takes it.
	var legacyAt *time.Time
	fromEvent := seAt != nil && (storedAt == nil || !storedAt.Before(*seAt))
	switch {
	case fromEvent:
		legacyAt = seAt
	case storedAt != nil:
		legacyAt = storedAt
	}
	switch {
	case legacyAt != nil && (appAt == nil || !appAt.Before(*legacyAt)):
		c.First = ScanEntryInfo{At: *legacyAt}
		if fromEvent {
			if legacyGate != nil {
				c.First.Gate = *legacyGate
			}
			if seCtl != nil {
				c.First.Controller = *seCtl
			}
		}
	case appAt != nil:
		c.First = ScanEntryInfo{At: *appAt}
		if appGate != nil {
			c.First.Gate = *appGate
		}
		if appCtl != nil {
			c.First.Controller = *appCtl
		}
	}
	return c, nil
}
