package hscannerapp

// scans.go — POST /v1/scanner-app/scans (spec 69 appendix C, MA-14). The
// whole batch is parsed and validated before anything is written; the store
// then writes every record in its own transaction.

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

// maxScanBodyBytes is the body limit of the scan route: 100 records with
// 512-character codes and 20 sessions each fit.
const maxScanBodyBytes = 512 * 1024

// ScanRecord is one record of the request.
type ScanRecord struct {
	ScanID       *string      `json:"scan_id"`
	Kind         string       `json:"kind"`
	SessionIDs   []string     `json:"session_ids"`
	Code         string       `json:"code"`
	TicketID     *string      `json:"ticket_id"`
	TargetScanID *string      `json:"target_scan_id"`
	Decision     string       `json:"decision"`
	ScannedAt    string       `json:"scanned_at"`
	ClockSynced  *bool        `json:"clock_synced"`
	Offline      *ScanOffline `json:"offline"`
}

// ScanOffline is the decision a phone took without the server.
type ScanOffline struct {
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
}

// ScanBatchRequest is the body of POST /v1/scanner-app/scans.
type ScanBatchRequest struct {
	Scans []ScanRecord `json:"scans"`
}

// ScanFirstEntry is the first pass of a ticket.
type ScanFirstEntry struct {
	At             time.Time `json:"at"`
	Gate           string    `json:"gate"`
	ControllerName string    `json:"controller_name"`
}

// ScanOrderPosition is "ticket index of total" of the order.
type ScanOrderPosition struct {
	Index int64 `json:"index"`
	Total int64 `json:"total"`
}

// ScanTicketCard is the ticket as the controller sees it.
type ScanTicketCard struct {
	TicketID        uuid.UUID          `json:"ticket_id"`
	Number          string             `json:"number"`
	OrderNumber     *string            `json:"order_number"`
	SessionID       uuid.UUID          `json:"session_id"`
	Category        *string            `json:"category"`
	Seat            *string            `json:"seat"`
	VIP             bool               `json:"vip"`
	Message         *string            `json:"message"`
	OrderPosition   *ScanOrderPosition `json:"order_position"`
	OrderNotEntered *int64             `json:"order_not_entered"`
	// HolderName is present for an organizer device and for a pass with
	// show_guest_names only.
	HolderName *string `json:"holder_name,omitempty"`
}

// ScanCounters are the counters of the ticket's date after the record.
type ScanCounters struct {
	SessionID    uuid.UUID `json:"session_id"`
	TicketsTotal int64     `json:"tickets_total"`
	Entered      int64     `json:"entered"`
}

// ScanResultBody is the answer to one record.
type ScanResultBody struct {
	ScanID           uuid.UUID       `json:"scan_id"`
	Kind             string          `json:"kind"`
	Verdict          string          `json:"verdict"`
	Reason           *string         `json:"reason"`
	Marked           bool            `json:"marked"`
	Replayed         bool            `json:"replayed"`
	Conflict         bool            `json:"conflict"`
	DecisionMismatch bool            `json:"decision_mismatch,omitempty"`
	TimeSuspect      bool            `json:"time_suspect"`
	Ticket           *ScanTicketCard `json:"ticket"`
	FirstEntry       *ScanFirstEntry `json:"first_entry"`
	AllowedGates     []string        `json:"allowed_gates"`
	OpensAt          *time.Time      `json:"opens_at"`
	Counters         *ScanCounters   `json:"counters"`
}

// ScanBatchResponse is the 200 body of POST /v1/scanner-app/scans.
type ScanBatchResponse struct {
	ServerTime time.Time        `json:"server_time"`
	Results    []ScanResultBody `json:"results"`
}

func writeInvalidBatch(w http.ResponseWriter, r *http.Request, what string) {
	writeErr(w, r, http.StatusBadRequest, "scanner_app.invalid_batch",
		"the batch is not valid ("+what+"); nothing was saved")
}

func parseUUIDPtr(s *string) (*uuid.UUID, bool) {
	if s == nil || strings.TrimSpace(*s) == "" {
		return nil, true
	}
	id, err := uuid.Parse(strings.TrimSpace(*s))
	if err != nil {
		return nil, false
	}
	return &id, true
}

// toScanInput maps one wire record to the store's input; false when a field
// has the wrong shape.
func toScanInput(rec ScanRecord) (scannerapp.ScanInput, bool) {
	var in scannerapp.ScanInput
	if rec.ScanID == nil {
		return in, false
	}
	id, err := uuid.Parse(strings.TrimSpace(*rec.ScanID))
	if err != nil {
		return in, false
	}
	in.ScanID, in.Kind, in.Code, in.Decision = id, rec.Kind, rec.Code, rec.Decision
	in.SessionIDs = make([]uuid.UUID, 0, len(rec.SessionIDs))
	for _, s := range rec.SessionIDs {
		sid, err := uuid.Parse(strings.TrimSpace(s))
		if err != nil {
			return in, false
		}
		in.SessionIDs = append(in.SessionIDs, sid)
	}
	var ok bool
	if in.TicketID, ok = parseUUIDPtr(rec.TicketID); !ok {
		return in, false
	}
	if in.TargetScanID, ok = parseUUIDPtr(rec.TargetScanID); !ok {
		return in, false
	}
	at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(rec.ScannedAt))
	if err != nil {
		return in, false
	}
	in.ScannedAt = at.UTC()
	// An absent clock_synced is "not synced": the time is then suspect.
	in.ClockSynced = rec.ClockSynced != nil && *rec.ClockSynced
	if rec.Offline != nil {
		in.Offline = &scannerapp.OfflineDecision{Verdict: rec.Offline.Verdict, Reason: rec.Offline.Reason}
	}
	return in, true
}

func buildScanResult(res scannerapp.ScanResult) ScanResultBody {
	out := ScanResultBody{
		ScanID: res.ScanID, Kind: res.Kind, Verdict: res.Verdict, Marked: res.Marked,
		Replayed: res.Replayed, Conflict: res.Conflict, DecisionMismatch: res.DecisionMismatch, TimeSuspect: res.TimeSuspect,
		OpensAt: utcPtr(res.OpensAt),
	}
	if res.Reason != "" {
		reason := res.Reason
		out.Reason = &reason
	}
	if t := res.Ticket; t != nil {
		card := &ScanTicketCard{
			TicketID: t.TicketID, Number: t.Number, OrderNumber: t.OrderNumber, SessionID: t.SessionID,
			Category: t.Category, Seat: t.Seat, VIP: t.VIP, Message: t.Message,
			OrderNotEntered: t.OrderNotEntered, HolderName: t.HolderName,
		}
		if t.OrderPosition != nil {
			card.OrderPosition = &ScanOrderPosition{Index: t.OrderPosition.Index, Total: t.OrderPosition.Total}
		}
		out.Ticket = card
	}
	if f := res.FirstEntry; f != nil {
		out.FirstEntry = &ScanFirstEntry{At: f.At.UTC(), Gate: f.Gate, ControllerName: f.ControllerName}
	}
	if res.Reason == scannerapp.ScanReasonWrongGate {
		out.AllowedGates = res.AllowedGates
		if out.AllowedGates == nil {
			out.AllowedGates = []string{}
		}
	}
	if c := res.Counters; c != nil {
		out.Counters = &ScanCounters{SessionID: c.SessionID, TicketsTotal: c.TicketsTotal, Entered: c.Entered}
	}
	return out
}

// HandleScans serves POST /v1/scanner-app/scans.
//
//	200 ScanBatchResponse (one result per record, request order; a record
//	    whose only fault is its code, blank, too long or with control
//	    characters, is saved and answered not_found)
//	400 scanner_app.invalid_batch (a fault of the structure: no scan_id, an
//	    unknown kind, a bad scanned_at, the count of session_ids and the like;
//	    nothing saved)
//	500 scanner_app.scan_failed (the records before the failing one are saved
//	    and are answered as repeats when the phone sends the batch again)
func (h *Handler) HandleScans(w http.ResponseWriter, r *http.Request) {
	h.handleScans(w, r, false)
}

// HandleOfflineExitV1 deliberately stays unavailable until the mode-change
// protocol and copy coverage proofs are fully implemented. Client capability
// checks alone cannot stop a caller from invoking the endpoint directly.
// A 404 makes a compatible client retain the queued facts without falling
// back to the legacy scan route.
func (h *Handler) HandleOfflineExitV1(w http.ResponseWriter, r *http.Request) {
	http.NotFound(w, r)
}

func (h *Handler) handleScans(w http.ResponseWriter, r *http.Request, exitOnly bool) {
	if h.Pool == nil {
		writeNoDB(w, r)
		return
	}
	d, ok := scannerapp.DeviceFromContext(r.Context())
	if !ok {
		writeUnauthorized(w, r)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxScanBodyBytes+1))
	if err != nil || len(raw) > maxScanBodyBytes {
		writeInvalidBatch(w, r, "unreadable or too large")
		return
	}
	var req ScanBatchRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&req); err != nil || dec.More() {
		writeInvalidBatch(w, r, "not a JSON object with scans")
		return
	}
	if len(req.Scans) == 0 || len(req.Scans) > scannerapp.MaxBatchScans {
		writeInvalidBatch(w, r, "scans must hold 1 to 100 records")
		return
	}
	inputs := make([]scannerapp.ScanInput, 0, len(req.Scans))
	for _, rec := range req.Scans {
		in, ok := toScanInput(rec)
		if !ok {
			writeInvalidBatch(w, r, "a record has a field of the wrong shape")
			return
		}
		if exitOnly && (in.Kind != scannerapp.ScanExit || in.Offline == nil || len(in.SessionIDs) != 1) {
			writeInvalidBatch(w, r, "only offline exit records are accepted")
			return
		}
		in.StrictExitReplay = exitOnly
		if err := scannerapp.ValidateScan(in, d.Kind); err != nil {
			if errors.Is(err, scannerapp.ErrInvalidScan) {
				writeInvalidBatch(w, r, strings.TrimPrefix(err.Error(), scannerapp.ErrInvalidScan.Error()+": "))
				return
			}
			h.Logger.Error("hscannerapp: validate scan failed", "error", err.Error())
			writeErr(w, r, http.StatusInternalServerError, "scanner_app.scan_failed", "failed to record the scans")
			return
		}
		inputs = append(inputs, in)
	}
	ctx := r.Context()
	sinks := scannerapp.ScanSinks{
		Outbox: h.Outbox, Audit: h.Audit,
		RequestID: logging.RequestID(ctx), TraceID: logging.TraceID(ctx),
		IP: httputil.TrustedClientIP(r, h.TrustedProxies), Logger: h.Logger,
	}
	results, err := scannerapp.RecordScans(ctx, h.Pool, d, inputs, sinks, h.now)
	if err != nil {
		if errors.Is(err, scannerapp.ErrScanIdentityMismatch) {
			writeErr(w, r, http.StatusConflict, "scanner_app.scan_identity_mismatch", "scan identity does not match the stored record")
			return
		}
		h.Logger.Error("hscannerapp: record scans failed", "device_id", d.ID.String(), "error", err.Error())
		writeErr(w, r, http.StatusInternalServerError, "scanner_app.scan_failed", "failed to record the scans")
		return
	}
	out := ScanBatchResponse{ServerTime: h.now().UTC(), Results: make([]ScanResultBody, 0, len(results))}
	for _, res := range results {
		out.Results = append(out.Results, buildScanResult(res))
	}
	httputil.WriteJSON(w, http.StatusOK, out)
}
