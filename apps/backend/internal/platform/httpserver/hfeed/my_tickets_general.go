package hfeed

// my_tickets_general.go - the general "my tickets" entry of the tickets site
// ({PUBLIC_TICKETS_BASE_URL}/my-tickets), without a feed token:
//
//	POST /v1/public/my-tickets/link    {email, locale, turnstile_token} -> 202 always
//	GET  /v1/public/my-tickets/config                                  -> 200 {turnstile_site_key}
//
// The link request is ALWAYS behind Turnstile (action my_tickets, solved on
// the tickets site's host) and the in-memory per-IP limit. It does the same
// work for every valid address: one queued job (mytickets.EnqueueGeneral);
// the worker then mails every organization's letter. The answer is the same
// 202 whether the address has orders, has none or was swallowed by the limits.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hsite"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mytickets"
)

// MyTicketsGeneralCaptcha checks the Turnstile token of a general link
// request: action my_tickets, solved on the tickets site's host, required in
// production.
type MyTicketsGeneralCaptcha func(ctx context.Context, captchaToken, ip string) hsite.CaptchaOutcome

// WithMyTicketsGeneral wires the Turnstile gate of the general entry. Returns
// the receiver for chaining.
func (h *Handler) WithMyTicketsGeneral(captcha MyTicketsGeneralCaptcha) *Handler {
	h.myTicketsGeneralCaptcha = captcha
	return h
}

// MyTicketsGeneralLinkRequest is the body of the general link request.
type MyTicketsGeneralLinkRequest struct {
	Email          string `json:"email"`
	Locale         string `json:"locale"`
	TurnstileToken string `json:"turnstile_token"`
}

// HandleMyTicketsGeneralLink serves POST /v1/public/my-tickets/link.
func (h *Handler) HandleMyTicketsGeneralLink(w http.ResponseWriter, r *http.Request) {
	myTicketsHeaders(w)
	if h.myTickets == nil {
		h.myTicketsUnavailable(w, r)
		return
	}
	// Per client address only: there is no feed token to key a bucket on.
	if !h.enforceRateLimit(w, r, "my_tickets.rate_limited", func(string) (bool, int) { return true, 0 }, "") {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8*1024))
	var req MyTicketsGeneralLinkRequest
	if err != nil || json.Unmarshal(body, &req) != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"my_tickets.invalid_json", "The request body is not valid JSON. Fix it and send it again.", r,
		))
		return
	}
	outcome := hsite.CaptchaNotConfigured
	if h.myTicketsGeneralCaptcha != nil {
		outcome = h.myTicketsGeneralCaptcha(r.Context(), req.TurnstileToken, h.clientIP(r))
	}
	if !hsite.WriteCaptchaOutcome(w, r, "my_tickets", outcome) {
		return
	}
	err = h.myTickets.EnqueueGeneral(r.Context(), mytickets.GeneralLinkInput{
		Email: req.Email, Locale: req.Locale, IPHash: h.myTicketsIPHash(r),
	})
	switch {
	case err == nil:
		httputil.WriteJSON(w, http.StatusAccepted, map[string]string{"status": "check_email"})
	case errors.Is(err, mytickets.ErrInvalidEmail):
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"my_tickets.invalid_email", "Check the e-mail address and send it again.", r,
		))
	default:
		h.logger.Error("my_tickets: general link request failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"my_tickets.failed", "We could not process the request. Try again in a minute.", r,
		))
	}
}

// myTicketsConfigResponse is the answer of GET /v1/public/my-tickets/config.
type myTicketsConfigResponse struct {
	TurnstileSiteKey string `json:"turnstile_site_key,omitempty"`
}

// HandleMyTicketsConfig serves GET /v1/public/my-tickets/config: the
// Turnstile site key of the general entry (the contact form's key), omitted
// when the deployment has none.
func (h *Handler) HandleMyTicketsConfig(w http.ResponseWriter, r *http.Request) {
	if !h.enforceRateLimit(w, r, "my_tickets.rate_limited", func(string) (bool, int) { return true, 0 }, "") {
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=300")
	httputil.WriteJSON(w, http.StatusOK, myTicketsConfigResponse{TurnstileSiteKey: h.contactFormSiteKey})
}
