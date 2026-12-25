// import_wire.go — request payload for the operator-side Bil24 session
// import, POST /v1/organizations/{org_id}/imports/bil24-session (feature
// #517, W1-C3c; spec §13.2).
//
// The payload is assembled by the site-side import module out of raw Bil24
// GET_ALL_ACTIONS / GET_SEAT_LIST / image?type=seatingPlan responses, so it
// keeps the legacy Bil24 camelCase key names verbatim. That is why these
// types live in the wire-adapter package (allowlisted in the httpserver
// snake_case guardrail) and not in the handler package: the snake_case
// response shape is defined in httpserver/himports.
//
// Everything here is decoding + normalisation only — no database or HTTP
// concerns. Validation that needs platform state (org membership, existing
// external-id mappings, sales) lives in the handler.

package bil24compat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat/money"
)

// ExternalIDCeiling mirrors compatids' invariant: Bil24-originated
// identifiers are always below 1e9, arena-originated ones are at or above
// it. A payload carrying an id at or above the ceiling is a sign the caller
// echoed an arena system id back at us, which would corrupt the mapping
// table — it is rejected with compat.external_id_out_of_range.
const ExternalIDCeiling int64 = 1_000_000_000

// ErrExternalIDOutOfRange is returned by ImportSessionRequest.Validate when
// any Bil24 identifier in the payload is not a positive value below
// ExternalIDCeiling.
var ErrExternalIDOutOfRange = errors.New("bil24 external id out of range")

// ErrArenaIDOutOfRange is the mirror image of ErrExternalIDOutOfRange for the
// arena-native bundle: identifiers arena minted itself are always at or above
// ExternalIDCeiling, so a smaller value is a Bil24 id sent under
// source=arena by mistake (event-bundle spec §3.1 / §5,
// import.arena_id_out_of_range).
var ErrArenaIDOutOfRange = errors.New("arena compat id out of range")

// Import sources accepted by the event-bundle endpoint (event-bundle spec
// §1 / §3). SourceBil24 is the legacy relay path (ids come from Bil24 and are
// below the ceiling); SourceArena is the site/bot path where arena mints the
// ids itself.
const (
	SourceBil24 = "bil24"
	SourceArena = "arena"
)

// MaxExternalRefLength bounds ImportSessionRequest.ExternalRef, matching the
// CHECK on session_external_refs.external_ref (migration 0099).
const MaxExternalRefLength = 200

// KnownImportSource reports whether s is one of the two accepted source
// values. An empty string is NOT a known source — the caller decides whether
// a missing source defaults to bil24 (legacy route) or is a hard error
// (event-bundle route).
func KnownImportSource(s string) bool {
	return s == SourceBil24 || s == SourceArena
}

// NullableString is a JSON string that tells an ABSENT key from an explicit
// null and from a value: Present is false when the key was not sent, Value is
// nil for null. Marshalling writes null or the string; with `omitzero` an
// absent value leaves the key out.
type NullableString struct {
	Present bool
	Value   *string
}

// UnmarshalJSON records that the key was sent.
func (n *NullableString) UnmarshalJSON(data []byte) error {
	n.Present = true
	if string(data) == "null" {
		n.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	n.Value = &s
	return nil
}

// MarshalJSON writes null or the string.
func (n NullableString) MarshalJSON() ([]byte, error) {
	if n.Value == nil {
		return []byte("null"), nil
	}
	return json.Marshal(*n.Value)
}

// IsZero reports an absent key, for the `omitzero` tag.
func (n NullableString) IsZero() bool { return !n.Present }

// ImportSessionAction is the Bil24 "action" (arena: event) block.
type ImportSessionAction struct {
	ActionID       int64  `json:"actionId"`
	ActionName     string `json:"actionName"`
	FullActionName string `json:"fullActionName"`
	Description    string `json:"description"`
	// DescriptionFormat (arena extension, spec 44) says how description is
	// written: "text" (default, the old marks) or "art" (HTML). The server
	// passes the text through richtext.Normalize and stores ART either way
	// (422 import.invalid_description when refused).
	DescriptionFormat string `json:"descriptionFormat,omitempty"`
	BigPosterURL      string `json:"bigPosterUrl"`
	Age               string `json:"age"`
	OrganizerName     string `json:"organizerName"`
	// PromoterID is an arena-native event-bundle extension (migration 0113):
	// absent or null keeps the event's promoter as it is, "" removes the link
	// (the organization itself is the promoter), a UUID names one of the
	// organization's active promoters. The Bil24-format importer ignores it.
	PromoterID *string `json:"promoterId"`
	// ArenaSeriesID is an arena-native event-bundle extension (migration 0222,
	// source=arena only): absent keeps the event's tour as it is, null or ""
	// removes the link, a UUID links one of the organization's active tours
	// (422 import.invalid_series at /action/arenaSeriesId otherwise).
	ArenaSeriesID NullableString `json:"arenaSeriesId,omitzero"`
	// EmailNote is an arena-native event-bundle extension (EC-31, migration
	// 0161, source=arena only): the organizer's own text that the ticket and
	// session-change letters print under "About the event". Absent or null
	// keeps the stored text, "" removes it, a string is filtered by
	// richtext.Normalize with the letter-text profile (422
	// import.invalid_email_note when refused).
	EmailNote *string `json:"emailNote,omitempty"`
	// EmailNoteFormat (arena extension, spec 44) says how emailNote is
	// written: "text" (default, the old marks) or "art" (HTML).
	EmailNoteFormat string `json:"emailNoteFormat,omitempty"`
	// ArenaEventID (arena extension, source=arena only) addresses an existing
	// event of the organization by its arena UUID — what an event center
	// reads from GET /v1/organizations/{org_id}/events. It plays the role
	// actionId plays for a site that kept the compat id; a UUID that is not
	// an event of this organization answers 422 import.invalid_event.
	ArenaEventID string `json:"arenaEventId"`
}

// Name returns the best available display name for the event: the full name
// when present, otherwise the short one.
func (a ImportSessionAction) Name() string {
	if n := strings.TrimSpace(a.FullActionName); n != "" {
		return n
	}
	return strings.TrimSpace(a.ActionName)
}

// ImportSessionActionEvent is the Bil24 "actionEvent" (arena: session) block.
//
// Day and Time are LOCAL wall-clock values in the venue timezone, in the
// legacy Bil24 formats "DD.MM.YYYY" and "HH:MM". SellEndTime, by contrast,
// is a fully-qualified RFC3339 instant.
//
// EndTime and SellStartTime are the event-bundle additions (spec §3): EndTime
// is another local "HH:MM" wall-clock value (a value at or before Time means
// the session ends the NEXT day), SellStartTime another RFC3339 instant. Both
// are optional; without EndTime a new session gets the default length and an
// existing session of a source=arena bundle keeps the length it has.
//
// A bundle that addresses an existing session by ArenaSessionID may leave Day
// AND Time empty: the session then keeps its start and end (see KeepsTimes).
type ImportSessionActionEvent struct {
	ActionEventID int64  `json:"actionEventId"`
	Day           string `json:"day"`
	Time          string `json:"time"`
	EndTime       string `json:"endTime"`
	Currency      string `json:"currency"`
	SellEndTime   string `json:"sellEndTime"`
	SellStartTime string `json:"sellStartTime"`
	// DoorsOpenTime (arena extension, migration 0128) is the optional RFC3339
	// instant the venue opens its doors. Absent (nil) keeps the stored value,
	// "" clears it.
	DoorsOpenTime   *string `json:"doorsOpenTime"`
	ChargePercent   float64 `json:"chargePercent"`
	SeatingPlanID   int64   `json:"seatingPlanId"`
	SeatingPlanName string  `json:"seatingPlanName"`
	// ArenaSessionID (arena extension, source=arena only) addresses an
	// existing session of the organization by its arena UUID (as listed by
	// GET .../events/{event_id}/sessions). With it the top-level externalRef
	// may be omitted: the session keeps whatever idempotency key it was
	// created under. A UUID that is not a session of this organization
	// answers 422 import.invalid_session.
	ArenaSessionID string `json:"arenaSessionId"`
	// ArenaSeatingPlanVersionID (arena extension, source=arena only, task
	// S1b) is the seating plan version a NEW session is created from: a
	// version of a plan of this organization drawn for the session's venue.
	// The session gets every place of the plan — one seat per geometry seat,
	// the GA zones' places — and its categories are the plan's (see
	// ImportSessionCategory.PlanCategoryIndex). On an existing session it
	// must name the version the session already has (absent keeps it): a
	// bundle never re-binds a plan or touches places. Omitted from JSON when
	// empty, so a general-admission bundle reads exactly as before.
	ArenaSeatingPlanVersionID string `json:"arenaSeatingPlanVersionId,omitempty"`
	// ExternalSale (arena extension, source=arena only, migration 0221, spec
	// 63 §14.4) says a partner box office sells this session's tickets, as
	// ImportExternalSale. Absent keeps the session's sales mode, null puts it
	// back on sale on the platform, an object hands it to the partner (the
	// session then owns no categories). Kept raw so the three cases stay
	// apart; read it through ParseExternalSale. Omitted from JSON when absent.
	ExternalSale json.RawMessage `json:"externalSale,omitempty"`
}

// ImportExternalSale is the object form of actionEvent.externalSale. PriceFrom
// is in MAJOR currency units, like a category price; price and currency go
// together or not at all.
type ImportExternalSale struct {
	URL        string   `json:"url"`
	SellerName string   `json:"sellerName"`
	PriceFrom  *float64 `json:"priceFrom"`
	Currency   string   `json:"currency"`
}

// ExternalSaleKind tells the three states of actionEvent.externalSale apart.
type ExternalSaleKind int

// The states of actionEvent.externalSale.
const (
	// ExternalSaleAbsent: the key is missing, the session's mode is kept.
	ExternalSaleAbsent ExternalSaleKind = iota
	// ExternalSaleNull: null, the session goes back to sales on the platform.
	ExternalSaleNull
	// ExternalSaleObject: an object, the session is sold by a partner.
	ExternalSaleObject
)

// ParseExternalSale reads actionEvent.externalSale. A value that is neither
// null nor an object is an error. The fields are returned as sent; the rules
// (https, no IP, name length, price/currency pair) are extsale's.
func (e ImportSessionActionEvent) ParseExternalSale() (ExternalSaleKind, ImportExternalSale, error) {
	raw := bytes.TrimSpace(e.ExternalSale)
	if len(raw) == 0 {
		return ExternalSaleAbsent, ImportExternalSale{}, nil
	}
	if bytes.Equal(raw, []byte("null")) {
		return ExternalSaleNull, ImportExternalSale{}, nil
	}
	var s ImportExternalSale
	if err := json.Unmarshal(raw, &s); err != nil {
		return ExternalSaleAbsent, ImportExternalSale{}, fmt.Errorf("actionEvent.externalSale must be null or an object with url, sellerName, priceFrom and currency: %w", err)
	}
	return ExternalSaleObject, s, nil
}

// ImportSessionVenue is the Bil24 "venue" block. Timezone is an IANA zone
// name and is mandatory when the venue is not already known to arena.
type ImportSessionVenue struct {
	// ArenaVenueID (arena extension, source=arena only) picks one of the
	// organization's venues by its arena UUID — what an event center lists
	// from GET /v1/organizations/{org_id}/venues. It wins over venueId and
	// venueName and never edits the venue.
	ArenaVenueID string   `json:"arenaVenueId"`
	VenueID      int64    `json:"venueId"`
	VenueName    string   `json:"venueName"`
	Address      string   `json:"address"`
	CityID       int64    `json:"cityId"`
	CityName     string   `json:"cityName"`
	CountryID    int64    `json:"countryId"`
	CountryName  string   `json:"countryName"`
	Timezone     string   `json:"timezone"`
	GeoLat       *float64 `json:"geoLat"`
	// GeoLon keeps the Bil24 spelling ("Lon"); arena stores it in
	// venues.geo_lng.
	GeoLon *float64 `json:"geoLon"`
}

// ImportSessionCategory is one entry of the Bil24 "categoryList" — an arena
// ticket tier. Price is in the MAJOR currency unit (Bil24 sends floats on the
// wire); arena stores minor units, see PriceMinorUnits.
//
// SellStartTime, SellEndTime, NextCategoryIndex and PriceSchedule are
// arena-native event-bundle extensions (the site's event center); the
// Bil24-format importer ignores them.
type ImportSessionCategory struct {
	CategoryPriceID   int64   `json:"categoryPriceId"`
	CategoryPriceName string  `json:"categoryPriceName"`
	Price             float64 `json:"price"`
	Placement         bool    `json:"placement"`
	Availability      int32   `json:"availability"`
	// SellStartTime / SellEndTime are this category's own sale window
	// (RFC3339 instants); empty falls back to the session's
	// actionEvent.sellStartTime / sellEndTime.
	SellStartTime string `json:"sellStartTime"`
	SellEndTime   string `json:"sellEndTime"`
	// NextCategoryIndex chains this category to categoryList[index]: when
	// its sale window closes, its free places move there and that category
	// opens (migration 0112). nil keeps the stored link, -1 removes it.
	NextCategoryIndex *int `json:"nextCategoryIndex"`
	// SellLimit makes a chained category a quantity step (migration 0114): it
	// sells at most this many tickets, then its turn ends like a closed sale
	// window — whichever comes first. nil keeps the stored limit, 0 removes it.
	// Only a category that hands over to a next one (nextCategoryIndex) may
	// carry one.
	SellLimit *int32 `json:"sellLimit"`
	// PriceSchedule replaces the category's scheduled prices; nil keeps the
	// stored schedule, an empty list clears it.
	PriceSchedule *[]ImportPriceWindow `json:"priceSchedule"`
	// ArenaTierID (arena extension, source=arena only) addresses an existing
	// category of the addressed session by its arena UUID (as listed by
	// GET .../sessions/{session_id}/tiers), so a renamed category is updated
	// rather than created afresh. A UUID that is not a tier of that session
	// answers 422 import.invalid_category.
	ArenaTierID string `json:"arenaTierId"`
	// PlanCategoryIndex (arena extension, source=arena only, task S1b) is the
	// 1-based index of the seating-plan category this entry prices when the
	// bundle creates a session from actionEvent.arenaSeatingPlanVersionId.
	// Absent, the entry is matched to the plan category of the same name
	// (case- and space-insensitive; the plan's display-name override counts
	// too). Ignored on a session that already exists. Omitted from JSON when
	// nil.
	PlanCategoryIndex *int `json:"planCategoryIndex,omitempty"`
	// PlanExtra (arena extension, source=arena only) marks an entry of a
	// bundle that creates a session from a seating plan as an extra price
	// category, not a plan category: it is created with no places of its own
	// (Availability is ignored) and the organizer paints plan seats into it
	// afterwards. Ignored on a session that already exists.
	PlanExtra bool `json:"planExtra,omitempty"`
	// Color (arena extension, source=arena only) is the category's #rrggbb
	// colour on the seat map; empty keeps the stored one.
	Color string `json:"color,omitempty"`
	// IsAddon (arena extension, source=arena only, migration 0197) marks an
	// add-on category, sold only together with a main category ticket of
	// the same session: true sets it, false clears it, absent keeps it.
	IsAddon *bool `json:"isAddon,omitempty"`
	// Admits (arena extension, source=arena only, migration 0238) false
	// makes the category's tickets goods that do not admit (handed over by
	// the barcode); it needs IsAddon. true makes them admit again, absent
	// keeps the stored flag.
	Admits *bool `json:"admits,omitempty"`
}

// ImportPriceWindow is one scheduled price: Price (MAJOR units, like the
// category price) applies from ValidFrom until ValidTo (RFC3339; empty
// ValidTo = open-ended).
type ImportPriceWindow struct {
	ValidFrom string  `json:"validFrom"`
	ValidTo   string  `json:"validTo"`
	Price     float64 `json:"price"`
}

// ParseSellWindow returns the category's sale window, falling back to the
// session window for each end the category does not set, and refuses a
// window whose end is not after its start (ticket_tiers CHECK, 0019).
func (c ImportSessionCategory) ParseSellWindow(sessionStart, sessionEnd *time.Time) (*time.Time, *time.Time, error) {
	start, end := sessionStart, sessionEnd
	if raw := strings.TrimSpace(c.SellStartTime); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, nil, fmt.Errorf("sellStartTime %q: %w", raw, err)
		}
		u := t.UTC()
		start = &u
	}
	if raw := strings.TrimSpace(c.SellEndTime); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, nil, fmt.Errorf("sellEndTime %q: %w", raw, err)
		}
		u := t.UTC()
		end = &u
	}
	if start != nil && end != nil && !end.After(*start) {
		return nil, nil, fmt.Errorf("sale window ends (%s) before it starts (%s)",
			end.Format(time.RFC3339), start.Format(time.RFC3339))
	}
	return start, end, nil
}

// PriceMinorUnits converts the window's major-unit price to minor units.
func (w ImportPriceWindow) PriceMinorUnits() int64 { return money.Minor(w.Price) }

// PriceMinorUnits converts the wire float major-unit price into the integer
// minor units arena stores in ticket_tiers.price_amount, rounding half away
// from zero to avoid the 24.999999 → 2499 float artefact.
func (c ImportSessionCategory) PriceMinorUnits() int64 {
	return money.Minor(c.Price)
}

// ImportSessionSeatLocation is the sector / row / number triple of a seat.
type ImportSessionSeatLocation struct {
	Sector string `json:"sector"`
	Row    string `json:"row"`
	Number string `json:"number"`
}

// ImportSessionSeat is one entry of the Bil24 "seatList". It is decoded but
// not yet consumed by the general-admission import slice (feature #517);
// seat materialisation lands with the seating-plan slice (feature #518,
// spec §13.2 step 6).
type ImportSessionSeat struct {
	SeatID          int64                     `json:"seatId"`
	CategoryPriceID int64                     `json:"categoryPriceId"`
	Location        ImportSessionSeatLocation `json:"location"`
	Available       bool                      `json:"available"`
}

// ImportSessionRequest is the full §13.2 request body, extended by the
// event-bundle spec §3 with the top-level Source and ExternalRef fields.
//
// Source selects the identifier regime (see SourceBil24 / SourceArena) and is
// mandatory on the event-bundle route; the legacy /imports/bil24-session route
// pins it to bil24. ExternalRef is the caller's stable idempotency key for the
// session (mandatory for source=arena, optional for bil24), unique inside the
// organization — see migration 0099's session_external_refs.
type ImportSessionRequest struct {
	Source       string                   `json:"source"`
	ExternalRef  string                   `json:"externalRef"`
	Action       ImportSessionAction      `json:"action"`
	ActionEvent  ImportSessionActionEvent `json:"actionEvent"`
	Venue        ImportSessionVenue       `json:"venue"`
	CategoryList []ImportSessionCategory  `json:"categoryList"`
	SeatList     []ImportSessionSeat      `json:"seatList"`
	SVG          string                   `json:"svg"`
	Publish      bool                     `json:"publish"`
	// PublishUnset reports a body without publish (or with null), which is not
	// the same as publish:false: a session created in a published event goes on
	// sale with the event unless the caller says false. A request built in Go
	// says what Publish says.
	PublishUnset bool `json:"-"`
	// ChannelIDs names the organization's sales channels the event is
	// published into when Publish is true (arena extension, spec 28 §3.4).
	// A caller that is an organization API key bound to a channel publishes
	// into that channel as before, plus these; a human operator (JWT) — the
	// Telegram event-center bot — publishes only where it says. Empty keeps
	// the earlier behaviour: an API key without a channel warns, a user
	// publishes into no channel.
	ChannelIDs []string `json:"channelIds"`
	// ChangeMessage is the organizer's own text for the letter buyers get when
	// this bundle moves a session that already has paid tickets (arena
	// extension, up to 1000 characters of plain text, may be empty). Ignored
	// when nothing a buyer can see changes.
	ChangeMessage string `json:"changeMessage"`
}

// importSessionRequestJSON is ImportSessionRequest without its methods, with
// publish as it is in the JSON.
type importSessionRequestJSON struct {
	importSessionRequestFields
	Publish *bool `json:"publish,omitempty"`
}

type importSessionRequestFields ImportSessionRequest

// UnmarshalJSON reads the request and notes whether publish was there.
func (r *ImportSessionRequest) UnmarshalJSON(data []byte) error {
	in := importSessionRequestJSON{importSessionRequestFields: importSessionRequestFields(*r)}
	if err := json.Unmarshal(data, &in); err != nil {
		return err
	}
	*r = ImportSessionRequest(in.importSessionRequestFields)
	r.Publish, r.PublishUnset = in.Publish != nil && *in.Publish, in.Publish == nil
	return nil
}

// MarshalJSON leaves publish out when it was not given.
func (r ImportSessionRequest) MarshalJSON() ([]byte, error) {
	out := importSessionRequestJSON{importSessionRequestFields: importSessionRequestFields(r)}
	if r.Publish || !r.PublishUnset {
		out.Publish = &r.Publish
	}
	return json.Marshal(out)
}

// HasPlacement reports whether any category is a seated (placement) one.
// Used to select the session admission mode once seating support lands.
func (r ImportSessionRequest) HasPlacement() bool {
	for _, c := range r.CategoryList {
		if c.Placement {
			return true
		}
	}
	return false
}

// TotalAvailability sums the GA capacities declared across all categories.
func (r ImportSessionRequest) TotalAvailability() int32 {
	var total int32
	for _, c := range r.CategoryList {
		if c.Availability > 0 {
			total += c.Availability
		}
	}
	return total
}

// ValidateExternalIDs enforces spec §13.2 step 1: every Bil24 identifier
// carried by the payload must be a positive value strictly below
// ExternalIDCeiling. Optional ids (cityId, countryId, seatingPlanId) are
// only checked when non-zero. Returns an error wrapping
// ErrExternalIDOutOfRange naming the offending field.
func (r ImportSessionRequest) ValidateExternalIDs() error {
	if v := r.ExternalIDViolations(); len(v) > 0 {
		return v[0]
	}
	return nil
}

// IDViolation is one identifier of the payload that breaks its source's
// range rule. Field is the dotted name used in error messages
// ("categoryList[2].categoryPriceId"), Pointer the RFC 6901 JSON pointer of
// the same field ("/categoryList/2/categoryPriceId").
type IDViolation struct {
	Field   string
	Pointer string
	Value   int64
	err     error
}

// Error renders the violation exactly as ValidateExternalIDs and
// ValidateArenaIDs have always reported it.
func (v IDViolation) Error() string { return fmt.Sprintf("%s=%d: %v", v.Field, v.Value, v.err) }

// Unwrap exposes ErrExternalIDOutOfRange / ErrArenaIDOutOfRange.
func (v IDViolation) Unwrap() error { return v.err }

type idField struct {
	field, pointer string
	value          int64
}

// ExternalIDViolations lists EVERY identifier ValidateExternalIDs refuses, in
// the order it checks them; ValidateExternalIDs reports the first one. The
// event-bundle dry run reports them all.
func (r ImportSessionRequest) ExternalIDViolations() []IDViolation {
	var out []IDViolation
	required := []idField{
		{"action.actionId", "/action/actionId", r.Action.ActionID},
		{"actionEvent.actionEventId", "/actionEvent/actionEventId", r.ActionEvent.ActionEventID},
		{"venue.venueId", "/venue/venueId", r.Venue.VenueID},
	}
	for _, f := range required {
		if f.value <= 0 || f.value >= ExternalIDCeiling {
			out = append(out, IDViolation{f.field, f.pointer, f.value, ErrExternalIDOutOfRange})
		}
	}

	optional := []idField{
		{"venue.cityId", "/venue/cityId", r.Venue.CityID},
		{"venue.countryId", "/venue/countryId", r.Venue.CountryID},
		{"actionEvent.seatingPlanId", "/actionEvent/seatingPlanId", r.ActionEvent.SeatingPlanID},
	}
	for _, f := range optional {
		if f.value == 0 {
			continue
		}
		if f.value < 0 || f.value >= ExternalIDCeiling {
			out = append(out, IDViolation{f.field, f.pointer, f.value, ErrExternalIDOutOfRange})
		}
	}

	for i, c := range r.CategoryList {
		if c.CategoryPriceID <= 0 || c.CategoryPriceID >= ExternalIDCeiling {
			out = append(out, IDViolation{fmt.Sprintf("categoryList[%d].categoryPriceId", i),
				fmt.Sprintf("/categoryList/%d/categoryPriceId", i), c.CategoryPriceID, ErrExternalIDOutOfRange})
		}
	}
	// seatList seat ids are NOT range-checked here: Bil24 seat ids legitimately
	// exceed 1e9 (the spec example carries 2873098559) and they are stored in
	// session_seats.system_seat_id, not in the compat_ids mapping table.
	return out
}

// NormalizedExternalRef returns ExternalRef with surrounding whitespace
// removed — the form stored in session_external_refs and compared against.
func (r ImportSessionRequest) NormalizedExternalRef() string {
	return strings.TrimSpace(r.ExternalRef)
}

// ValidateArenaIDs enforces the event-bundle spec §3.1 identifier rules for
// source=arena: every compat id is OPTIONAL (zero means "mint one"), but a
// supplied id must be at or above ExternalIDCeiling, because arena only ever
// mints ids in that range. A smaller value means the caller pasted a Bil24 id
// into an arena bundle and would otherwise silently hijack a foreign mapping.
//
// seatList seat ids are ignored entirely: seating is not supported for
// source=arena in this wave (spec §1), and a stray seatList only earns a
// warning.
func (r ImportSessionRequest) ValidateArenaIDs() error {
	if v := r.ArenaIDViolations(); len(v) > 0 {
		return v[0]
	}
	return nil
}

// ArenaIDViolations lists EVERY identifier ValidateArenaIDs refuses, in the
// order it checks them; ValidateArenaIDs reports the first one.
func (r ImportSessionRequest) ArenaIDViolations() []IDViolation {
	var out []IDViolation
	fields := []idField{
		{"action.actionId", "/action/actionId", r.Action.ActionID},
		{"actionEvent.actionEventId", "/actionEvent/actionEventId", r.ActionEvent.ActionEventID},
		{"venue.venueId", "/venue/venueId", r.Venue.VenueID},
	}
	for _, f := range fields {
		if f.value == 0 {
			continue
		}
		if f.value < ExternalIDCeiling {
			out = append(out, IDViolation{f.field, f.pointer, f.value, ErrArenaIDOutOfRange})
		}
	}
	for i, c := range r.CategoryList {
		if c.CategoryPriceID == 0 {
			continue
		}
		if c.CategoryPriceID < ExternalIDCeiling {
			out = append(out, IDViolation{fmt.Sprintf("categoryList[%d].categoryPriceId", i),
				fmt.Sprintf("/categoryList/%d/categoryPriceId", i), c.CategoryPriceID, ErrArenaIDOutOfRange})
		}
	}
	return out
}

// KeepsTimes reports a source=arena bundle that leaves the start and end of
// the session it addresses as they are stored: ArenaSessionID is set, Day and
// Time are both empty. A bundle for a new session always needs Day.
func (e ImportSessionActionEvent) KeepsTimes() bool {
	return strings.TrimSpace(e.ArenaSessionID) != "" &&
		strings.TrimSpace(e.Day) == "" && strings.TrimSpace(e.Time) == ""
}

// ParseLocalStart converts the wire "DD.MM.YYYY" day and "HH:MM" time into an
// instant, interpreting them as wall-clock values in loc (the venue
// timezone). An empty time component defaults to midnight.
func (e ImportSessionActionEvent) ParseLocalStart(loc *time.Location) (time.Time, error) {
	day := strings.TrimSpace(e.Day)
	if day == "" {
		return time.Time{}, errors.New("actionEvent.day is required")
	}
	clock := strings.TrimSpace(e.Time)
	if clock == "" {
		clock = "00:00"
	}
	// allow:timeformat: legacy Bil24 wire formats, not RFC3339.
	t, err := time.ParseInLocation("02.01.2006 15:04", day+" "+clock, loc)
	if err != nil {
		return time.Time{}, fmt.Errorf("actionEvent day/time %q %q: %w", e.Day, e.Time, err)
	}
	return t, nil
}

// ParseSellEnd converts the RFC3339 sellEndTime into an instant. An empty
// value yields (nil, nil) — the sale window simply stays unbounded.
func (e ImportSessionActionEvent) ParseSellEnd() (*time.Time, error) {
	raw := strings.TrimSpace(e.SellEndTime)
	if raw == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, fmt.Errorf("actionEvent.sellEndTime %q: %w", raw, err)
	}
	utc := t.UTC()
	return &utc, nil
}

// ParseDoorsOpen reads doorsOpenTime: set=false when the key is absent,
// set=true with nil when it is "" (clear), set=true with the instant
// otherwise.
func (e ImportSessionActionEvent) ParseDoorsOpen() (doors *time.Time, set bool, err error) {
	if e.DoorsOpenTime == nil {
		return nil, false, nil
	}
	raw := strings.TrimSpace(*e.DoorsOpenTime)
	if raw == "" {
		return nil, true, nil
	}
	t, perr := time.Parse(time.RFC3339, raw)
	if perr != nil {
		return nil, true, fmt.Errorf("actionEvent.doorsOpenTime %q: %w", raw, perr)
	}
	utc := t.UTC()
	return &utc, true, nil
}

// ParseLocalEnd converts the optional "HH:MM" endTime into an instant, using
// the same local day as the start and the same venue timezone (event-bundle
// spec §3). An endTime at or before the start time belongs to the NEXT day —
// a concert that starts at 22:00 and ends at 01:00 is one session, not a
// negative-length one. An empty endTime yields (nil, nil): the caller then
// falls back to the import's default session duration.
//
// The day/time pair itself must already be valid; a parse failure here is
// reported against endTime alone so the caller can answer
// import.end_time_invalid.
func (e ImportSessionActionEvent) ParseLocalEnd(loc *time.Location) (*time.Time, error) {
	raw := strings.TrimSpace(e.EndTime)
	if raw == "" {
		return nil, nil
	}
	start, err := e.ParseLocalStart(loc)
	if err != nil {
		return nil, err
	}
	day := strings.TrimSpace(e.Day)
	// allow:timeformat: legacy Bil24 wire formats, not RFC3339.
	end, err := time.ParseInLocation("02.01.2006 15:04", day+" "+raw, loc)
	if err != nil {
		return nil, fmt.Errorf("actionEvent.endTime %q: %w", raw, err)
	}
	if !end.After(start) {
		// AddDate keeps the wall-clock hour across a DST boundary, which is
		// what "the next calendar day at HH:MM" means locally.
		end = end.AddDate(0, 0, 1)
	}
	utc := end.UTC()
	return &utc, nil
}

// ParseSellStart converts the optional RFC3339 sellStartTime into an instant.
// An empty value yields (nil, nil) — sales open immediately. When sellEndTime
// is also present the start must lie strictly before it, mirroring the
// ticket_tiers CHECK (sale_window_end > sale_window_start) from migration
// 0019: rejecting the payload here keeps the caller from meeting a raw 23514
// at COMMIT time.
func (e ImportSessionActionEvent) ParseSellStart() (*time.Time, error) {
	raw := strings.TrimSpace(e.SellStartTime)
	if raw == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, fmt.Errorf("actionEvent.sellStartTime %q: %w", raw, err)
	}
	end, err := e.ParseSellEnd()
	if err != nil {
		return nil, err
	}
	if end != nil && !t.UTC().Before(*end) {
		return nil, fmt.Errorf("actionEvent.sellStartTime %q must be before sellEndTime %q",
			raw, strings.TrimSpace(e.SellEndTime))
	}
	utc := t.UTC()
	return &utc, nil
}
