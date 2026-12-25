// types.go defines the snake_case response shape of the Bil24 session import
// (spec §13.2 step 9).
package himports

import (
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
)

// Warning codes emitted by the import. Warnings never fail the import — they
// tell the operator which parts of the payload could not be applied verbatim
// so the site side can decide whether to follow up.
const (
	// WarnSeatingNotImported — the payload carried a seatList but no svg, so
	// there is no geometry to hang the seats on and the session stays
	// general admission (spec §13.2 step 6).
	WarnSeatingNotImported = "import.seating_not_imported"
	// WarnSeatsBlocked — seatList entries with available:false were imported
	// as blocked ('unavailable') seats and are not on sale.
	WarnSeatsBlocked = "import.seats_blocked"
	// WarnSeatsSoldUpstream — seats the svg plan marks sbt:state="4" were
	// imported as sold: taken in the source system, never on sale here and
	// not reopenable by the operator unblock action.
	WarnSeatsSoldUpstream = "import.seats_sold_upstream"
	// WarnSeatNotInPlan — a seatList entry referenced a seat id the svg
	// seating plan does not contain; the entry was ignored.
	WarnSeatNotInPlan = "import.seat_not_in_plan"
	// WarnCategoryUnmapped — the seating plan references a category that
	// categoryList does not declare, so those seats carry no ticket tier.
	WarnCategoryUnmapped = "import.category_unmapped"
	// WarnPosterSkipped — action.bigPosterUrl could not be side-loaded.
	WarnPosterSkipped = "import.poster_skipped"
	// WarnCountryUnresolved — venue.countryName did not match any known
	// countries row and cannot be created (arena needs ISO codes + currency,
	// which the Bil24 payload does not carry).
	WarnCountryUnresolved = "import.country_unresolved"
	// WarnCityUnresolved — the city could not be resolved or created,
	// usually because its country is unresolved.
	WarnCityUnresolved = "import.city_unresolved"
	// WarnCurrencyLocked — the payload's currency differs from the stored
	// one but the session already has tickets, so the currency was kept.
	WarnCurrencyLocked = "import.currency_locked"
	// WarnChargePercentMismatch — actionEvent.chargePercent differs from the
	// channel fee_percent. Per spec §13.2 step 7 the channel is NEVER
	// modified by an import; the value is informational only.
	WarnChargePercentMismatch = "import.charge_percent_mismatch"
	// WarnPublishSkipped — publish:true was requested but the standard
	// publish gate rejected the transition.
	WarnPublishSkipped = "import.publish_skipped"
	// WarnSessionLeftDraft — the event is published and the session of the
	// bundle is a draft in it: a new one sent with publish:false, or one that
	// was a draft and was not sent with publish:true.
	WarnSessionLeftDraft = "import.session_left_draft"
	// WarnCategoryRepeated — two entries of categoryList address one category
	// by its id. It stays one category, with the values of the last entry.
	WarnCategoryRepeated = "import.category_repeated"
	// WarnVenueTimezoneKept — the payload carried a timezone that differs
	// from the one already stored on the existing venue; the stored value
	// wins because changing it would move every existing session.
	WarnVenueTimezoneKept = "import.venue_timezone_kept"
	// WarnVenueMatchedByName — a source=arena bundle carried no venueId and
	// an existing active venue of the organization matched on name
	// (event-bundle spec §3.2 step 4). The matched venue is reused AS IS:
	// address/geo/timezone from the payload are deliberately not applied.
	WarnVenueMatchedByName = "import.venue_matched_by_name"
	// WarnTierNotInPayload — the session carries ticket tiers the bundle did
	// not mention. They are closed, never deleted (syncImportedCategoryQuotas;
	// a bundle cannot delete), and their compat ids are listed in the
	// message so the site can reconcile.
	WarnTierNotInPayload = "import.tier_not_in_payload"
	// WarnChannelPublicationSkipped — publish:true succeeded, but the calling
	// organization API key is not bound to a sales channel, so the event was
	// not published into any channel and the site's webhook subscriber (which
	// hangs off channel → feed token → publication) will never be found
	// (feature #536, spec 22 §2.2).
	WarnChannelPublicationSkipped = "import.channel_publication_skipped"
	// WarnHostedPageEnabled — advisory: a channel named in channelIds had no
	// storefront page yet, so the import switched its
	// settings.hosted_page.enabled on. An organizer publishing from the
	// event center expects a sales link that opens; until 2026-09-29 the
	// flag had to be typed into the admin's settings JSON by hand and the
	// bot's link answered 404 ("Arena Test Promotions").
	WarnHostedPageEnabled = "import.hosted_page_enabled"
	// WarnCategorySoldOut — a category was declared with availability 0.
	// A General Admission category with a quantity of 0 is illegal (plan
	// 08_architecture/23 decision 3), so arena created it CLOSED with a
	// quantity of 1; an operator sets the real quantity and opens it.
	WarnCategorySoldOut = "import.category_sold_out"
	// WarnCategoryQuantityBelowUsed — an arena-native bundle asked for a
	// category quantity below the places it has already held or sold; the
	// previous quantity is kept (plan 08_architecture/23, event-center edits).
	WarnCategoryQuantityBelowUsed = "import.category_quantity_below_used"
	// WarnFieldIgnoredForSource — a field that only makes sense for the other
	// source was present and ignored (for source=arena: chargePercent,
	// seatingPlanId, seatingPlanName — event-bundle spec §3 / §5).
	WarnFieldIgnoredForSource = "import.field_ignored_for_source"
)

// Warning is one non-fatal note about the import.
type Warning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ImportSessionResponse is the 200/201 body of the Bil24 session import
// (spec §13.2 step 9).
//
// TierIDs maps the Bil24 categoryPriceId (as a decimal string, because JSON
// object keys are always strings) to the arena ticket-tier UUID.
//
// SeatingPlanVersionID and SeatsMaterialized describe the seated half of the
// import (spec §13.2 step 6): the plan version the session was bound to and
// the number of session_seats rows (assigned seats plus GA units) the session
// carries. Both stay null / 0 for a payload without an svg block, which is
// imported as a pure general-admission session.
// ExternalRef echoes the idempotency key the bundle was stored under, or null
// when the payload carried none (only possible for source=bil24).
//
// CompatIDs is the identifier set the caller must persist on its side
// (event-bundle spec §4): for source=arena these are the ids arena just
// minted, for source=bil24 they are the ids the payload supplied, echoed back
// after registration. Either way they are exactly what GET_ALL_ACTIONS will
// later report, so the site can store them immediately instead of waiting for
// a catalog sync.
type ImportSessionResponse struct {
	EventID              uuid.UUID            `json:"event_id"`
	SessionID            uuid.UUID            `json:"session_id"`
	TierIDs              map[string]uuid.UUID `json:"tier_ids"`
	SeatingPlanVersionID *uuid.UUID           `json:"seating_plan_version_id"`
	SeatsMaterialized    int                  `json:"seats_materialized"`
	Warnings             []Warning            `json:"warnings"`
	Created              bool                 `json:"created"`
	ExternalRef          *string              `json:"external_ref"`
	CompatIDs            ImportCompatIDs      `json:"compat_ids"`
	Publication          *ImportPublication   `json:"publication"`
	// Publications lists every channel binding this import performed: the
	// API key's own channel (if any) followed by the request's channelIds.
	// Never null — an empty array when none happened.
	Publications []ImportPublication `json:"publications"`
	// EventUpdatedAt is the event's updated_at as this import left it, read
	// inside the import transaction. A client that edits the event in several
	// calls compares it with a later read to tell its own write from somebody
	// else's edit. Absent from a dry run.
	EventUpdatedAt *time.Time `json:"event_updated_at,omitempty"`
}

// ImportPublication reports the channel binding the import performed on the
// caller's behalf (feature #536, spec 22 §2.2): the sales channel the calling
// organization API key is bound to, the feed token that carries the channel's
// webhook fan-out (minted with label auto:event-bundle on first use) and the
// event_publications row itself.
//
// It is null whenever no binding happened — the caller is a human operator, the
// bundle did not ask for publish:true, the publish gate refused, or the key is
// not bound to a channel (which also raises import.channel_publication_skipped).
type ImportPublication struct {
	ChannelID     uuid.UUID `json:"channel_id"`
	FeedTokenID   uuid.UUID `json:"feed_token_id"`
	PublicationID uuid.UUID `json:"publication_id"`
}

// ImportCompatIDs is the compatibility-identifier block of the import response
// (event-bundle spec §4).
//
// CategoryPriceIDs is aligned POSITIONALLY with the request's categoryList, so
// the caller can zip the two without consulting tier_ids. It is never nil —
// the response contract promises an array.
type ImportCompatIDs struct {
	ActionID         int64   `json:"action_id"`
	ActionEventID    int64   `json:"action_event_id"`
	VenueID          int64   `json:"venue_id"`
	CategoryPriceIDs []int64 `json:"category_price_ids"`
	// CategoryQuantities is aligned the same way: how many places each
	// category owns AFTER the import — arena's answer, which differs from the
	// requested quantity when a reduction was refused
	// (import.category_quantity_below_used). nil for a category whose places
	// come from a seating plan. Never nil itself.
	CategoryQuantities []*int32 `json:"category_quantities"`
}

// ImportIssue is one error of an event-bundle dry run (task 3-1): the error
// the import would answer, with the field it is about.
type ImportIssue struct {
	// Code is the same machine code the import's error envelope carries.
	Code    string `json:"code"`
	Message string `json:"message"`
	// Field is the RFC 6901 JSON pointer of the bundle field the error is
	// about ("/categoryList/1/price"), "" when it concerns the whole bundle.
	Field string `json:"field"`
	// Status is the HTTP status the import would answer with.
	Status int `json:"status"`
}

// ImportDefault is one value the import would fill in because the bundle
// leaves it out.
type ImportDefault struct {
	// Name is a stable key: start_time, session_end_time, sales_end_time,
	// venue_timezone, category_name, event_slug, session_status.
	Name string `json:"name"`
	// Field is the JSON pointer of the bundle field the value stands in for,
	// "" when the value has no field in the bundle (event_slug).
	Field string `json:"field"`
	Value string `json:"value"`
}

// ImportDryRunResponse is the 200 body of
// POST .../imports/event-bundle?dry_run=true.
type ImportDryRunResponse struct {
	DryRun bool `json:"dry_run"`
	// Valid is true when errors is empty: the same bundle imported now would
	// be accepted.
	Valid bool `json:"valid"`
	// Source is the resolved source, "" when the bundle's source is refused.
	Source string `json:"source"`
	// Normalized is the bundle as the import reads it (trimmed, source and
	// externalRef resolved, currency upper-cased), in the bundle's own
	// camelCase shape. Defaults are NOT filled in: they are listed apart.
	Normalized bil24compat.ImportSessionRequest `json:"normalized"`
	Defaults   []ImportDefault                  `json:"defaults"`
	Warnings   []Warning                        `json:"warnings"`
	Errors     []ImportIssue                    `json:"errors"`
	// EventID / SessionID name the existing event and session the bundle
	// edits; null when the import would create them (or could not tell).
	EventID   *uuid.UUID `json:"event_id"`
	SessionID *uuid.UUID `json:"session_id"`
}

// warningSink accumulates warnings in emission order while de-duplicating on
// code — a repeated code with a different message would only add noise.
type warningSink struct {
	seen  map[string]struct{}
	items []Warning
}

func newWarningSink() *warningSink {
	return &warningSink{seen: make(map[string]struct{})}
}

func (s *warningSink) add(code, message string) {
	if _, dup := s.seen[code]; dup {
		return
	}
	s.seen[code] = struct{}{}
	s.items = append(s.items, Warning{Code: code, Message: message})
}

// drop removes the warning with code, if any. The dry run uses it to
// withhold a warning built from another organization's row.
func (s *warningSink) drop(code string) {
	if _, ok := s.seen[code]; !ok {
		return
	}
	delete(s.seen, code)
	kept := s.items[:0]
	for _, w := range s.items {
		if w.Code != code {
			kept = append(kept, w)
		}
	}
	s.items = kept
}

// list returns the accumulated warnings, never nil — the response contract
// promises an array.
func (s *warningSink) list() []Warning {
	if s.items == nil {
		return []Warning{}
	}
	return s.items
}
