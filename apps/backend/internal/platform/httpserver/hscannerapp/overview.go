package hscannerapp

// overview.go — the door controllers of the next dates and the letter with a
// pairing link (spec 75 section 4). Both routes need scanner_pass.manage and
// the membership of {org_id}, like the pass routes.

import (
	"errors"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/users"
)

// OverviewBody is the 200 body of GET .../scanner-overview.
type OverviewBody struct {
	Sessions []OverviewSessionBody `json:"sessions"`
	Standing []ControllerBody      `json:"standing"`
}

// OverviewSessionBody is one date of the overview.
type OverviewSessionBody struct {
	SessionID       uuid.UUID        `json:"session_id"`
	EventID         uuid.UUID        `json:"event_id"`
	EventName       string           `json:"event_name"`
	StartAt         time.Time        `json:"start_at"`
	Timezone        *string          `json:"timezone"`
	VenueName       *string          `json:"venue_name"`
	DoorsOpenAt     *time.Time       `json:"doors_open_at"`
	TicketsTotal    int64            `json:"tickets_total"`
	PhonesConnected int64            `json:"phones_connected"`
	Controllers     []ControllerBody `json:"controllers"`
}

// ControllerBody is an open pass in the overview.
type ControllerBody struct {
	PassID          uuid.UUID  `json:"pass_id"`
	Name            string     `json:"name"`
	Kind            string     `json:"kind"`
	State           string     `json:"state"`
	ValidUntil      *time.Time `json:"valid_until"`
	AllTiers        bool       `json:"all_tiers"`
	PhonesConnected int64      `json:"phones_connected"`
	MaxDevices      int        `json:"max_devices"`
	LastSeenAt      *time.Time `json:"last_seen_at"`
	CreatedAt       time.Time  `json:"created_at"`
}

func buildControllers(in []scannerapp.Controller) []ControllerBody {
	out := make([]ControllerBody, 0, len(in))
	for _, c := range in {
		out = append(out, ControllerBody{
			PassID: c.PassID, Name: c.Name, Kind: c.Kind, State: c.State, ValidUntil: utcPtr(c.ValidUntil),
			AllTiers: c.AllTiers, PhonesConnected: c.PhonesConnected, MaxDevices: c.MaxDevices,
			LastSeenAt: utcPtr(c.LastSeenAt), CreatedAt: c.CreatedAt.UTC(),
		})
	}
	return out
}

// HandleScannerOverview serves GET /v1/organizations/{org_id}/scanner-overview
// (?event_id= keeps the dates of that event): the next dates with their
// controllers and the standing controllers once. 200 OverviewBody.
func (h *Handler) HandleScannerOverview(w http.ResponseWriter, r *http.Request) {
	orgID, _, ok := h.passCaller(w, r)
	if !ok {
		return
	}
	eventID, ok := queryEvent(w, r)
	if !ok {
		return
	}
	o, err := scannerapp.ReadOverview(r.Context(), h.Pool, orgID, eventID, h.now())
	if err != nil {
		h.passFailed(w, r, "read the controllers", err)
		return
	}
	out := OverviewBody{Sessions: make([]OverviewSessionBody, 0, len(o.Sessions)), Standing: buildControllers(o.Standing)}
	for _, s := range o.Sessions {
		out.Sessions = append(out.Sessions, OverviewSessionBody{
			SessionID: s.SessionID, EventID: s.EventID, EventName: s.EventName, StartAt: s.StartAt.UTC(),
			Timezone: s.Timezone, VenueName: s.VenueName, DoorsOpenAt: utcPtr(s.DoorsOpenAt),
			TicketsTotal: s.TicketsTotal, PhonesConnected: s.PhonesConnected, Controllers: buildControllers(s.Controllers),
		})
	}
	httputil.WriteJSON(w, http.StatusOK, out)
}

// queryEvent reads the optional ?event_id=; a value that is not a UUID is
// 400 scanner_pass.invalid_filter.
func queryEvent(w http.ResponseWriter, r *http.Request) (*uuid.UUID, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get("event_id"))
	if raw == "" {
		return nil, true
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"scanner_pass.invalid_filter", "event_id must be a UUID", r, map[string]any{"field": "event_id"}))
		return nil, false
	}
	return &id, true
}

// SendPassEmailRequest is the body of POST .../passes/{pass_id}/send-email.
type SendPassEmailRequest struct {
	Email string `json:"email"`
	// Code is the live pairing code of this pass.
	Code string `json:"code"`
	// Locale is the language of the letter (en, ru, uk, es); absent: the
	// language of the organization.
	Locale string `json:"locale"`
}

// HandleSendPassEmail serves POST
// /v1/organizations/{org_id}/scanner/passes/{pass_id}/send-email: the letter
// with the pairing link is queued.
//
//	202 {status: "queued"}
//	400 scanner_pass.invalid_body
//	404 scanner_pass.not_found
//	422 scanner_pass.invalid_email / invalid_code
//	429 scanner_pass.email_limit + Retry-After
func (h *Handler) HandleSendPassEmail(w http.ResponseWriter, r *http.Request) {
	orgID, userID, ok := h.passCaller(w, r)
	if !ok {
		return
	}
	id, ok := passID(w, r)
	if !ok {
		return
	}
	var req SendPassEmailRequest
	if !readJSON(r, &req) {
		writeErr(w, r, http.StatusBadRequest, "scanner_pass.invalid_body",
			"the request body is not a JSON object with email, code and locale")
		return
	}
	email, err := users.NormalizeEmail(req.Email)
	if err == nil {
		var a *mail.Address
		if a, err = mail.ParseAddress(email); err == nil && a.Address != email {
			err = errors.New("not a plain address")
		}
	}
	if err != nil {
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelopeWithDetails(
			"scanner_pass.invalid_email", "email address is invalid", r, map[string]any{"field": "email"}))
		return
	}
	err = scannerapp.SendPassEmail(r.Context(), h.Pool, scannerapp.SendPassEmailParams{
		OrgID: orgID, PassID: id, Email: email, Code: req.Code, Locale: req.Locale,
	}, h.now())
	var limit *scannerapp.EmailLimitError
	switch {
	case err == nil:
	case errors.As(err, &limit):
		secs := int(limit.RetryAfter / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		httputil.WriteJSON(w, http.StatusTooManyRequests, httputil.ErrorEnvelopeWithDetails(
			"scanner_pass.email_limit", "too many letters in the last hour, please wait and try again", r,
			map[string]any{"retry_after_seconds": secs}))
		return
	case errors.Is(err, scannerapp.ErrInvalidPassCode):
		writeErr(w, r, http.StatusUnprocessableEntity, "scanner_pass.invalid_code",
			"the code is not the current code of this pass; get a new link")
		return
	default:
		if !writePassErr(w, r, err) {
			h.passFailed(w, r, "send the letter", err)
		}
		return
	}
	h.writeAudit(r, "user", userID.String(), "v1.scanner_pass.send_email", "scanner_pass", id.String(),
		map[string]any{"org_id": orgID.String()})
	httputil.WriteJSON(w, http.StatusAccepted, map[string]any{"status": "queued"})
}
