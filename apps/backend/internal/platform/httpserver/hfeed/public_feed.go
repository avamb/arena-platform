// public_feed.go implements the unauthenticated public feed event API (feature #152).
//
// These endpoints allow external consumers (widgets, embeds) to browse events
// published to a specific agent feed token without requiring a JWT session.
// The feed token in the path serves as the credential (ADR-013: federated feeds).
//
// Endpoints (all unauthenticated):
//
//	GET /v1/public/feeds/{feed_token}/events              — list published events
//	GET /v1/public/feeds/{feed_token}/events/{event_id}   — event detail with tiers
//
// Rate limiting:
//
//	Per-feed-token: PUBLIC_FEED_TOKEN_RATE_LIMIT requests/minute (site-wide —
//	                a feed token is shared by every buyer of that site's
//	                widget, default 20000)
//	Per-IP:         PUBLIC_API_IP_RATE_LIMIT requests/minute (default 600),
//	                keyed by the spoof-resistant TrustedClientIP
//
// The concrete in-memory limiter (publicFeedRateLimiter) lives in the parent
// package's feed_shims.go; the handlers here consume it through the narrow
// RateLimiter interface declared in handler.go, via Handler.enforceRateLimit.
//
// Cache-Control:
//
//	List:   public, max-age=60, stale-while-revalidate=30
//	Detail: public, max-age=30, stale-while-revalidate=15
package hfeed

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/eventtext"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/extsale"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/gaquota"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/priceresolve"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesstate"
)

// ─────────────────────────────────────────────────────────────────────────────
// Response types
// ─────────────────────────────────────────────────────────────────────────────

// publicFeedEventResponse is the JSON shape for a single event in the list and
// detail endpoints.
//
// Wave 4 (AB-36/AB-37): the event no longer carries a venue or own dates.
// first_session_at / last_session_at mirror the trigger-maintained session
// window cache and are null for an event with no sessions; venue data lives
// on the sessions (widgets render per-session dates already).
type publicFeedEventResponse struct {
	ID            string  `json:"id"`
	DisplayNumber int64   `json:"display_number"`
	OrgID         string  `json:"org_id"`
	Name          string  `json:"name"`
	Description   *string `json:"description"`
	// Slug is the event's public page address (null until one is assigned),
	// AgeRating and ShortDescription are the organizer's catalog fields (P-5).
	Slug             *string `json:"slug"`
	AgeRating        *string `json:"age_rating"`
	ShortDescription *string `json:"short_description"`
	// DescriptionHTML and DescriptionText are the safe HTML and the plain text of
	// Description, read with the event's format flag (spec 44, RT-03a). nil when
	// there is no description. Description itself stays the raw stored value.
	DescriptionHTML *string `json:"description_html"`
	DescriptionText *string `json:"description_text"`
	// ContentLocale is the language of the text served; AvailableLocales is the
	// original language plus the languages with a translation; TranslationStale
	// is true when a served translation was made from another original (spec 63 §16.3).
	ContentLocale    string   `json:"content_locale"`
	AvailableLocales []string `json:"available_locales"`
	TranslationStale bool     `json:"translation_stale"`
	Status           string   `json:"status"`
	FirstSessionAt   *string  `json:"first_session_at"`
	LastSessionAt    *string  `json:"last_session_at"`
	VenueNames       []string `json:"venue_names"`
	Visibility       string   `json:"visibility"`
	ImageURL         *string  `json:"image_url"`
	// PosterMediaID is the event-level default poster (AB-47/AB-47c). Sessions
	// fall back to this cover when they don't set their own poster_media_id.
	PosterMediaID *string `json:"poster_media_id"`
	// PosterURL is the public URL for the event-level poster cover (nil when
	// no cover is set). Sessions can override this per-session (AB-47c).
	PosterURL *string `json:"poster_url"`
	// SeriesID is the tour (event_series) the event belongs to, absent when it
	// has none, so the feed of an event without a tour keeps its old fields.
	// Read in one batch by hydrateFeedSeriesIDs, never via EventRow.
	SeriesID *string `json:"series_id,omitempty"`
	// PageURL is the buyers' hosted page address of the event ("" when it is
	// unknown: no slug, or the server has no PUBLIC_TICKETS_BASE_URL). Built
	// only by publicurl.Page, see hydrateFeedPageURLs.
	PageURL   string `json:"page_url"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// mediaFileURL builds the public URL for a media object id.
//
// Feature #435/#436 (AB-47b/AB-47c) — media objects are served from
// /v1/media-files/{id} on the same host as the API. Feature #535 (spec 22
// §2.1) upgrades that to an ABSOLUTE SIGNED URL on the API public origin when
// a signer is wired, because GET /v1/media-files/{uuid} answers 401 without
// the expires/sig pair and third-party consumers fetch the artwork
// themselves. With no signer (unit tests, deployments without media storage)
// the pre-#535 host-relative shape is kept verbatim.
func (h *Handler) mediaFileURL(ctx context.Context, id uuid.UUID) string {
	if h != nil && h.mediaSigner != nil {
		if signed := h.mediaSigner(ctx, id); signed != "" {
			return signed
		}
	}
	return "/v1/media-files/" + id.String()
}

func (h *Handler) publicFeedEventFromRow(ctx context.Context, e gen.EventRow) publicFeedEventResponse {
	resp := publicFeedEventResponse{
		ID:               e.ID.String(),
		DisplayNumber:    e.DisplayNumber,
		OrgID:            e.OrgID.String(),
		Name:             e.Name,
		Description:      e.Description,
		Slug:             e.Slug,
		AgeRating:        e.AgeRating,
		ShortDescription: e.ShortDescription,
		Status:           e.Status,
		VenueNames:       []string{},
		Visibility:       e.Visibility,
		ImageURL:         e.ImageURL,
		CreatedAt:        e.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:        e.UpdatedAt.UTC().Format(time.RFC3339),
	}
	if e.PosterMediaID != nil {
		mid := e.PosterMediaID.String()
		url := h.mediaFileURL(ctx, *e.PosterMediaID)
		resp.PosterMediaID = &mid
		resp.PosterURL = &url
	}
	if e.FirstSessionAt != nil {
		s := e.FirstSessionAt.UTC().Format(time.RFC3339)
		resp.FirstSessionAt = &s
	}
	if e.LastSessionAt != nil {
		s := e.LastSessionAt.UTC().Format(time.RFC3339)
		resp.LastSessionAt = &s
	}
	return resp
}

// hydrateFeedVenueNames fills VenueNames from one ListEventVenueNames round
// trip (AB-36 step 5). Non-fatal: the venue list is presentational and the
// feed must not 500 because of it.
func (h *Handler) hydrateFeedVenueNames(ctx context.Context, responses []publicFeedEventResponse) {
	if h.publicFeedQueries == nil || len(responses) == 0 {
		return
	}
	ids := make([]uuid.UUID, 0, len(responses))
	for _, resp := range responses {
		if id, err := uuid.Parse(resp.ID); err == nil {
			ids = append(ids, id)
		}
	}
	names, err := h.publicFeedQueries.ListEventVenueNames(ctx, ids)
	if err != nil {
		h.logger.Warn("public_feed: venue-name hydration failed", slog.String("error", err.Error()))
		return
	}
	for i := range responses {
		if id, err := uuid.Parse(responses[i].ID); err == nil {
			if vn, ok := names[id]; ok {
				responses[i].VenueNames = vn
			}
		}
	}
}

// publicFeedTierResponse is the JSON shape for a ticket tier in the detail response.
type publicFeedTierResponse struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	PricingMode     string  `json:"pricing_mode"`
	PriceAmount     int64   `json:"price_amount"`
	Currency        string  `json:"currency"`
	PwywMin         *int64  `json:"pwyw_min"`
	PwywMax         *int64  `json:"pwyw_max"`
	Capacity        *int32  `json:"capacity"`
	SaleWindowStart *string `json:"sale_window_start"`
	SaleWindowEnd   *string `json:"sale_window_end"`
	SortOrder       int32   `json:"sort_order"`
	// AB-48 scheduled pricing: CurrentPrice is the effective price NOW
	// (price_amount stays the base); NextPriceChangeAt is when it next
	// changes ("price rises on <date>"), nil when no change is known.
	CurrentPrice      int64   `json:"current_price"`
	NextPriceChangeAt *string `json:"next_price_change_at"`
	// NextPrice is the price from NextPriceChangeAt on ("the price rises to
	// 22 EUR on 10.11"), omitted when no change is known.
	NextPrice *int64 `json:"next_price,omitempty"`
	// PriceStep is set on a category that sells in steps by tickets sold
	// (a chain with a dearer next step, spec 51 §4.2): how many tickets are
	// left at this price and what the next step costs. The numbers are the
	// real ones; the widget never makes up a "few left".
	PriceStep *publicFeedPriceStep `json:"price_step,omitempty"`
	// IsOpen is false for a category an operator closed: it accepts no new
	// holds, so the widget must not offer it (migration 0101, plan
	// 08_architecture/23 step 5).
	IsOpen bool `json:"is_open"`
	// Available is how many places the category still has free — what the
	// widget's quantity picker must cap at, rather than the declared
	// Capacity. 0 when the category is closed or outside its sale window;
	// null when the category owns no place at all (a ledger-only session),
	// in which case the widget falls back to Capacity as before.
	Available *int `json:"available"`
	// IsAddon: an add-on category (migration 0197), sold only together with
	// a main category ticket of the same session. Once the session's main
	// categories are gone its Available is 0.
	IsAddon bool `json:"is_addon"`
	// Admits is false for a category whose tickets do not admit (migration
	// 0238): goods handed over by the ticket's barcode, never an entry.
	Admits bool `json:"admits"`
}

func publicFeedTierFromRow(t gen.TicketTierRow) publicFeedTierResponse {
	resp := publicFeedTierResponse{
		ID:           t.ID.String(),
		Name:         t.Name,
		PricingMode:  t.PricingMode,
		PriceAmount:  t.PriceAmount,
		CurrentPrice: t.PriceAmount,
		Currency:     t.Currency,
		PwywMin:      t.PwywMin,
		PwywMax:      t.PwywMax,
		Capacity:     t.Capacity,
		SortOrder:    t.SortOrder,
		IsOpen:       t.IsOpen,
		Admits:       true,
	}
	if t.SaleWindowStart != nil {
		s := t.SaleWindowStart.UTC().Format(time.RFC3339)
		resp.SaleWindowStart = &s
	}
	if t.SaleWindowEnd != nil {
		s := t.SaleWindowEnd.UTC().Format(time.RFC3339)
		resp.SaleWindowEnd = &s
	}
	return resp
}

// publicFeedTierAvailable is how many places a category still has free, or
// nil when it owns none at all.
//
// A closed category, or one outside its sale window, answers 0 — the exact
// gate the sales paths apply (hcheckout.CategorySellable), so the widget
// can never offer a quantity the hold would refuse. A category with no
// places of its own answers nil rather than 0: a ledger-only session has
// nothing per-category to count, and 0 there would read as "sold out".
func publicFeedTierAvailable(t gen.TicketTierRow, stats map[uuid.UUID]gaquota.Stats, now time.Time) *int {
	if hcheckout.CategorySellable(t, now) != nil {
		zero := 0
		return &zero
	}
	st, ok := stats[t.ID]
	if !ok {
		return nil
	}
	n := int(st.Available)
	if n < 0 {
		n = 0
	}
	return &n
}

// withoutPlacelessTiers drops the categories listed in placeless (see
// gen.ListPlacelessPlanTierIDsBySessions), keeping the order of the rest.
func withoutPlacelessTiers(tiers []gen.TicketTierRow, placeless map[uuid.UUID]bool) []gen.TicketTierRow {
	if len(placeless) == 0 {
		return tiers
	}
	out := make([]gen.TicketTierRow, 0, len(tiers))
	for _, t := range tiers {
		if !placeless[t.ID] {
			out = append(out, t)
		}
	}
	return out
}

// BuyerFieldItem describes a single buyer-form field that the widget should
// render.  Emitted as buyer_fields:[{key,required,enabled}] in the session
// payload so the widget can build the checkout form from the API response
// without any hard-coded assumptions (feature #321 WID-0d).
type BuyerFieldItem struct {
	Key      string `json:"key"`
	Required bool   `json:"required"`
	Enabled  bool   `json:"enabled"`
}

// publicFeedSessionResponse is the JSON shape for a session in the detail response.
//
// AdmissionMode, SchemaURL and SeatStatusURL are populated only when the
// session is seated (admission_mode != 'general_admission'); they are
// emitted as top-level fields so widget consumers can decide whether to
// call the SEAT-B3 endpoints without pattern-matching the session shape.
//
// BuyerFields exposes the channel-level buyer-form configuration (feature
// #321 WID-0d) so the widget can render and validate the buyer form fields
// without hard-coding assumptions.
type publicFeedSessionResponse struct {
	ID      string `json:"id"`
	StartAt string `json:"start_at"`
	EndAt   string `json:"end_at"`
	// SalesEndAt is when ticket sales close (the organizer's choice, the
	// start by default); after it every category reports available 0.
	// DoorsOpenAt is the optional "doors open" time, null when not set.
	SalesEndAt    string           `json:"sales_end_at"`
	DoorsOpenAt   *string          `json:"doors_open_at"`
	CapacityTotal int32            `json:"capacity_total"`
	Status        string           `json:"status"`
	AdmissionMode string           `json:"admission_mode,omitempty"`
	SchemaURL     string           `json:"schema_url,omitempty"`
	SeatStatusURL string           `json:"seat_status_url,omitempty"`
	BuyerFields   []BuyerFieldItem `json:"buyer_fields"`
	// ServiceFeePercent is the channel's service charge as a decimal string
	// ("5.00" = 5 %, "0.00" = none), applied on top of the ticket prices at
	// checkout (channelPricingRules). The widget shows it as a cart line so
	// the buyer sees the total before the payment page does.
	ServiceFeePercent string `json:"service_fee_percent"`
	// PaymentWindowSeconds is how long the buyer has on the payment page of
	// this channel (spec 62 П-3): the channel's own window, or the
	// deployment's, never below a provider's floor. 0 when no window is
	// configured. checkout/start answers the exact deadline
	// (payment_expires_at).
	PaymentWindowSeconds int64 `json:"payment_window_seconds"`
	// PromoCodesAvailable is true when the organization has at least one promo
	// code that is active, inside its date window and not used up. The widget
	// shows its promo field only then. It says nothing about which code, nor
	// whether one fits a cart: checkout/quote decides that.
	PromoCodesAvailable bool `json:"promo_codes_available"`
	// EmbeddedPayment is true when a payment started on this feed would be
	// embedded in the page (deployment switch on, channel not forced to the
	// hosted page, the organization's provider config holds the browser key).
	// The widget loads the provider's script early only then. Says nothing
	// secret: no key is sent.
	EmbeddedPayment bool `json:"embedded_payment"`
	// ShowWithdrawalNotice is true when the seller organization is in the
	// EU/EEA (legal-address country, else the organization country): the
	// widget then tells the buyer before payment that tickets for an event
	// on a specific date carry no right of withdrawal. False everywhere
	// else, including an unknown country.
	ShowWithdrawalNotice bool `json:"show_withdrawal_notice"`
	// WhiteLabel is true when the event's brand (its promoter, else the
	// organization) has white label today (spec 08_architecture/53): the
	// widget then hides its "Tickets: Arena Sold Out" badge.
	WhiteLabel bool `json:"white_label"`
	// Consent tells the widget whether the buyer must tick "I accept the sale
	// terms of the organizer <seller_legal_name> and the platform policy"
	// before paying (P2), and which two pages the text links to.
	Consent publicConsentBlock `json:"consent"`
	// MarketingOptIn tells the widget whether to offer the separate,
	// never-required tick "send me news and offers" (spec 51-1), whose
	// mailings it is for and the discount it earns.
	MarketingOptIn publicMarketingBlock `json:"marketing_optin"`
	// CartReminder says whether the organizer reminds a buyer once by e-mail
	// of an unpaid order (spec 51-1), so the widget can say so under the
	// e-mail field.
	CartReminder bool `json:"cart_reminder"`
	// Timezone is the IANA zone of the session's venue (`venues.timezone`),
	// "" when the venue has none. The widget formats the session chips in
	// it: a buyer whose phone lives in another zone (found 2026-09-29 — an
	// organizer in UTC+3 saw her 11:00 and 12:30 Madrid shows as 13:00 and
	// 14:30) must still read the venue's local time, the one on the door.
	Timezone string `json:"timezone"`
	// SalesState is the session's sales state by the rule every surface
	// shares (package salesstate, migration 0183): open, soon, sold_out,
	// ended or cancelled. "soon" and "sold_out" set by the organizer close
	// the sale in every channel; the widget then shows the state instead of
	// the picker. "" only when the state could not be loaded.
	SalesState string                   `json:"sales_state"`
	Tiers      []publicFeedTierResponse `json:"tiers"`
	// SalesMode is who sells the tickets: "platform" or "external" (migration
	// 0221). For "external" the sales_state is "external", tiers is empty and
	// External carries the partner's box office; buyers go there instead of
	// buying here. External is null for a platform session.
	SalesMode string        `json:"sales_mode"`
	External  *extsale.View `json:"external"`
	// PosterMediaID / PosterURL are the resolved cover (AB-47c): the session
	// value when set, otherwise the event fallback. Same on both fields.
	// The widget uses PosterURL directly; media_id is exposed for callers
	// that need to hit a different variant/thumbnail endpoint later.
	PosterMediaID *string `json:"poster_media_id"`
	PosterURL     *string `json:"poster_url"`
	// MediaGallery is the ordered per-session gallery (AB-47b/AB-47c).
	// Populated only when the session actually has gallery items; each
	// element carries a URL (`poster_url` for kind='poster' rows built
	// from media_id, `video_url` for kind='video' rows) so callers do
	// not need to construct URLs themselves.
	MediaGallery []publicFeedMediaItem `json:"media_gallery"`
}

// publicFeedMediaItem is the public shape for one row of a session media
// gallery in the public feed / widget payload (AB-47c).
type publicFeedMediaItem struct {
	Kind      string  `json:"kind"`       // "poster" | "video"
	PosterURL *string `json:"poster_url"` // filled for kind='poster'
	VideoURL  *string `json:"video_url"`  // filled for kind='video'
	Position  int     `json:"position"`
}

// BuildBuyerFields constructs the buyer_fields list from channel flags.
// The email field is always required and enabled. Name and phone are always
// offered (enabled) and are optional unless the channel's collect_name /
// collect_phone flag is on, which makes the field required (P1b, owner
// decision 2026-10-14: a buyer may leave them empty). The third state "off"
// (field not shown at all) arrives with migration 0160, not here.
// Exported so tests can invoke it directly without a live DB.
func BuildBuyerFields(collectName, collectPhone bool) []BuyerFieldItem {
	return []BuyerFieldItem{
		{Key: "email", Required: true, Enabled: true},
		{Key: "name", Required: collectName, Enabled: true},
		{Key: "phone", Required: collectPhone, Enabled: true},
	}
}

// buildBuyerFields is the unexported alias used within this package.
func buildBuyerFields(collectName, collectPhone bool) []BuyerFieldItem {
	return BuildBuyerFields(collectName, collectPhone)
}

func (h *Handler) publicFeedSessionFromRow(ctx context.Context, s gen.SessionRow, buyerFields []BuyerFieldItem) publicFeedSessionResponse {
	resp := publicFeedSessionResponse{
		ID:            s.ID.String(),
		StartAt:       s.StartAt.UTC().Format(time.RFC3339),
		EndAt:         s.EndAt.UTC().Format(time.RFC3339),
		SalesEndAt:    salesEndOf(s).UTC().Format(time.RFC3339),
		CapacityTotal: s.CapacityTotal,
		Status:        s.Status,
		BuyerFields:   buyerFields,
		Tiers:         []publicFeedTierResponse{},
		MediaGallery:  []publicFeedMediaItem{},
		SalesMode:     s.SalesMode,
		External:      extsale.ViewFromRow(s),
	}
	if resp.SalesMode == "" {
		resp.SalesMode = gen.SessionSalesModePlatform
	}
	if s.DoorsOpenAt != nil {
		d := s.DoorsOpenAt.UTC().Format(time.RFC3339)
		resp.DoorsOpenAt = &d
	}
	// Session-level poster wins over the event-level fallback (AB-47c).
	// The event fallback is applied later by applyPosterFallback when the
	// caller knows the event cover.
	if s.PosterMediaID != nil {
		mid := s.PosterMediaID.String()
		url := h.mediaFileURL(ctx, *s.PosterMediaID)
		resp.PosterMediaID = &mid
		resp.PosterURL = &url
	}
	return resp
}

// salesEndOf is the session's sales end, its start for a row built without
// one (tests, pre-0128 fixtures).
func salesEndOf(s gen.SessionRow) time.Time {
	if s.SalesEndAt.IsZero() {
		return s.StartAt
	}
	return s.SalesEndAt
}

// venueTimezone resolves a venue's IANA zone, once per venue per request
// (cache keyed by venue id; every session of an event usually shares one).
// Best effort: a lookup failure or a venue without a zone yields "" and the
// widget falls back to the viewer's own zone, as it always did.
func (h *Handler) venueTimezone(ctx context.Context, venueID uuid.UUID, cache map[uuid.UUID]string) string {
	if tz, ok := cache[venueID]; ok {
		return tz
	}
	tz := ""
	if h.sessionQueries != nil && venueID != uuid.Nil {
		venue, err := h.sessionQueries.GetVenueByID(ctx, venueID)
		switch {
		case err != nil:
			h.logger.Warn("public_feed: venue timezone lookup failed",
				slog.String("venue_id", venueID.String()), slog.String("error", err.Error()))
		case venue.Timezone != nil:
			tz = strings.TrimSpace(*venue.Timezone)
		}
	}
	cache[venueID] = tz
	return tz
}

// applyPosterFallback fills PosterMediaID/PosterURL from the event cover
// when the session did not carry its own poster (AB-47c: resolution is
// session ?? event). Called from the event-detail handler once per session
// after the event row has been loaded.
func (r *publicFeedSessionResponse) applyPosterFallback(eventPosterMediaID *string, eventPosterURL *string) {
	if r.PosterMediaID != nil || eventPosterMediaID == nil {
		return
	}
	r.PosterMediaID = eventPosterMediaID
	r.PosterURL = eventPosterURL
}

// applyMediaGallery projects a list of gen.SessionMediaItemRow into the
// public shape. Poster rows expose a poster_url built from media_id; video
// rows expose video_url. Rows are already ordered by position from the
// query, but we sort defensively.
func (h *Handler) applyMediaGallery(ctx context.Context, r *publicFeedSessionResponse, rows []gen.SessionMediaItemRow) {
	if len(rows) == 0 {
		return
	}
	items := make([]publicFeedMediaItem, 0, len(rows))
	for _, row := range rows {
		item := publicFeedMediaItem{
			Kind:     row.Kind,
			Position: int(row.Position),
		}
		switch row.Kind {
		case "poster":
			if row.MediaID != nil {
				url := h.mediaFileURL(ctx, *row.MediaID)
				item.PosterURL = &url
			}
		case "video":
			if row.VideoURL != nil {
				u := *row.VideoURL
				item.VideoURL = &u
			}
		}
		items = append(items, item)
	}
	r.MediaGallery = items
}

// applySeatingLinks fills in schema_url / seat_status_url and
// admission_mode when the underlying session is seated. Called by the
// event detail serializer after ListSessionAdmissionModesByEvent has been
// consulted. Keeps the visibility check (admission_mode != GA) in one
// place so callers can't accidentally leak the links for GA sessions.
func (r *publicFeedSessionResponse) applySeatingLinks(admissionMode string) {
	if admissionMode == "" || admissionMode == "general_admission" {
		return
	}
	r.AdmissionMode = admissionMode
	r.SchemaURL = "/v1/event-sessions/" + r.ID + "/schema"
	r.SeatStatusURL = "/v1/event-sessions/" + r.ID + "/seat-status"
}

// publicFeedPagination is the pagination metadata in the list response.
type publicFeedPagination struct {
	Page       int `json:"page"`
	PerPage    int `json:"per_page"`
	Total      int `json:"total"`
	TotalPages int `json:"total_pages"`
}

// ─────────────────────────────────────────────────────────────────────────────
// GET /v1/public/feeds/{feed_token}/events — list published events
// ─────────────────────────────────────────────────────────────────────────────

// HandlePublicFeedEvents returns published events for the given feed token.
// Unauthenticated; the token in the path acts as the read credential.
//
// Query parameters:
//
//	city_id    — filter by publication city (UUID, optional)
//	date_from  — filter events starting at or after this time (RFC3339, optional)
//	date_to    — filter events ending at or before this time (RFC3339, optional)
//	include_removed — "true" adds removed_events (see public_feed_removed.go)
//	page       — 1-indexed page number (default 1)
//	per_page   — results per page, 1-100 (default 20)
//
// Responses:
//
//	200 — event list + pagination; Cache-Control: public, max-age=60, stale-while-revalidate=30
//	404 — token unknown or revoked
//	429 — rate limited
//	503 — database not available
func (h *Handler) HandlePublicFeedEvents(w http.ResponseWriter, r *http.Request) {
	if h.publicFeedQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "The service is temporarily unavailable. Try again in a minute.", r,
		))
		return
	}

	feedToken := chi.URLParam(r, "feed_token")

	// Rate limit: per-feed-token (site-wide) + per-IP, both always evaluated.
	if !h.enforceRateLimit(w, r, "feed.rate_limited", h.rl.CheckFeedToken, feedToken) {
		return
	}

	// Validate the feed token by looking it up. Revoked / unknown → 404.
	if h.feedTokenQueries != nil {
		ft, err := h.feedTokenQueries.GetFeedTokenByToken(r.Context(), feedToken)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
					"feed.token_not_found", "This ticket link does not work any more. Ask the organizer for a new link.", r,
				))
				return
			}
			h.logger.Error("public_feed: token lookup failed",
				slog.String("feed_token", feedToken),
				slog.String("error", err.Error()),
			)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"feed.token_lookup_failed", "We could not check this ticket link. Try again in a minute.", r,
			))
			return
		}
		if !ft.IsActive {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"feed.token_not_found", "This ticket link does not work any more. Ask the organizer for a new link.", r,
			))
			return
		}
	}

	q := r.URL.Query()

	// Parse optional city_id filter.
	var cityID *uuid.UUID
	if raw := q.Get("city_id"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
				"feed.invalid_city_id", "Send city_id as a UUID.", r,
			))
			return
		}
		cityID = &id
	}

	// Parse optional date_from filter.
	var dateFrom *time.Time
	if raw := q.Get("date_from"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
				"feed.invalid_date_from", "Send date_from as an RFC 3339 date and time, for example 2026-10-13T19:00:00Z.", r,
			))
			return
		}
		dateFrom = &t
	}

	// Parse optional date_to filter.
	var dateTo *time.Time
	if raw := q.Get("date_to"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
				"feed.invalid_date_to", "Send date_to as an RFC 3339 date and time, for example 2026-10-13T19:00:00Z.", r,
			))
			return
		}
		dateTo = &t
	}

	// Parse pagination parameters.
	page := 1
	if raw := q.Get("page"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
				"feed.invalid_page", "Send page as a whole number, 1 or more.", r,
			))
			return
		}
		page = n
	}

	perPage := 20
	if raw := q.Get("per_page"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
				"feed.invalid_per_page", "Send per_page as a whole number from 1 to 100.", r,
			))
			return
		}
		perPage = n
	}

	ctx := r.Context()
	offset := int32((page - 1) * perPage) //nolint:gosec // page,perPage bounded above by validation
	limit := int32(perPage)               //nolint:gosec // perPage bounded above by validation

	// Count total matching events for pagination metadata.
	total, err := h.publicFeedQueries.CountPublishedEventsByFeedToken(ctx, feedToken, cityID, dateFrom, dateTo)
	if err != nil {
		h.logger.Error("public_feed: count events failed",
			slog.String("feed_token", feedToken),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"feed.count_failed", "We could not load the events. Try again in a minute.", r,
		))
		return
	}

	// Fetch the page of events.
	rows, err := h.publicFeedQueries.ListPublishedEventsByFeedToken(ctx, feedToken, cityID, dateFrom, dateTo, limit, offset)
	if err != nil {
		h.logger.Error("public_feed: list events failed",
			slog.String("feed_token", feedToken),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"feed.list_failed", "We could not load the events. Try again in a minute.", r,
		))
		return
	}

	events := make([]publicFeedEventResponse, 0, len(rows))
	for _, row := range rows {
		events = append(events, h.publicFeedEventFromRow(ctx, row))
	}
	h.hydrateFeedVenueNames(ctx, events)
	h.hydrateFeedDescriptions(ctx, events)
	h.hydrateFeedTranslations(ctx, events, requestedLocale(r))
	h.hydrateFeedSeriesIDs(ctx, events)
	h.hydrateFeedPageURLs(ctx, events)

	totalPages := int(total) / perPage
	if int(total)%perPage != 0 {
		totalPages++
	}
	if totalPages == 0 {
		totalPages = 1
	}

	body := map[string]any{
		"events": events,
		"pagination": publicFeedPagination{
			Page:       page,
			PerPage:    perPage,
			Total:      int(total),
			TotalPages: totalPages,
		},
	}
	// include_removed=true: the explicit "unpublished / deleted" marker for a
	// site builder (spec 62 item P-6). Opt-in so the list widgets read stays
	// exactly as it was.
	if q.Get("include_removed") == "true" {
		removed, rmErr := h.loadRemovedFeedEvents(ctx, feedToken, time.Now().UTC())
		if rmErr != nil {
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"feed.list_failed", "We could not load the events. Try again in a minute.", r,
			))
			return
		}
		body["removed_events"] = removed
	}

	w.Header().Set("Cache-Control", "public, max-age=60, stale-while-revalidate=30")
	httputil.WriteJSON(w, http.StatusOK, body)
}

// ─────────────────────────────────────────────────────────────────────────────
// GET /v1/public/feeds/{feed_token}/events/{event_id} — event detail + tiers
// ─────────────────────────────────────────────────────────────────────────────

// HandlePublicFeedEvent returns the full detail for a single published event,
// including its sessions and each session's ticket tiers.
// Unauthenticated; the token in the path acts as the read credential.
//
// Responses:
//
//	200 — event detail; Cache-Control: public, max-age=30, stale-while-revalidate=15
//	400 — event_id is not a valid UUID
//	404 — token unknown/revoked OR event not published to this token
//	429 — rate limited
//	503 — database not available
func (h *Handler) HandlePublicFeedEvent(w http.ResponseWriter, r *http.Request) {
	if h.publicFeedQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "The service is temporarily unavailable. Try again in a minute.", r,
		))
		return
	}

	feedToken := chi.URLParam(r, "feed_token")

	// Rate limit: per-feed-token (site-wide) + per-IP, both always evaluated.
	if !h.enforceRateLimit(w, r, "feed.rate_limited", h.rl.CheckFeedToken, feedToken) {
		return
	}

	// Parse event_id from path.
	eventID, err := uuid.Parse(chi.URLParam(r, "event_id"))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"feed.invalid_event_id", "Send event_id as a UUID.", r,
		))
		return
	}

	ctx := r.Context()

	// Fetch the event — validates token + event visibility in one query.
	event, err := h.publicFeedQueries.GetPublishedEventByFeedToken(ctx, feedToken, eventID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"feed.event_not_found", "This event is not on sale here. Check the link.", r,
			))
			return
		}
		h.logger.Error("public_feed: get event failed",
			slog.String("feed_token", feedToken),
			slog.String("event_id", eventID.String()),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"feed.fetch_failed", "We could not load the event. Try again in a minute.", r,
		))
		return
	}

	var reportHTML *string
	eventResp := h.publicFeedEventFromRow(ctx, event)
	{
		hydrated := []publicFeedEventResponse{eventResp}
		h.hydrateFeedVenueNames(ctx, hydrated)
		h.hydrateFeedDescriptions(ctx, hydrated)
		reportHTML = h.hydrateFeedTranslations(ctx, hydrated, requestedLocale(r))[eventID]
		h.hydrateFeedSeriesIDs(ctx, hydrated)
		h.hydrateFeedPageURLs(ctx, hydrated)
		eventResp = hydrated[0]
	}

	// Fetch sessions for this event.
	type eventDetailResponse struct {
		publicFeedEventResponse
		Sessions []publicFeedSessionResponse `json:"sessions"`
		// Materials: the same block as the hosted page's (task 1-2c).
		Materials publicMaterials `json:"materials"`
		// Venues: the places of the event with their own postal address and
		// the session starts held there (sales page "where it takes place").
		Venues []publicVenue `json:"venues"`
		// ShopOffers: the organizer's goods a buyer may add to the ticket
		// cart (spec 71), null when the step is not available.
		ShopOffers *publicShopOffers `json:"shop_offers"`
	}

	detail := eventDetailResponse{
		publicFeedEventResponse: eventResp,
		Sessions:                []publicFeedSessionResponse{},
		Materials:               h.loadPublicMaterials(ctx, eventID, time.Now().UTC()),
		Venues:                  []publicVenue{},
	}
	detail.Materials.ReportTextHTML = reportHTML
	if vs := h.loadPublicVenues(ctx, []uuid.UUID{eventID})[eventID]; len(vs) > 0 {
		detail.Venues = vs
	}

	// Fetch buyer-field flags from the channel linked to this feed token
	// (feature #321 WID-0d). Non-fatal: defaults to email-only on error.
	defaultBuyerFields := buildBuyerFields(false, false)
	serviceFeePercent := "0.00"
	paymentWindow := h.paymentWindow
	promoCodesAvailable := false
	embeddedPayment := false
	// The tick on the sale terms is required for every paid sale (spec 68
	// section 5.1), whatever the channel's flags say or whether they read.
	consentRequired, consentLegalName := true, ""
	var feedChannelID uuid.UUID
	var shopSessions []feedShopSession
	if h.publicFeedQueries != nil {
		flags, flagsErr := h.publicFeedQueries.GetFeedTokenBuyerFlags(ctx, feedToken)
		if flagsErr == nil {
			feedChannelID = flags.SalesChannelID
			defaultBuyerFields = buildBuyerFields(flags.CollectName, flags.CollectPhone)
			if strings.TrimSpace(flags.FeePercent) != "" {
				serviceFeePercent = flags.FeePercent
			}
			paymentWindow = EffectivePaymentWindow(h.paymentWindow, flags.PaymentWindowSeconds, providerPageFloor(flags.Provider))
			promoCodesAvailable = flags.PromoCodesAvailable
			embeddedPayment = h.embeddedPaymentAvailable(ctx, flags.OrgID, flags.SalesChannelID)
			consentRequired, consentLegalName = consentFromFlags(flags)
		} else if !errors.Is(flagsErr, pgx.ErrNoRows) {
			h.logger.Error("public_feed: get buyer flags failed",
				slog.String("feed_token", feedToken),
				slog.String("error", flagsErr.Error()),
			)
		}
	}

	showWithdrawalNotice := h.showWithdrawalNotice(ctx, event.OrgID)
	whiteLabel := h.whiteLabelForEvent(ctx, eventID)
	consent := h.consentBlockFor(ctx, consentRequired, consentLegalName, eventID, feedToken)
	marketingBlock := marketingBlockFor(h.loadMarketing(ctx, event.OrgID))
	cartReminder := h.cartReminderOn(ctx, event.OrgID)

	if h.sessionQueries != nil {
		sessions, err := h.sessionQueries.ListSessionsByEvent(ctx, eventID)
		if err != nil {
			h.logger.Error("public_feed: list sessions failed",
				slog.String("event_id", eventID.String()),
				slog.String("error", err.Error()),
			)
			// Non-fatal: return the event without sessions.
		} else {
			// Fetch (id, admission_mode) for every session on this event
			// so we can annotate seated sessions with schema_url /
			// seat_status_url (feature #307, Wave SEAT-B3). A lookup
			// failure is non-fatal: the payload degrades to GA-only.
			admissionByID := map[string]string{}
			if h.sessionQueries != nil {
				modes, modeErr := h.sessionQueries.ListSessionAdmissionModesByEvent(ctx, eventID)
				if modeErr != nil {
					h.logger.Error("public_feed: list admission modes failed",
						slog.String("event_id", eventID.String()),
						slog.String("error", modeErr.Error()),
					)
				} else {
					for _, m := range modes {
						admissionByID[m.ID.String()] = m.AdmissionMode
					}
				}
			}
			venueTimezones := map[uuid.UUID]string{}
			// One batched read of every session's sales facts (migration
			// 0183). Non-fatal: without them sales_state is "" and the
			// categories still report their own availability.
			salesNow := time.Now().UTC()
			// A date still in draft is not offered: it is not on sale either
			// (GetPublicCheckoutContext, hcheckout.CheckSessionSalesOpen).
			sessions = slices.DeleteFunc(sessions, func(s gen.SessionRow) bool { return s.Status == "draft" })
			sessionIDs := make([]uuid.UUID, 0, len(sessions))
			for _, sess := range sessions {
				sessionIDs = append(sessionIDs, sess.ID)
			}
			salesFacts, factsErr := h.sessionQueries.ListSessionSalesFacts(ctx, sessionIDs, salesNow)
			if factsErr != nil {
				h.logger.Error("public_feed: session sales facts failed",
					slog.String("event_id", eventID.String()),
					slog.String("error", factsErr.Error()),
				)
			}
			var addonTiers, goodsTiers map[uuid.UUID]bool
			if h.tierQueries != nil {
				var addonErr error
				if addonTiers, addonErr = h.tierQueries.ListAddonTierIDsBySessions(ctx, sessionIDs); addonErr != nil {
					h.logger.Error("public_feed: add-on categories failed",
						slog.String("event_id", eventID.String()),
						slog.String("error", addonErr.Error()),
					)
				}
				if goodsTiers, addonErr = h.tierQueries.ListNonAdmittingTierIDsBySessions(ctx, sessionIDs); addonErr != nil {
					h.logger.Error("public_feed: non-admitting categories failed",
						slog.String("event_id", eventID.String()),
						slog.String("error", addonErr.Error()),
					)
				}
			}
			// Categories of a plan-bound session that own no place yet (an
			// extra price category before the organizer paints seats into it)
			// are not offered: the buyer has nothing to take and the hold gate
			// refuses them. One read for every session of the event. Non-fatal:
			// a failure offers them as before and the hold still refuses.
			var placelessTiers map[uuid.UUID]bool
			if h.tierQueries != nil {
				var placelessErr error
				if placelessTiers, placelessErr = h.tierQueries.ListPlacelessPlanTierIDsBySessions(ctx, sessionIDs); placelessErr != nil {
					h.logger.Error("public_feed: categories without places failed",
						slog.String("event_id", eventID.String()),
						slog.String("error", placelessErr.Error()),
					)
				}
			}
			for _, sess := range sessions {
				// The same status rule the hold gate applies, and the
				// organizer's sales state the gate also refuses on.
				sessionWithdrawn := hcheckout.SessionStatusRefusal(sess.Status, uuid.Nil, time.Time{}) != nil
				sessResp := h.publicFeedSessionFromRow(ctx, sess, defaultBuyerFields)
				if f, ok := salesFacts[sess.ID]; ok {
					sessResp.SalesState = salesstate.Effective(f.Manual, salesstate.FactsFromRow(f), salesNow)
					if salesstate.ValidManual(f.Manual) {
						sessionWithdrawn = true
					}
				}
				sellable := hcheckout.SessionSellable(sess.SalesMode)
				if !sellable && sessResp.SalesState != salesstate.Cancelled {
					// Also when the facts could not be loaded.
					sessResp.SalesState = salesstate.External
				}
				shopSessions = append(shopSessions, feedShopSession{
					ID: sess.ID, StartAt: sess.StartAt,
					OnSale: sellable && !sessionWithdrawn && sessResp.SalesState == salesstate.Open,
				})
				sessResp.ServiceFeePercent = serviceFeePercent
				sessResp.PaymentWindowSeconds = windowSeconds(paymentWindow)
				sessResp.PromoCodesAvailable = promoCodesAvailable
				sessResp.EmbeddedPayment = embeddedPayment
				sessResp.ShowWithdrawalNotice = showWithdrawalNotice
				sessResp.WhiteLabel = whiteLabel
				sessResp.Consent = consent
				sessResp.MarketingOptIn = marketingBlock
				sessResp.CartReminder = cartReminder
				sessResp.Timezone = h.venueTimezone(ctx, sess.VenueID, venueTimezones)
				// A cancelled session stays in the payload with
				// its status, so a buyer who holds tickets still sees the date
				// as cancelled — but it offers no seat map.
				if !sessionWithdrawn && sellable {
					sessResp.applySeatingLinks(admissionByID[sess.ID.String()])
				}
				sessResp.applyPosterFallback(eventResp.PosterMediaID, eventResp.PosterURL)

				// AB-47c: attach the ordered per-session media gallery.
				// sessionQueries carries the ListSessionMediaItems method
				// (added in AB-47b feature #435). Non-fatal — a lookup
				// failure degrades to an empty gallery rather than 500.
				if h.sessionQueries != nil {
					mediaRows, mediaErr := h.sessionQueries.ListSessionMediaItems(ctx, sess.ID)
					if mediaErr != nil {
						h.logger.Error("public_feed: list session media failed",
							slog.String("session_id", sess.ID.String()),
							slog.String("error", mediaErr.Error()),
						)
					} else {
						h.applyMediaGallery(ctx, &sessResp, mediaRows)
					}
				}

				// Fetch tiers for each session. A partner-sold session has none.
				if h.tierQueries != nil && sellable {
					tiers, err := h.tierQueries.ListTicketTiersBySession(ctx, sess.ID)
					if err != nil {
						h.logger.Error("public_feed: list tiers failed",
							slog.String("session_id", sess.ID.String()),
							slog.String("error", err.Error()),
						)
						// Non-fatal: return the session without tiers.
					} else {
						tiers = withoutPlacelessTiers(tiers, placelessTiers)
						// AB-48: effective prices via the ONE resolver
						// (non-fatal: a window lookup failure shows base).
						effPrices, effErr := priceresolve.ForTiers(ctx, h.tierQueries, tiers, time.Now().UTC())
						if effErr != nil {
							h.logger.Error("public_feed: price window lookup failed",
								slog.String("session_id", sess.ID.String()),
								slog.String("error", effErr.Error()),
							)
							effPrices = nil
						}
						// Per-category remaining places (plan
						// 08_architecture/23 step 5). Non-fatal: a failure
						// leaves every `available` null and the widget falls
						// back to the declared capacity, as it did before.
						placeStats, statsErr := gaquota.SessionStats(ctx, h.tierQueries, sess.ID)
						if statsErr != nil {
							h.logger.Error("public_feed: category place counters failed",
								slog.String("session_id", sess.ID.String()),
								slog.String("error", statsErr.Error()),
							)
							placeStats = nil
						}
						now := time.Now().UTC()
						steps := h.loadChainView(ctx, sess.ID, tiers)
						for _, tier := range tiers {
							if steps.hide[tier.ID] {
								// A step of a chain that does not sell now:
								// one card per chain, never a false "sold out".
								continue
							}
							tr := publicFeedTierFromRow(tier)
							if name, ok := steps.name[tier.ID]; ok {
								tr.Name = name
							}
							if eff, ok := effPrices[tier.ID]; ok {
								tr.CurrentPrice = eff.Amount
								if eff.NextChangeAt != nil {
									s := eff.NextChangeAt.UTC().Format(time.RFC3339)
									tr.NextPriceChangeAt = &s
									tr.NextPrice = eff.NextAmount
								}
							}
							if sessionWithdrawn {
								// The hold gate refuses every NEW hold on this
								// session (hcheckout.CheckSessionSalesOpen), so
								// no category has a place to offer.
								zero := 0
								tr.Available = &zero
							} else {
								tr.Available = publicFeedTierAvailable(hcheckout.CapSaleWindow(tier, salesEndOf(sess)), placeStats, now)
							}
							tr.IsAddon = addonTiers[tier.ID]
							tr.Admits = !goodsTiers[tier.ID]
							if tr.IsAddon && sessResp.SalesState == salesstate.SoldOut {
								// Every main ticket is gone: an add-on alone
								// cannot be bought (hcheckout.CheckAddonCompanions).
								zero := 0
								tr.Available = &zero
							}
							tr.PriceStep = steps.priceStep(tier.ID, tr, effPrices, tiers)
							sessResp.Tiers = append(sessResp.Tiers, tr)
						}
					}
				}

				detail.Sessions = append(detail.Sessions, sessResp)
			}
		}
	}
	detail.ShopOffers = h.loadPublicShopOffers(ctx, event.OrgID, eventID, feedChannelID, shopSessions, time.Now().UTC())

	w.Header().Set("Cache-Control", "public, max-age=30, stale-while-revalidate=15")
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"event": detail,
	})
}

// hydrateFeedDescriptions fills DescriptionHTML/Text from one batched read of
// the events' description_format flags (spec 44, RT-03a). Non-fatal like the
// venue names: without the flag the views stay nil (the server never guesses a
// format) and the raw description is still there.
//
// The format is read by a second statement, not by the query that read the
// description (the format is not in the shared event SELECTs, and this batch
// costs one round trip for the whole list). A PATCH or a backfill that
// converts this event between the two statements can give ONE response the
// old text with the new format, or the reverse. For display that is harmless:
// the views are rebuilt by the sanitiser from whatever it gets, so nothing
// unsafe can come out of it, the worst case is tags shown as words (or marks
// lost) in that one response, and the next request is right. Nothing is
// written back from these views. A reader that WRITES back what it read (the
// event-bundle export) reads both in one RepeatableRead snapshot instead.
func (h *Handler) hydrateFeedDescriptions(ctx context.Context, responses []publicFeedEventResponse) {
	if h.publicFeedQueries == nil || len(responses) == 0 {
		return
	}
	ids := make([]uuid.UUID, 0, len(responses))
	for _, resp := range responses {
		if id, err := uuid.Parse(resp.ID); err == nil {
			ids = append(ids, id)
		}
	}
	formats, err := h.publicFeedQueries.ListEventDescriptionFormats(ctx, ids)
	if err != nil {
		h.logger.Warn("public_feed: description format hydration failed", slog.String("error", err.Error()))
		return
	}
	for i := range responses {
		id, err := uuid.Parse(responses[i].ID)
		if err != nil || responses[i].Description == nil {
			continue
		}
		if format := formats[id]; format != "" {
			v := eventtext.ViewDescription(*responses[i].Description, format)
			responses[i].DescriptionHTML, responses[i].DescriptionText = &v.HTML, &v.Text
		}
	}
}
