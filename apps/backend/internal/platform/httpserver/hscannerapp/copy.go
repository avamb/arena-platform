package hscannerapp

// copy.go — the offline copy of a date and its changes (spec 69 appendix D,
// MA-15). Both routes sit behind the device-token middleware, scan.perform
// and RequireActiveDevice: a device of a closed pass is 403 here. The store
// is scannerapp.CopyPage and scannerapp.Changes; this file only parses the
// query, maps the answers to the wire and compresses them.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

// acquireCopyBarrier holds one connection-level shared lock across the full
// response, including its existing repeatable-read transaction. Never return a
// connection to the pool if unlocking is ambiguous.
func acquireCopyBarrier(ctx context.Context, db scannerapp.TxDB, d scannerapp.Device, session uuid.UUID, now time.Time) (*pgxpool.Conn, func(), error) {
	org := d.OrgID
	pool, ok := db.(*pgxpool.Pool)
	if !ok {
		return nil, nil, errors.New("copy barrier requires an independent pool connection")
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, nil, err
	}
	if err = scannerapp.CheckCopyAccess(ctx, conn, d, session, now); err != nil {
		conn.Release()
		return nil, nil, err
	}
	locked := false
	release := func() {
		if !locked {
			conn.Release()
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		var unlocked bool
		if err := conn.QueryRow(cleanup, `SELECT pg_advisory_unlock_shared(hashtextextended($1::text,782938))`, org.String()).Scan(&unlocked); err != nil || !unlocked {
			raw := conn.Hijack()
			closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer closeCancel()
			if err := raw.Close(closeCtx); err != nil {
				_ = raw.PgConn().Conn().Close()
			}
			return
		}
		conn.Release()
	}
	if err = conn.QueryRow(ctx, `SELECT pg_try_advisory_lock_shared(hashtextextended($1::text,782938))`, org.String()).Scan(&locked); err != nil {
		// A failed query can have acquired the session lock despite a lost
		// response. Close rather than returning that connection to the pool.
		raw := conn.Hijack()
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if err := raw.Close(cleanup); err != nil {
			_ = raw.PgConn().Conn().Close()
		}
		return nil, nil, errors.New("copy freeze barrier unavailable")
	}
	if !locked {
		conn.Release()
		return nil, nil, errors.New("copy freeze barrier busy")
	}
	frozen, err := scannerapp.CopyFreezeState(ctx, conn, d, session, now)
	if err != nil {
		release()
		return nil, nil, err
	}
	if frozen {
		release()
		return nil, nil, errors.New("copy issuance frozen or unknown")
	}
	return conn, release, nil
}

// CopySessionBody is the date as the copy describes it.
type CopySessionBody struct {
	StartAt     time.Time  `json:"start_at"`
	EndAt       time.Time  `json:"end_at"`
	DoorsOpenAt *time.Time `json:"doors_open_at"`
	Status      string     `json:"status"`
	ExitEnabled bool       `json:"exit_enabled"`
}

// CopyCategoryBody is a category of the date in the copy.
type CopyCategoryBody struct {
	TierID uuid.UUID `json:"tier_id"`
	Name   string    `json:"name"`
}

// CopyCodeBody is one code of a ticket.
type CopyCodeBody struct {
	Code    string `json:"code"`
	Source  string `json:"source"`
	Revoked bool   `json:"revoked"`
}

// CopyTicketBody is the record of a ticket in the copy (appendix D.4).
// holder_name is present only when the names are included.
type CopyTicketBody struct {
	TicketID    uuid.UUID       `json:"ticket_id"`
	Number      string          `json:"number"`
	OrderNumber *string         `json:"order_number"`
	TierID      *uuid.UUID      `json:"tier_id"`
	Seat        *string         `json:"seat"`
	VIP         bool            `json:"vip"`
	Message     *string         `json:"message"`
	State       string          `json:"state"`
	EnteredAt   *time.Time      `json:"entered_at"`
	Inside      bool            `json:"inside"`
	FirstEntry  *ScanFirstEntry `json:"first_entry"`
	HolderName  *string         `json:"holder_name,omitempty"`
	Codes       []CopyCodeBody  `json:"codes"`
}

// CopyPageBody is the 200 body of GET .../copy.
type CopyPageBody struct {
	ServerTime    time.Time          `json:"server_time"`
	SessionID     uuid.UUID          `json:"session_id"`
	Cursor        string             `json:"cursor"`
	NextPageToken *string            `json:"next_page_token"`
	ValidUntil    time.Time          `json:"valid_until"`
	NamesEraseAt  time.Time          `json:"names_erase_at"`
	NamesIncluded bool               `json:"names_included"`
	Session       CopySessionBody    `json:"session"`
	Categories    []CopyCategoryBody `json:"categories"`
	Samples       []string           `json:"samples"`
	Tickets       []CopyTicketBody   `json:"tickets"`
}

// CopyChangesBody is the 200 body of GET .../changes.
type CopyChangesBody struct {
	ServerTime       time.Time          `json:"server_time"`
	SessionID        uuid.UUID          `json:"session_id"`
	Cursor           string             `json:"cursor"`
	HasMore          bool               `json:"has_more"`
	ValidUntil       time.Time          `json:"valid_until"`
	NamesEraseAt     time.Time          `json:"names_erase_at"`
	NamesIncluded    bool               `json:"names_included"`
	Session          CopySessionBody    `json:"session"`
	Categories       []CopyCategoryBody `json:"categories"`
	Tickets          []CopyTicketBody   `json:"tickets"`
	RemovedTicketIDs []uuid.UUID        `json:"removed_ticket_ids"`
	Samples          []string           `json:"samples"`
}

func buildCopySession(s scannerapp.CopySession) CopySessionBody {
	return CopySessionBody{
		StartAt: s.StartAt.UTC(), EndAt: s.EndAt.UTC(), DoorsOpenAt: utcPtr(s.DoorsOpenAt),
		Status: s.Status, ExitEnabled: s.ExitEnabled,
	}
}

func buildCopyCategories(in []scannerapp.CopyCategory) []CopyCategoryBody {
	out := make([]CopyCategoryBody, 0, len(in))
	for _, c := range in {
		out = append(out, CopyCategoryBody{TierID: c.TierID, Name: c.Name})
	}
	return out
}

func buildCopyTickets(in []scannerapp.CopyTicket) []CopyTicketBody {
	out := make([]CopyTicketBody, 0, len(in))
	for _, t := range in {
		b := CopyTicketBody{
			TicketID: t.TicketID, Number: t.Number, OrderNumber: t.OrderNumber, TierID: t.TierID,
			Seat: t.Seat, VIP: t.VIP, Message: t.Message, State: t.State, EnteredAt: utcPtr(t.EnteredAt),
			Inside: t.Inside, HolderName: t.HolderName, Codes: make([]CopyCodeBody, 0, len(t.Codes)),
		}
		if f := t.FirstEntry; f != nil {
			b.FirstEntry = &ScanFirstEntry{At: f.At.UTC(), Gate: f.Gate, ControllerName: f.ControllerName}
		}
		for _, c := range t.Codes {
			b.Codes = append(b.Codes, CopyCodeBody{Code: c.Code, Source: c.Source, Revoked: c.Revoked})
		}
		out = append(out, b)
	}
	return out
}

// queryLimit reads ?limit=; anything that is not a number is 0, which the
// store takes as the default (a limit out of range is clamped there).
func queryLimit(r *http.Request) int {
	n, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit")))
	if err != nil {
		return 0
	}
	return n
}

// acceptsGzip reports whether Accept-Encoding lists gzip (not with q=0).
func acceptsGzip(r *http.Request) bool {
	for _, h := range r.Header.Values("Accept-Encoding") {
		for _, part := range strings.Split(h, ",") {
			fields := strings.Split(strings.TrimSpace(part), ";")
			if !strings.EqualFold(strings.TrimSpace(fields[0]), "gzip") {
				continue
			}
			refused := false
			for _, p := range fields[1:] {
				p = strings.ReplaceAll(strings.TrimSpace(p), " ", "")
				if v, ok := strings.CutPrefix(strings.ToLower(p), "q="); ok {
					if f, err := strconv.ParseFloat(v, 64); err == nil && f <= 0 {
						refused = true
					}
				}
			}
			if !refused {
				return true
			}
		}
	}
	return false
}

// writeCompressedJSON answers 200 with the body, gzipped when the phone asks.
func writeCompressedJSON(w http.ResponseWriter, r *http.Request, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Accept-Encoding")
	if !acceptsGzip(r) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return nil
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
	return nil
}

func (h *Handler) copyFailed(w http.ResponseWriter, r *http.Request, err error) {
	h.Logger.Error("hscannerapp: copy failed", "error", err.Error())
	writeErr(w, r, http.StatusInternalServerError, "scanner_app.copy_failed", "failed to read the copy")
}

// copyRefusal answers the refusals the store names; false when err is
// something else.
func (h *Handler) copyRefusal(w http.ResponseWriter, r *http.Request, err error) bool {
	var tm *scannerapp.TooManyDownloadsError
	switch {
	case errors.Is(err, scannerapp.ErrSessionNotFound):
		writeSessionNotFound(w, r)
	case errors.Is(err, scannerapp.ErrInvalidCursor):
		writeErr(w, r, http.StatusBadRequest, "scanner_app.invalid_cursor", "the cursor or the page token cannot be read; download the copy again")
	case errors.Is(err, scannerapp.ErrCopyStale):
		writeErr(w, r, http.StatusGone, "scanner_app.copy_stale", "the copy is stale; download it again")
	case errors.As(err, &tm):
		secs := int((tm.RetryAfter + time.Second - 1) / time.Second)
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		httputil.WriteJSON(w, http.StatusTooManyRequests, httputil.ErrorEnvelopeWithDetails(
			"scanner_app.too_many_downloads", "too many copy downloads of this date, please wait and try again", r,
			map[string]any{"retry_after_seconds": secs}))
	default:
		return false
	}
	return true
}

// copyArgs reads the device and the date of a copy route.
func (h *Handler) copyArgs(w http.ResponseWriter, r *http.Request) (scannerapp.Device, uuid.UUID, bool) {
	if h.Pool == nil {
		writeNoDB(w, r)
		return scannerapp.Device{}, uuid.Nil, false
	}
	d, ok := scannerapp.DeviceFromContext(r.Context())
	if !ok {
		writeUnauthorized(w, r)
		return scannerapp.Device{}, uuid.Nil, false
	}
	id, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "session_id")))
	if err != nil {
		writeSessionNotFound(w, r)
		return scannerapp.Device{}, uuid.Nil, false
	}
	return d, id, true
}

// HandleCopy serves GET /v1/scanner-app/sessions/{session_id}/copy.
//
//	200 CopyPageBody (gzip when asked)
//	400 scanner_app.invalid_cursor (page_token)
//	404 scanner_app.session_not_found
//	410 scanner_app.copy_stale
//	429 scanner_app.too_many_downloads + Retry-After
//	500 scanner_app.copy_failed
func (h *Handler) HandleCopy(w http.ResponseWriter, r *http.Request) {
	d, sessionID, ok := h.copyArgs(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	copyDB, release, err := acquireCopyBarrier(ctx, h.Pool, d, sessionID, h.now())
	if err != nil {
		if !h.copyRefusal(w, r, err) {
			writeErr(w, r, http.StatusServiceUnavailable, "scanner_app.copy_unavailable", "copy temporarily unavailable")
		}
		return
	}
	defer release()
	sinks := scannerapp.ScanSinks{
		Outbox: h.Outbox, Audit: h.Audit,
		RequestID: logging.RequestID(ctx), TraceID: logging.TraceID(ctx),
		IP: httputil.TrustedClientIP(r, h.TrustedProxies), Logger: h.Logger,
	}
	page, err := scannerapp.CopyPage(ctx, copyDB, h.CursorKey, d, sessionID, strings.TrimSpace(r.URL.Query().Get("page_token")),
		queryLimit(r), h.now(), sinks)
	if err != nil {
		if !h.copyRefusal(w, r, err) {
			h.copyFailed(w, r, err)
		}
		return
	}
	samples := page.Samples
	if samples == nil {
		samples = []string{}
	}
	body := CopyPageBody{
		ServerTime: page.ServerTime.UTC(), SessionID: page.SessionID, Cursor: page.Cursor,
		NextPageToken: page.NextPageToken, ValidUntil: page.ValidUntil.UTC(), NamesEraseAt: page.NamesEraseAt.UTC(),
		NamesIncluded: page.NamesIncluded, Session: buildCopySession(page.Session),
		Categories: buildCopyCategories(page.Categories), Samples: samples, Tickets: buildCopyTickets(page.Tickets),
	}
	if err := writeCompressedJSON(w, r, body); err != nil {
		h.copyFailed(w, r, err)
	}
}

// HandleChanges serves GET /v1/scanner-app/sessions/{session_id}/changes.
//
//	200 CopyChangesBody (gzip when asked)
//	400 scanner_app.invalid_cursor (after missing or unreadable)
//	404 scanner_app.session_not_found
//	410 scanner_app.copy_stale
//	500 scanner_app.copy_failed
func (h *Handler) HandleChanges(w http.ResponseWriter, r *http.Request) {
	d, sessionID, ok := h.copyArgs(w, r)
	if !ok {
		return
	}
	after := strings.TrimSpace(r.URL.Query().Get("after"))
	if after == "" {
		writeErr(w, r, http.StatusBadRequest, "scanner_app.invalid_cursor", "after is required; download the copy again")
		return
	}
	copyDB, release, err := acquireCopyBarrier(r.Context(), h.Pool, d, sessionID, h.now())
	if err != nil {
		if !h.copyRefusal(w, r, err) {
			writeErr(w, r, http.StatusServiceUnavailable, "scanner_app.copy_unavailable", "copy temporarily unavailable")
		}
		return
	}
	defer release()
	cs, err := scannerapp.Changes(r.Context(), copyDB, h.CursorKey, d, sessionID, after, queryLimit(r), h.now(), h.Logger)
	if err != nil {
		if !h.copyRefusal(w, r, err) {
			h.copyFailed(w, r, err)
		}
		return
	}
	removed := cs.RemovedTicketIDs
	if removed == nil {
		removed = []uuid.UUID{}
	}
	body := CopyChangesBody{
		ServerTime: cs.ServerTime.UTC(), SessionID: cs.SessionID, Cursor: cs.Cursor, HasMore: cs.HasMore,
		ValidUntil: cs.ValidUntil.UTC(), NamesEraseAt: cs.NamesEraseAt.UTC(), NamesIncluded: cs.NamesIncluded,
		Session: buildCopySession(cs.Session), Categories: buildCopyCategories(cs.Categories),
		Tickets: buildCopyTickets(cs.Tickets), RemovedTicketIDs: removed, Samples: cs.Samples,
	}
	if err := writeCompressedJSON(w, r, body); err != nil {
		h.copyFailed(w, r, err)
	}
}
