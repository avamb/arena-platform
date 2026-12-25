// public_page.go implements the hosted-sales-page resolve endpoint that backs
// https://tickets.arenasoldout.com/{org_slug}/{event_slug}, and the promoter
// landing page at https://tickets.arenasoldout.com/{org_slug}.
//
//	GET /v1/public/pages/{org_slug}/{event_slug}
//	GET /v1/public/pages/{org_slug}
//
// Both unauthenticated, IP-rate-limited (there is no feed token in the path
// — the endpoint's whole job is to resolve one). Resolution rule for the
// event page (see gen.GetHostedPageResolution / queries/public_page.sql for
// the exact SQL):
//
//	active org by slug (case-insensitive)
//	  -> non-deleted, status='published' event owned by that org, by slug
//	     (case-insensitive)
//	  -> an active publication of that event on a channel of the SAME org
//	     whose settings.hosted_page.enabled = true and which is itself
//	     not soft-deleted
//	  -> the newest active, non-revoked feed token of that channel
//
// Any missing link answers the SAME 404 `page.not_found` — the response
// deliberately never reveals which step of the chain failed, so the
// endpoint cannot be used to enumerate org/event slugs or channel
// configuration. The promoter page applies the same per-event eligibility
// rule to list every visible event of the org (see
// gen.ListHostedPromoterPageEvents); an org with zero visible events but an
// eligible channel still answers 200 with an empty list, while an org with
// no eligible channel at all (or an unknown slug) answers the same 404.
package hfeed

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/eventtext"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
)

// hostedPageOrgResponse is the org-branding slice of the hosted page response.
// Only public-safe columns are exposed — never KYB or contact fields. The
// seller's legal identity travels in the separate, per-channel switchable
// `seller` block (public_page_seller.go).
type hostedPageOrgResponse struct {
	Slug    string  `json:"slug"`
	Name    string  `json:"name"`
	LogoURL *string `json:"logo_url"`
	// TrackingEnabled is true when the organizer measures ads (Meta, Google):
	// the page then asks the visitor for cookie consent. See
	// public_page_tracking.go.
	TrackingEnabled bool `json:"tracking_enabled"`
}

// hostedPageEventResponse is the event slice of the hosted page response.
// Reused as-is (not duplicated) for each item of the promoter page's
// events[] list — Description/FirstSessionAt/LastSessionAt are always
// populated there too.
//
// FeedToken is populated ONLY on the promoter page's items, where each date
// carries its own ticket picker and a picker cannot be mounted without one.
// The single-event response keeps its token on the outer envelope, where it
// has always been, so the field is omitted there rather than duplicated —
// see hostedPromoterPageResponse.
type hostedPageEventResponse struct {
	ID          string  `json:"id"`
	Slug        string  `json:"slug"`
	Title       string  `json:"title"`
	Description *string `json:"description"`
	// DescriptionHTML and DescriptionText are the safe HTML and the plain text of
	// Description (spec 44, RT-03a): the page shows the first and puts the
	// second into <title> and <meta>. Description stays the raw stored value.
	DescriptionHTML  *string  `json:"description_html"`
	DescriptionText  *string  `json:"description_text"`
	ShortDescription *string  `json:"short_description"`
	ImageURL         *string  `json:"image_url"`
	PosterURL        *string  `json:"poster_url"`
	AgeRating        *string  `json:"age_rating"`
	VenueNames       []string `json:"venue_names"`
	// Venues are the places of the event with their own postal address and the
	// session starts held there; the sales page lists them instead of tying
	// every date to the first venue. Filled on the single-event page and on
	// the list pages; empty when the event has no visible session.
	Venues               []publicVenue `json:"venues"`
	FirstSessionAt       *string       `json:"first_session_at"`
	LastSessionAt        *string       `json:"last_session_at"`
	FirstSessionTimezone *string       `json:"first_session_timezone"`
	// SessionCount is the number of active, non-cancelled sessions. The
	// tickets page prints a clock time in the card header and the event
	// heading only when it is exactly 1: with several sessions on one day
	// the first session's time in the heading misled buyers (and the
	// organizer) into thinking the event had one start.
	SessionCount int64 `json:"session_count"`
	// FirstSessionDoorsAt is when the venue opens its doors for the first
	// session (sessions.doors_open_at, migration 0128; RFC 3339 UTC), null
	// when the organizer gave none. Like the clock time, the page prints it
	// only for an event with exactly one session.
	FirstSessionDoorsAt *string `json:"first_session_doors_at"`
	FeedToken           string  `json:"feed_token,omitempty"`
	// HasSeatMap is true when a date of the event is sold on a hall plan. The
	// tickets page picks its desktop layout from it before the widget loads.
	// Set on the single-event page only; omitted on the list pages and when
	// the lookup fails, which the page reads as "keep the seat map layout".
	HasSeatMap *bool `json:"has_seat_map,omitempty"`
}

// hostedPageResponse is the full JSON envelope for GET
// /v1/public/pages/{org_slug}/{event_slug}.
type hostedPageResponse struct {
	Org           hostedPageOrgResponse   `json:"org"`
	Event         hostedPageEventResponse `json:"event"`
	FeedToken     string                  `json:"feed_token"`
	DefaultLocale string                  `json:"default_locale"`
	// Seller / Promoter are present when the seller's profile is complete
	// and no platform superadmin hid the block (settings.hosted_page.seller_hidden).
	Seller   *hostedPageSellerResponse   `json:"seller,omitempty"`
	Promoter *hostedPagePromoterResponse `json:"promoter,omitempty"`
	// ContactForm is present when the page offers "Write to the organizer".
	ContactForm *hostedPageContactForm `json:"contact_form,omitempty"`
	// Materials is the event's gallery, videos, partner links, map point and
	// (once the event is over) photo report (task 1-2c). Always present;
	// every list is [] when empty.
	Materials publicMaterials `json:"materials"`
}

// hostedPromoterPageResponse is the full JSON envelope for GET
// /v1/public/pages/{org_slug}.
type hostedPromoterPageResponse struct {
	Org           hostedPageOrgResponse     `json:"org"`
	DefaultLocale string                    `json:"default_locale"`
	Events        []hostedPageEventResponse `json:"events"`
	// Seller / Promoter: see hostedPageResponse. Promoter is set only on a
	// promoter's own page.
	Seller   *hostedPageSellerResponse   `json:"seller,omitempty"`
	Promoter *hostedPagePromoterResponse `json:"promoter,omitempty"`
	// ContactForm is present when the page offers "Write to the organizer".
	ContactForm *hostedPageContactForm `json:"contact_form,omitempty"`
	// MyTickets is what the page's "my tickets" screen
	// ({tickets site}/{org_slug}/my-tickets) needs to request a link. Omitted
	// when the token lookup fails.
	MyTickets *hostedPageMyTickets `json:"my_tickets,omitempty"`
}

// hostedPageMyTickets carries the feed token the "my tickets" link request is
// sent with (the newest active token of the organization's hosted-page
// channel, present even with zero events) and the Turnstile site key of the
// form (the contact form's, omitted when empty).
type hostedPageMyTickets struct {
	FeedToken        string `json:"feed_token"`
	TurnstileSiteKey string `json:"turnstile_site_key,omitempty"`
}

// myTicketsBlock resolves the my_tickets block of a list page. A lookup
// failure is logged (a missing token is not) and answers nil: the block must
// not turn a resolved page into a 500.
func (h *Handler) myTicketsBlock(ctx context.Context, orgID uuid.UUID) *hostedPageMyTickets {
	token, err := h.publicFeedQueries.GetHostedPageMyTicketsFeedToken(ctx, orgID)
	if err != nil || token == "" {
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			h.logger.Warn("public_page: my tickets token lookup failed",
				slog.String("org_id", orgID.String()),
				slog.String("error", err.Error()),
			)
		}
		return nil
	}
	return &hostedPageMyTickets{FeedToken: token, TurnstileSiteKey: h.contactFormSiteKey}
}

// HandlePublicPage resolves the hosted-page context for an (org_slug,
// event_slug) pair.
//
// Responses:
//
//	200 — org/event/feed_token payload; Cache-Control: public, max-age=30, stale-while-revalidate=15
//	404 — page.not_found (org unknown, event unknown, not published-visible,
//	      no hosted_page-enabled channel, or no active feed token — all
//	      indistinguishable on purpose)
//	429 — rate limited (per-IP only; there is no feed token to key a
//	      site-wide bucket on yet)
//	503 — database not available
func (h *Handler) HandlePublicPage(w http.ResponseWriter, r *http.Request) {
	if h.publicFeedQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "The service is temporarily unavailable. Try again in a minute.", r,
		))
		return
	}

	// No feed token exists yet at this point in the flow — only the per-IP
	// bucket applies. enforceRateLimit always evaluates the token check too,
	// so a permanently-allowed stub keeps the "both buckets, never
	// short-circuited" invariant intact while contributing nothing.
	if !h.enforceRateLimit(w, r, "page.rate_limited", func(string) (bool, int) { return true, 0 }, "") {
		return
	}

	orgSlug := chi.URLParam(r, "org_slug")
	eventSlug := chi.URLParam(r, "event_slug")
	if orgSlug == "" || eventSlug == "" {
		httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
			"page.not_found", "We cannot find this page. Check the address.", r,
		))
		return
	}

	ctx := r.Context()
	resolved, err := h.publicFeedQueries.GetHostedPageResolution(ctx, orgSlug, eventSlug)
	byPromoter := false
	if errors.Is(err, pgx.ErrNoRows) {
		byPromoter = true
		// Not an organization's page: the first segment may be a
		// promoter's slug (migration 0117) — the same shape comes back,
		// with the promoter's slug and name in the org slot.
		resolved, err = h.publicFeedQueries.GetHostedPageResolutionByPromoter(ctx, orgSlug, eventSlug)
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"page.not_found", "We cannot find this page. Check the address.", r,
			))
			return
		}
		h.logger.Error("public_page: resolve failed",
			slog.String("org_slug", orgSlug),
			slog.String("event_slug", eventSlug),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"page.resolve_failed", "We could not load this page. Try again in a minute.", r,
		))
		return
	}

	resp := hostedPageResponse{
		Org: hostedPageOrgResponse{
			Slug:            resolved.OrgSlug,
			Name:            resolved.OrgName,
			TrackingEnabled: h.trackingEnabled(ctx, resolved.OrgID),
		},
		Event: hostedPageEventResponse{
			ID:               resolved.EventID.String(),
			Title:            resolved.EventName,
			Description:      resolved.EventDescription,
			ShortDescription: resolved.EventShortDescription,
			ImageURL:         resolved.EventImageURL,
			AgeRating:        resolved.EventAgeRating,
			VenueNames:       []string{},
			Venues:           []publicVenue{},
		},
		FeedToken:     resolved.FeedToken,
		DefaultLocale: resolved.OrgDefaultLocale,
	}
	resp.Event.setDescriptionViews(resolved.EventDescriptionFormat)
	if resolved.EventSlug != nil {
		resp.Event.Slug = *resolved.EventSlug
	}
	if resolved.OrgLogoMediaID != nil {
		url := h.mediaFileURL(ctx, *resolved.OrgLogoMediaID)
		resp.Org.LogoURL = &url
	}
	if resolved.EventPosterMediaID != nil {
		url := h.mediaFileURL(ctx, *resolved.EventPosterMediaID)
		resp.Event.PosterURL = &url
	}
	if resolved.FirstSessionAt != nil {
		s := resolved.FirstSessionAt.UTC().Format(time.RFC3339)
		resp.Event.FirstSessionAt = &s
	}
	if resolved.LastSessionAt != nil {
		s := resolved.LastSessionAt.UTC().Format(time.RFC3339)
		resp.Event.LastSessionAt = &s
	}
	resp.Event.FirstSessionTimezone = resolved.FirstSessionTimezone
	resp.Event.SessionCount = resolved.SessionCount
	resp.Event.FirstSessionDoorsAt = rfc3339UTC(resolved.FirstSessionDoorsAt)
	// A promoter's page, or an event of a promoter on the organization's
	// page: the form's messages go to the organization's owner only.
	toOwner := byPromoter || h.eventToOwner(ctx, resolved.OrgID, eventSlug)
	resp.Seller, resp.Promoter, resp.ContactForm = h.sellerBlocks(ctx, resolved.OrgID, resolved.FeedToken, &resolved.EventID, toOwner)
	resp.Materials = h.loadPublicMaterials(ctx, resolved.EventID, time.Now().UTC())
	resp.Event.HasSeatMap = h.eventHasSeatMap(ctx, resolved.EventID)

	// Venue name(s) are cheap (one aggregate query keyed by event id) and
	// presentational — a lookup failure must not turn a resolved page into a
	// 500 (mirrors hydrateFeedVenueNames in public_feed.go).
	if vs := h.loadPublicVenues(ctx, []uuid.UUID{resolved.EventID})[resolved.EventID]; len(vs) > 0 {
		resp.Event.Venues = vs
	}
	if h.publicFeedQueries != nil {
		names, err := h.publicFeedQueries.ListEventVenueNames(ctx, []uuid.UUID{resolved.EventID})
		if err != nil {
			h.logger.Warn("public_page: venue-name hydration failed",
				slog.String("event_id", resolved.EventID.String()),
				slog.String("error", err.Error()),
			)
		} else if vn, ok := names[resolved.EventID]; ok {
			resp.Event.VenueNames = vn
		}
	}

	w.Header().Set("Cache-Control", "public, max-age=30, stale-while-revalidate=15")
	httputil.WriteJSON(w, http.StatusOK, resp)
}

// HandlePublicPromoterPage resolves the promoter landing page for an
// org_slug: org branding plus every currently-visible event of that org,
// upcoming first. Backs a short link like tickets.arenasoldout.com/{org_slug}
// that fans out to several individual event pages (e.g. several one-off
// master-class dates under one organizer).
//
// Responses:
//
//	200 — org/default_locale/events[] payload; Cache-Control: public, max-age=30, stale-while-revalidate=15
//	404 — page.not_found (org unknown, or the org has no channel with
//	      settings.hosted_page.enabled = true and an active feed token —
//	      indistinguishable on purpose, same as HandlePublicPage)
//	429 — rate limited (per-IP only)
//	503 — database not available
func (h *Handler) HandlePublicPromoterPage(w http.ResponseWriter, r *http.Request) {
	if h.publicFeedQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "The service is temporarily unavailable. Try again in a minute.", r,
		))
		return
	}

	// Mirrors HandlePublicPage: no feed token exists at this point, so only
	// the per-IP bucket applies; the permanently-allowed stub keeps the
	// "both buckets, never short-circuited" invariant intact.
	if !h.enforceRateLimit(w, r, "page.rate_limited", func(string) (bool, int) { return true, 0 }, "") {
		return
	}

	orgSlug := chi.URLParam(r, "org_slug")
	if orgSlug == "" {
		httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
			"page.not_found", "We cannot find this page. Check the address.", r,
		))
		return
	}

	ctx := r.Context()
	org, err := h.publicFeedQueries.GetHostedPromoterPageOrg(ctx, orgSlug)
	// promoterID is set when the slug names a promoter rather than an
	// organization (migration 0117): the page then shows the promoter's
	// name and only the events linked to it, under the organization's
	// logo, locale and channel.
	var promoterID *uuid.UUID
	if errors.Is(err, pgx.ErrNoRows) {
		var p gen.HostedPromoterPagePromoterRow
		p, err = h.publicFeedQueries.GetHostedPromoterPageByPromoter(ctx, orgSlug)
		if err == nil {
			id := p.PromoterID
			promoterID = &id
			org = gen.HostedPromoterPageOrgRow{
				OrgID: p.OrgID, OrgSlug: p.Slug, OrgName: p.Name,
				OrgLogoMediaID: p.OrgLogoMediaID, OrgDefaultLocale: p.OrgDefaultLocale,
				HasHostedChannel: p.HasHostedChannel,
			}
		}
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"page.not_found", "We cannot find this page. Check the address.", r,
			))
			return
		}
		h.logger.Error("public_page: promoter org resolve failed",
			slog.String("org_slug", orgSlug),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"page.resolve_failed", "We could not load this page. Try again in a minute.", r,
		))
		return
	}
	// An org with no hosted-page-eligible channel at all must 404 exactly
	// like an unknown org — never reveal that the slug exists.
	if !org.HasHostedChannel {
		httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
			"page.not_found", "We cannot find this page. Check the address.", r,
		))
		return
	}

	resp := hostedPromoterPageResponse{
		Org: hostedPageOrgResponse{
			Slug:            org.OrgSlug,
			Name:            org.OrgName,
			TrackingEnabled: h.trackingEnabled(ctx, org.OrgID),
		},
		DefaultLocale: org.OrgDefaultLocale,
		Events:        []hostedPageEventResponse{},
	}
	if org.OrgLogoMediaID != nil {
		url := h.mediaFileURL(ctx, *org.OrgLogoMediaID)
		resp.Org.LogoURL = &url
	}
	resp.Seller, _, resp.ContactForm = h.sellerBlocks(ctx, org.OrgID, "", nil, promoterID != nil)
	if resp.Seller != nil && promoterID != nil {
		resp.Promoter = &hostedPagePromoterResponse{Name: org.OrgName}
	}
	resp.MyTickets = h.myTicketsBlock(ctx, org.OrgID)

	var events []gen.HostedPromoterPageEventRow
	if promoterID != nil {
		events, err = h.publicFeedQueries.ListHostedPromoterPageEventsByPromoter(ctx, org.OrgID, *promoterID)
	} else {
		events, err = h.publicFeedQueries.ListHostedPromoterPageEvents(ctx, org.OrgID)
	}
	if err != nil {
		h.logger.Error("public_page: promoter events list failed",
			slog.String("org_slug", orgSlug),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"page.resolve_failed", "We could not load this page. Try again in a minute.", r,
		))
		return
	}

	resp.Events = h.hostedPageEventItems(ctx, orgSlug, events)

	w.Header().Set("Cache-Control", "public, max-age=30, stale-while-revalidate=15")
	httputil.WriteJSON(w, http.StatusOK, resp)
}

// hostedPageEventItems builds the event cards of a list page (the promoter
// page and the tour page share them). Venue names and venue details are each
// hydrated in one batch call, same reused queries and same "never fail the
// page over presentational data" convention as HandlePublicPage.
func (h *Handler) hostedPageEventItems(ctx context.Context, orgSlug string, events []gen.HostedPromoterPageEventRow) []hostedPageEventResponse {
	items := make([]hostedPageEventResponse, 0, len(events))
	eventIDs := make([]uuid.UUID, len(events))
	for i, e := range events {
		eventIDs[i] = e.EventID
	}
	var venueNames map[uuid.UUID][]string
	if len(eventIDs) > 0 {
		var err error
		venueNames, err = h.publicFeedQueries.ListEventVenueNames(ctx, eventIDs)
		if err != nil {
			h.logger.Warn("public_page: promoter venue-name hydration failed",
				slog.String("org_slug", orgSlug),
				slog.String("error", err.Error()),
			)
			venueNames = nil
		}
	}

	venues := h.loadPublicVenues(ctx, eventIDs)

	for _, e := range events {
		item := hostedPageEventResponse{
			ID:                   e.EventID.String(),
			Title:                e.EventName,
			ShortDescription:     e.EventShortDescription,
			AgeRating:            e.EventAgeRating,
			ImageURL:             e.EventImageURL,
			VenueNames:           []string{},
			Venues:               []publicVenue{},
			FirstSessionTimezone: e.FirstSessionTimezone,
			FeedToken:            e.FeedToken,
		}
		if e.EventSlug != nil {
			item.Slug = *e.EventSlug
		}
		if e.EventPosterMediaID != nil {
			url := h.mediaFileURL(ctx, *e.EventPosterMediaID)
			item.PosterURL = &url
		}
		if e.FirstSessionAt != nil {
			s := e.FirstSessionAt.UTC().Format(time.RFC3339)
			item.FirstSessionAt = &s
		}
		if e.LastSessionAt != nil {
			s := e.LastSessionAt.UTC().Format(time.RFC3339)
			item.LastSessionAt = &s
		}
		item.SessionCount = e.SessionCount
		item.FirstSessionDoorsAt = rfc3339UTC(e.FirstSessionDoorsAt)
		if vn, ok := venueNames[e.EventID]; ok {
			item.VenueNames = vn
		}
		if vs := venues[e.EventID]; len(vs) > 0 {
			item.Venues = vs
		}
		items = append(items, item)
	}
	return items
}

// eventHasSeatMap reports whether the widget can show a seat map for any date
// of the event: the feed's schema_url rule (not cancelled, sold by arena, not
// general admission). The organizer's manual "soon" / "sold out" state is not
// read on purpose, so the page does not change its layout with it. nil when
// the sessions cannot be read.
func (h *Handler) eventHasSeatMap(ctx context.Context, eventID uuid.UUID) *bool {
	sessions, err := h.publicFeedQueries.ListSessionsByEvent(ctx, eventID)
	if err != nil {
		h.logger.Warn("public_page: seat map lookup failed",
			slog.String("event_id", eventID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	has := false
	for _, s := range sessions {
		if s.Status != "draft" && s.AdmissionMode != "" && s.AdmissionMode != "general_admission" &&
			hcheckout.SessionStatusRefusal(s.Status, uuid.Nil, time.Time{}) == nil &&
			hcheckout.SessionSellable(s.SalesMode) {
			has = true
			break
		}
	}
	return &has
}

// rfc3339UTC formats an optional instant for the hosted-page JSON.
func rfc3339UTC(t *time.Time) *string {
	if t == nil {
		return nil
	}
	v := t.UTC().Format(time.RFC3339)
	return &v
}

// setDescriptionViews fills DescriptionHTML/Text of a page event from its raw
// description and the event's format flag (spec 44, RT-03a).
func (e *hostedPageEventResponse) setDescriptionViews(format string) {
	if e.Description == nil || format == "" {
		return
	}
	v := eventtext.ViewDescription(*e.Description, format)
	e.DescriptionHTML, e.DescriptionText = &v.HTML, &v.Text
}
