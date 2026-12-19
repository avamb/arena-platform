//go:build integration

package httpserver

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/xlsxexport"
)

func TestExportSessionSalesUpstream(t *testing.T) {
	f := newEC07Fixture(t)
	ctx := context.Background()
	db := f.q.DB()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatalf("seed sales export: %v", err)
		}
	}

	sessionID, firstTier, secondTier := uuid.New(), uuid.New(), uuid.New()
	t.Cleanup(func() {
		for _, query := range []string{
			"DELETE FROM tickets WHERE session_id = $1",
			"DELETE FROM orders WHERE session_id = $1",
			"DELETE FROM session_seats WHERE session_id = $1",
			"DELETE FROM checkout_sessions WHERE reservation_id IN (SELECT id FROM reservations WHERE session_id = $1)",
			"DELETE FROM reservations WHERE session_id = $1",
			"DELETE FROM ticket_tiers WHERE session_id = $1",
			"DELETE FROM sessions WHERE id = $1",
		} {
			if _, err := db.Exec(ctx, query, sessionID); err != nil {
				t.Errorf("clean sales export fixture: %v", err)
			}
		}
	})
	exec(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, currency, currency_source, status)
		SELECT $1, event_id, venue_id, start_at + interval '1 day', end_at + interval '1 day', 82, currency, currency_source, status
		FROM sessions WHERE id = $2`, sessionID, f.sessID)
	exec(`INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, price_amount, currency, capacity, sort_order)
		VALUES ($1, $3, 'Category A', 'fixed', 2500, 'EUR', 50, 1),
		       ($2, $3, 'Category B', 'fixed', 2500, 'EUR', 32, 2)`, firstTier, secondTier, sessionID)
	exec(`INSERT INTO session_seats (session_id, seat_key, sector_name, row_name, seat_number, tier_id, status)
		SELECT $1, 'fixture-' || n, 'A', '1', n::text,
		       CASE WHEN n <= 50 THEN $2::uuid ELSE $3::uuid END,
		       CASE WHEN n BETWEEN 5 AND 11 OR n BETWEEN 51 AND 55 THEN 'sold' ELSE 'available' END
		FROM generate_series(1, 82) n`, sessionID, firstTier, secondTier)
	var channelID uuid.UUID
	if err := db.QueryRow(ctx, "SELECT id FROM sales_channels WHERE org_id = $1", f.orgID).Scan(&channelID); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 4; n++ {
		reservationID, checkoutID, orderID := uuid.New(), uuid.New(), uuid.New()
		key := fmt.Sprintf("fixture-%d", n)
		exec(`INSERT INTO reservations (id, org_id, channel_id, session_id, quantity, state, expires_at, converted_at)
			VALUES ($1, $2, $3, $4, 1, 'converted', now() + interval '1 hour', now())`,
			reservationID, f.orgID, channelID, sessionID)
		exec(`UPDATE session_seats SET reservation_id = $1, status = 'sold' WHERE session_id = $2 AND seat_key = $3`,
			reservationID, sessionID, key)
		exec(`INSERT INTO checkout_sessions (id, org_id, channel_id, reservation_id, state)
			VALUES ($1, $2, $3, $4, 'completed')`, checkoutID, f.orgID, channelID, reservationID)
		exec(`INSERT INTO orders (id, org_id, channel_id, event_id, session_id, checkout_session_id, reservation_id,
			source, status, currency, subtotal, discount, charge, total)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'public_feed', 'paid', 'EUR', 2500, 0, 0, 2500)`,
			orderID, f.orgID, channelID, f.eventID, sessionID, checkoutID, reservationID)
		exec(`INSERT INTO tickets (checkout_session_id, session_id, tier_id, order_id, ordinal)
			VALUES ($1, $2, $3, $4, 1)`, checkoutID, sessionID, firstTier, orderID)
	}

	manager := f.member(t, "organizer")
	admin, err := f.q.InsertUser(ctx, "export-admin-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		exec("DELETE FROM user_roles WHERE user_id = $1", admin.ID)
		exec("DELETE FROM users WHERE id = $1", admin.ID)
	})
	exec(`INSERT INTO user_roles (user_id, role_id, org_id)
		SELECT $1, id, NULL FROM roles WHERE name = 'platform_superadmin' AND org_id IS NULL`, admin.ID)
	adminToken, _, err := auth.IssueJWT(f.secret, admin.ID, nil, nil, "arena-api", "arena-api", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	path := func(id uuid.UUID, format string) string {
		return "/v1/organizations/" + f.orgID.String() + "/sessions/" + id.String() + "/sales." + format + "?locale=ru"
	}
	for _, caller := range []struct {
		name, token string
		headers     map[string]string
	}{
		{name: "organizer", token: manager},
		{name: "superadmin", token: adminToken, headers: map[string]string{"X-Admin-Reason": "Verify session sales export"}},
	} {
		t.Run(caller.name, func(t *testing.T) {
			readCSV := func(id uuid.UUID) []string {
				t.Helper()
				status, _, body := f.get(t, path(id, "csv"), caller.token, caller.headers)
				if status != http.StatusOK {
					t.Fatalf("sales CSV: %d %s", status, body)
				}
				return ec07Lines(t, body)
			}
			records := readCSV(sessionID)
			if len(records) != 6 || !strings.HasPrefix(records[5], `"Продано в старой системе";12;`) {
				t.Fatalf("expected 4 sales and a note for 12 places, got %v", records)
			}
			orders := map[string]bool{}
			for _, row := range records[1:5] {
				order, _, ok := strings.Cut(row, ";")
				if !ok || order == `""` || orders[order] {
					t.Fatalf("expected a different order per row, got %v", records)
				}
				orders[order] = true
			}
			if records := readCSV(f.sessID); len(records) != 3 {
				t.Fatalf("expected two rows and no note, got %v", records)
			}

			readXLSX := func(id uuid.UUID) map[string]string {
				t.Helper()
				status, headers, body := f.get(t, path(id, "xlsx"), caller.token, caller.headers)
				if status != http.StatusOK || headers.Get("Content-Type") != xlsxexport.ContentType {
					t.Fatalf("sales XLSX: %d %s", status, headers.Get("Content-Type"))
				}
				return salesWorkbookParts(t, body)
			}
			book := readXLSX(sessionID)
			if !strings.Contains(book["xl/workbook.xml"], `name="Старая система"`) ||
				strings.Count(book["xl/worksheets/sheet1.xml"], "<row ") != 5 {
				t.Fatal("expected 4 sales and a legacy system sheet")
			}
			sheet := book["xl/worksheets/sheet2.xml"]
			for _, cell := range []string{">Category A</t>", `<c r="B2"><v>7</v></c>`, ">Category B</t>", `<c r="B3"><v>5</v></c>`} {
				if !strings.Contains(sheet, cell) {
					t.Errorf("legacy system sheet missing %s: %s", cell, sheet)
				}
			}
			if book := readXLSX(f.sessID); book["xl/worksheets/sheet2.xml"] != "" {
				t.Fatal("unexpected legacy system sheet")
			}
		})
	}
}

func salesWorkbookParts(t *testing.T, data []byte) map[string]string {
	t.Helper()
	book, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	parts := make(map[string]string, len(book.File))
	for _, file := range book.File {
		part, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(part)
		_ = part.Close()
		if err != nil {
			t.Fatal(err)
		}
		parts[file.Name] = string(body)
	}
	return parts
}
