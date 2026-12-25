// import_exec.go carries the transactional half of the Bil24 session import
// (spec §13.2 steps 2-5 and 7-8): venue → event → session → ticket-tier upsert,
// the charge-percent note and the optional publish transition. Every function
// here runs inside the caller's transaction, so a failure at any step leaves
// the catalog exactly as it was.
package himports

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	catalogdomain "github.com/abhteam/arena_new/apps/backend/internal/domain/catalog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/citymatch"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/compatids"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/egress"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/geoslug"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/gaquota"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mediastore"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/richtext"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/sessionchange"
	venueplannotify "github.com/abhteam/arena_new/apps/backend/internal/platform/venueplan/notify"
)

// defaultSessionDuration is applied to end_at because the Bil24 payload never
// carries a duration and sessions.end_at is NOT NULL. Three hours covers the
// overwhelming majority of the imported repertoire; an operator can refine it
// afterwards through the normal session editor.
const defaultSessionDuration = 3 * time.Hour

// importPlan is everything the HTTP layer resolved before opening the
// transaction: it is deliberately free of *http.Request so the executor cannot
// reach back into transport concerns.
type importPlan struct {
	OrgID uuid.UUID
	// Source is the resolved identifier regime (bil24compat.SourceBil24 or
	// SourceArena); ExternalRef is the normalised idempotency key, empty when
	// the payload carried none (only possible for source=bil24).
	Source      string
	ExternalRef string
	Request     bil24compat.ImportSessionRequest
	// CategoriesDeferred is set for an arena bundle that addresses an existing
	// session (arenaSessionId), carries no categoryList and leaves
	// externalSale absent: whether that is allowed depends on the session (a
	// partner-sold one keeps its mode and needs none), so the check
	// import.categories_required runs once the session is known
	// (executeArenaImport) instead of in the pure validation.
	CategoriesDeferred bool
	// KeepTimes is set for an arena bundle that addresses an existing session
	// by arenaSessionId with neither a day nor a time: the session keeps its
	// stored start and end.
	KeepTimes bool
	Currency  string
	StartAt   time.Time
	// EndAt is the parsed actionEvent.endTime of a source=bil24 payload, nil
	// when it carried none — the session then gets defaultSessionDuration.
	EndAt *time.Time
	// SaleWindowStart is the parsed actionEvent.sellStartTime, nil when the
	// payload carried none (sales open immediately).
	SaleWindowStart *time.Time
	SaleWindowEnd   *time.Time
	PosterMediaID   *uuid.UUID
	Timezone        string
	// ChannelIDs are the request's channelIds, already checked to be sales
	// channels of OrgID (import.invalid_channel otherwise).
	ChannelIDs []uuid.UUID
	// Mode is the import mode: a dry run executes the same steps inside a
	// transaction that is rolled back, and skips every step whose effect
	// would outlive it (dry_run.go).
	Mode importMode
	// SmartPriceWrite marks the import a smart price write (smart_price.go):
	// it changes preset prices on purpose, so it never ends a preset.
	SmartPriceWrite bool
}

// importResult is the identifier set the response is built from.
type importResult struct {
	EventID   uuid.UUID
	SessionID uuid.UUID
	TierIDs   map[string]uuid.UUID
	Created   bool
	// Seating is the zero value for a general-admission import (no svg in
	// the payload): seating_plan_version_id:null, seats_materialized:0.
	Seating seatingOutcome
	// CompatIDs is the compat-mapping view of the same graph (event-bundle
	// spec §4) — minted for source=arena, echoed for source=bil24.
	CompatIDs ImportCompatIDs
	// PublishedNow reports whether THIS call transitioned the event to
	// 'published' (applyPublish's bool return) — false when publish:true was
	// a no-op (already published) or was skipped with a warning. handleImport
	// uses it, after tx.Commit succeeds, to decide whether to fire the
	// catalog-change outbox notification exactly once per real transition.
	PublishedNow bool
	// Publication is the first channel binding the import performed (feature
	// #536), nil when there was none; Publications lists every one of them
	// (an API key's own channel, then the request's channelIds).
	Publication  *ImportPublication
	Publications []ImportPublication
}

// executeImport runs spec §13.2 steps 2-5 and 7-8 inside tx.
//
// Created reports whether the SESSION was created (not the event): idempotency
// of this endpoint is defined on actionEvent.actionEventId, so a second import
// of a new session under a known event still answers created:true.
func (h *Handler) executeImport(ctx context.Context, q *gen.Queries, tx pgx.Tx, plan importPlan, warnings *warningSink) (importResult, error) {
	venueID, err := h.resolveVenue(ctx, q, tx, plan, warnings)
	if err != nil {
		return importResult{}, err
	}
	eventID, err := h.resolveEvent(ctx, q, tx, plan)
	if err != nil {
		return importResult{}, err
	}
	sessionID, created, err := h.resolveSession(ctx, q, tx, plan, eventID, venueID, warnings)
	if err != nil {
		return importResult{}, err
	}
	tierIDs, orderedTiers, cats, err := h.upsertTiers(ctx, q, tx, plan, sessionID)
	if err != nil {
		return importResult{}, err
	}

	// Plan 08_architecture/23 step 7: a category OWNS its places, so a
	// freshly imported session only sells once they exist. A package with
	// an svg gets them from importSeating below (under the plan's own
	// `ga|c<index>` keys) — minting a second set here would double the
	// capacity — so this call then only runs the closing sweep.
	if err := syncImportedCategoryQuotas(
		ctx, q, sessionID, cats, trimSpace(plan.Request.SVG) == "", false, nil, warnings,
	); err != nil {
		return importResult{}, err
	}

	// Step 6 — seating plan, version, binding and seat materialization. A
	// payload without an svg block leaves the session general-admission.
	seatingOut, err := h.importSeating(ctx, q, plan, eventID, sessionID, venueID, tierIDs, warnings)
	if err != nil {
		return importResult{}, err
	}

	// The inventory ledger is what every hold path checks before it touches a
	// seat, and no row means "no capacity" — an imported session that never got
	// one cannot sell a single ticket. Seeding it is deferred until here because
	// the seated path is what settles the final capacity_total (a hybrid session
	// ends up with seated + standing, not the raw payload availability).
	if err := h.syncInventoryLedger(ctx, q, eventID, sessionID); err != nil {
		return importResult{}, err
	}

	// Step 7 — the sales channel is NEVER modified by an import. A declared
	// chargePercent is surfaced as a warning so the operator can reconcile it
	// deliberately.
	if plan.Request.ActionEvent.ChargePercent > 0 {
		warnings.add(WarnChargePercentMismatch, fmt.Sprintf(
			"actionEvent.chargePercent=%.2f was not applied; channel fee_percent is never changed by an import",
			plan.Request.ActionEvent.ChargePercent))
	}

	var publishedNow bool
	if plan.Request.Publish {
		publishedNow, err = h.applyPublish(ctx, q, plan, eventID, sessionID, warnings)
		if err != nil {
			return importResult{}, err
		}
	}

	// Still inside the transaction: the site's own key publishes the event into
	// its channel, so the webhook subscriber exists before handleImport fires
	// the post-commit v1.event.published notification (feature #536).
	publications, err := h.ensureChannelPublication(ctx, q, plan, eventID, venueID, warnings)
	if err != nil {
		return importResult{}, err
	}

	// The compat ids are read back rather than echoed from the payload: after
	// registerExternal every id in the mapping IS the payload's, and reading
	// it makes the response provably consistent with what GET_ALL_ACTIONS
	// will later report. A dry run mints none: the sequence would move for
	// rows that are rolled back.
	var compat ImportCompatIDs
	if !plan.Mode.DryRun {
		compat, err = ensureCompatIDs(ctx, tx, eventID, sessionID, venueID, orderedTiers)
		if err != nil {
			return importResult{}, err
		}
	}

	return importResult{
		EventID:      eventID,
		SessionID:    sessionID,
		TierIDs:      tierIDs,
		Created:      created,
		Seating:      seatingOut,
		CompatIDs:    compat,
		PublishedNow: publishedNow,
		Publication:  firstPublication(publications),
		Publications: publications,
	}, nil
}

// ensureCompatIDs reads (minting on first sight) the compatibility identifiers
// of the imported graph — the compat_ids block of the response, event-bundle
// spec §4. tierIDs must be positionally aligned with the request's
// categoryList, which is what the response contract promises.
func ensureCompatIDs(ctx context.Context, tx pgx.Tx, eventID, sessionID, venueID uuid.UUID, tierIDs []uuid.UUID) (ImportCompatIDs, error) {
	out := ImportCompatIDs{CategoryPriceIDs: make([]int64, 0, len(tierIDs))}

	pairs := []struct {
		kind   compatids.Kind
		id     uuid.UUID
		target *int64
	}{
		{compatids.KindAction, eventID, &out.ActionID},
		{compatids.KindActionEvent, sessionID, &out.ActionEventID},
		{compatids.KindVenue, venueID, &out.VenueID},
	}
	for _, p := range pairs {
		systemID, err := compatids.Ensure(ctx, tx, p.kind, p.id)
		if err != nil {
			return ImportCompatIDs{}, fmt.Errorf("compat id for %s %s: %w", p.kind, p.id, err)
		}
		*p.target = systemID
	}

	// EnsureMany deduplicates, so the read-back is by platform id rather than
	// by position — a categoryList that mentions the same tier twice still
	// gets the same id in both slots.
	minted, err := compatids.EnsureMany(ctx, tx, compatids.KindCategoryPrice, tierIDs)
	if err != nil {
		return ImportCompatIDs{}, fmt.Errorf("compat ids for ticket tiers: %w", err)
	}
	for _, tierID := range tierIDs {
		out.CategoryPriceIDs = append(out.CategoryPriceIDs, minted[tierID])
	}

	// The quantities the site should now show are arena's, not the ones it
	// asked for: a refused reduction keeps the previous quantity (F-56).
	stats, err := gaquota.SessionStats(ctx, gen.New(tx), sessionID)
	if err != nil {
		return ImportCompatIDs{}, fmt.Errorf("category quantities: %w", err)
	}
	out.CategoryQuantities = make([]*int32, 0, len(tierIDs))
	for _, tierID := range tierIDs {
		var q *int32
		if st, ok := stats[tierID]; ok {
			n := st.Quantity
			q = &n
		}
		out.CategoryQuantities = append(out.CategoryQuantities, q)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Step 2 — venue
// ─────────────────────────────────────────────────────────────────────────────

// resolveVenue finds the venue by its Bil24 external id or creates it with the
// geography the payload carries. The timezone was already validated by the HTTP
// layer (plan.Timezone is a loadable IANA zone).
func (h *Handler) resolveVenue(ctx context.Context, q *gen.Queries, tx pgx.Tx, plan importPlan, warnings *warningSink) (uuid.UUID, error) {
	v := plan.Request.Venue
	ext := externalIDString(v.VenueID)

	cityID, country, err := h.resolveGeography(ctx, q, tx, plan, warnings)
	if err != nil {
		return uuid.Nil, err
	}
	address := optString(v.Address)

	existing, found, err := findBil24Venue(ctx, q, plan)
	if err != nil {
		return uuid.Nil, err
	}
	if found {
		if err := q.UpdateImportedVenueGeography(ctx, existing.ID, cityID, address, "", v.GeoLat, v.GeoLon, country); err != nil {
			return uuid.Nil, fmt.Errorf("update venue geography: %w", err)
		}
		if err := registerExternal(ctx, tx, compatids.KindVenue, existing.ID, v.VenueID); err != nil {
			return uuid.Nil, err
		}
		return existing.ID, nil
	}

	name := trimSpace(v.VenueName)
	if name == "" {
		name = "Bil24 venue " + ext
	}
	created, err := q.InsertImportedVenue(ctx, plan.OrgID, cityID, name, address, plan.Timezone, v.GeoLat, v.GeoLon, country, ext)
	if err != nil {
		return uuid.Nil, fmt.Errorf("insert venue: %w", err)
	}
	if err := registerExternal(ctx, tx, compatids.KindVenue, created.ID, v.VenueID); err != nil {
		return uuid.Nil, err
	}
	if !plan.Mode.DryRun {
		if err := venueplannotify.EnqueueVenueCreated(ctx, tx, created.ID); err != nil {
			return uuid.Nil, err
		}
	}
	return created.ID, nil
}

// findBil24Venue finds the venue the payload's venue.venueId was imported as,
// refusing one another organization owns. found is false for a new venue.
func findBil24Venue(ctx context.Context, q *gen.Queries, plan importPlan) (gen.VenueRow, bool, error) {
	ext := externalIDString(plan.Request.Venue.VenueID)
	existing, err := q.GetVenueByBil24ExternalID(ctx, ext)
	switch {
	case err == nil:
		if existing.OrgID != plan.OrgID {
			return gen.VenueRow{}, false, failImportAt(http.StatusConflict, "import.venue_owned_by_other_org", "/venue/venueId",
				"venue "+ext+" is already imported into a different organization")
		}
		return existing, true, nil
	case errors.Is(err, pgx.ErrNoRows):
		return gen.VenueRow{}, false, nil
	default:
		return gen.VenueRow{}, false, fmt.Errorf("lookup venue by external id: %w", err)
	}
}

// resolveGeography maps venue.countryName / venue.cityName onto arena's geo
// tables. Both are best-effort: arena's countries table needs ISO codes and a
// currency that the Bil24 payload simply does not carry, so an unknown country
// is reported as a warning and the venue is stored without a city instead of
// failing the whole import.
//
// The error return is reserved for failures that already poisoned the
// transaction (a write that Postgres refused); everything the import can
// survive is still reported through warnings.
func (h *Handler) resolveGeography(ctx context.Context, q *gen.Queries, tx pgx.Tx, plan importPlan, warnings *warningSink) (*uuid.UUID, *string, error) {
	v := plan.Request.Venue

	countryRow, ok := h.lookupCountry(ctx, q, v.CountryName)
	if !ok {
		if trimSpace(v.CountryName) != "" {
			warnings.add(WarnCountryUnresolved,
				"country \""+trimSpace(v.CountryName)+"\" is not known to arena; the venue was stored without country and city")
		}
		return nil, nil, nil
	}
	if v.CountryID > 0 {
		// A failed registration must not sink the import: the mapping is only
		// needed by the outbound Bil24 gateway, not by the catalog itself.
		if err := registerExternal(ctx, tx, compatids.KindCountry, countryRow.ID, v.CountryID); err != nil {
			h.logger.Warn("import: country compat id not registered", "error", err.Error())
		}
	}
	iso2 := strings.ToUpper(countryRow.Iso2)

	citySlug := slugify(v.CityName)
	if citySlug == "" {
		return nil, &iso2, nil
	}
	// The city is looked for in the country by slug, by any stored name in any
	// locale and by the same place ("Praha" finds "Prague") before a row is
	// inserted: a slug-only lookup made a second Prague.
	var city gen.CityRow
	found, hit, err := citymatch.FindInCountry(ctx, tx, countryRow.ID, iso2, v.CityName)
	if err == nil && hit {
		city, err = q.GetCityBySlug(ctx, found.Slug)
	} else if err == nil {
		city, err = q.GetCityBySlug(ctx, citySlug)
		if errors.Is(err, pgx.ErrNoRows) {
			city, err = q.InsertCity(ctx, countryRow.ID, citySlug)
		}
	}
	if err != nil {
		warnings.add(WarnCityUnresolved,
			"city \""+trimSpace(v.CityName)+"\" could not be resolved: "+err.Error())
		return nil, &iso2, nil
	}
	if v.CityID > 0 {
		if err := registerExternal(ctx, tx, compatids.KindCity, city.ID, v.CityID); err != nil {
			h.logger.Warn("import: city compat id not registered", "error", err.Error())
		}
	}
	// cities carry no name column — the display name lives in i18n_text, and
	// without it every reader falls back to the lowercase slug (feature #537).
	if err := h.ensureCityNameTranslations(ctx, q, plan, city.Slug, v.CityName); err != nil {
		return nil, nil, err
	}
	cityID := city.ID
	return &cityID, &iso2, nil
}

// lookupCountry resolves a Bil24 countryName against arena's countries table,
// accepting either a bare ISO-3166-1 alpha-2 code or a name that slugifies to
// a known country slug.
func (h *Handler) lookupCountry(ctx context.Context, q *gen.Queries, name string) (gen.CountryRow, bool) {
	raw := trimSpace(name)
	if raw == "" {
		return gen.CountryRow{}, false
	}
	if len(raw) == 2 {
		if row, err := q.GetCountryByISO2(ctx, strings.ToUpper(raw)); err == nil {
			return row, true
		}
	}
	slug := slugify(raw)
	if slug == "" {
		return gen.CountryRow{}, false
	}
	if row, err := q.GetCountryBySlug(ctx, slug); err == nil {
		return row, true
	}
	return gen.CountryRow{}, false
}

// ─────────────────────────────────────────────────────────────────────────────
// Step 3 — event
// ─────────────────────────────────────────────────────────────────────────────

// resolveEvent finds the arena event behind action.actionId, creating it when
// this is the first import of the action. The compat mapping is authoritative;
// events.external_bil24_id is the human-readable mirror kept in sync with it.
func (h *Handler) resolveEvent(ctx context.Context, q *gen.Queries, tx pgx.Tx, plan importPlan) (uuid.UUID, error) {
	a := plan.Request.Action
	ext := externalIDString(a.ActionID)

	desc, err := importDescription(plan.Source, a)
	if err != nil {
		return uuid.Nil, err
	}
	eventID, err := findBil24Event(ctx, q, tx, plan)
	if err != nil {
		return uuid.Nil, err
	}
	if eventID != uuid.Nil {
		// Sessions first, then the events row: the order of publishing and of
		// every sale.
		if err := q.LockEventSessions(ctx, eventID); err != nil {
			return uuid.Nil, fmt.Errorf("lock the sessions of event %s: %w", eventID, err)
		}
	}
	if eventID == uuid.Nil {
		created, insErr := q.InsertEvent(ctx, plan.OrgID, a.Name(), desc, "draft", "public", nil, richtext.FormatART)
		if insErr != nil {
			return uuid.Nil, fmt.Errorf("insert event: %w", insErr)
		}
		eventID = created.ID
		if err := q.SetEventBil24ExternalID(ctx, eventID, plan.OrgID, ext); err != nil {
			return uuid.Nil, fmt.Errorf("stamp event external id: %w", err)
		}
		if err := assignEventSlug(ctx, q, plan.OrgID, eventID, a.Name()); err != nil {
			return uuid.Nil, err
		}
	}

	if err := upgradeEventDescriptions(ctx, q, plan.OrgID, eventID, desc); err != nil {
		return uuid.Nil, err
	}
	if err := q.SetEventImportMetadata(ctx, eventID, plan.OrgID, a.Name(), desc, optString(a.Age), richtext.FormatART); err != nil {
		return uuid.Nil, fmt.Errorf("update event metadata: %w", err)
	}
	if plan.PosterMediaID != nil {
		if err := q.SetEventPosterMediaID(ctx, eventID, plan.OrgID, plan.PosterMediaID); err != nil {
			return uuid.Nil, fmt.Errorf("attach event poster: %w", err)
		}
	}
	if err := registerExternal(ctx, tx, compatids.KindAction, eventID, a.ActionID); err != nil {
		return uuid.Nil, err
	}
	return eventID, nil
}

// findBil24Event finds the event behind action.actionId (the compat mapping
// first, then the events.external_bil24_id mirror), refusing one another
// organization owns. uuid.Nil means the import creates it.
func findBil24Event(ctx context.Context, q *gen.Queries, tx pgx.Tx, plan importPlan) (uuid.UUID, error) {
	a := plan.Request.Action
	ext := externalIDString(a.ActionID)

	eventID, err := compatids.Resolve(ctx, tx, compatids.KindAction, a.ActionID)
	if err != nil && !errors.Is(err, compatids.ErrNotFound) {
		return uuid.Nil, fmt.Errorf("resolve action compat id: %w", err)
	}
	if errors.Is(err, compatids.ErrNotFound) {
		row, lookupErr := q.GetEventByBil24ExternalID(ctx, ext)
		switch {
		case lookupErr == nil:
			eventID = row.ID
		case !errors.Is(lookupErr, pgx.ErrNoRows):
			return uuid.Nil, fmt.Errorf("lookup event by external id: %w", lookupErr)
		}
	}
	if eventID == uuid.Nil {
		return uuid.Nil, nil
	}
	existing, getErr := q.GetEventRaw(ctx, eventID)
	if getErr != nil {
		return uuid.Nil, fmt.Errorf("read event %s: %w", eventID, getErr)
	}
	if existing.OrgID != plan.OrgID {
		return uuid.Nil, failImportAt(http.StatusConflict, "import.event_owned_by_other_org", "/action/actionId",
			"action "+ext+" is already imported into a different organization")
	}
	return eventID, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Step 4 — session
// ─────────────────────────────────────────────────────────────────────────────

// resolveSession upserts the session behind actionEvent.actionEventId. It also
// enforces spec §13.2 step 10: a session that already sold tickets keeps its
// currency, and one whose event moved to another organization is a conflict.
func (h *Handler) resolveSession(
	ctx context.Context,
	q *gen.Queries,
	tx pgx.Tx,
	plan importPlan,
	eventID, venueID uuid.UUID,
	warnings *warningSink,
) (uuid.UUID, bool, error) {
	ae := plan.Request.ActionEvent
	endAt := plan.StartAt.Add(defaultSessionDuration)
	capacity := plan.Request.TotalAvailability()

	sessionID, sctx, err := findBil24Session(ctx, q, tx, plan)
	if err != nil {
		return uuid.Nil, false, err
	}

	if sessionID == uuid.Nil {
		if capacity <= 0 {
			return uuid.Nil, false, errCapacityRequired()
		}
		status := "draft"
		if plan.Request.Publish {
			status = "scheduled"
		}
		created, insErr := q.InsertSession(ctx, eventID, venueID, plan.StartAt, endAt, capacity, nil, status, nil, plan.Currency, "override")
		if insErr != nil {
			return uuid.Nil, false, fmt.Errorf("insert session: %w", insErr)
		}
		if stErr := applyImportSaleTimes(ctx, q, plan, created.ID, eventID, plan.StartAt); stErr != nil {
			return uuid.Nil, false, stErr
		}
		if regErr := registerExternal(ctx, tx, compatids.KindActionEvent, created.ID, ae.ActionEventID); regErr != nil {
			return uuid.Nil, false, regErr
		}
		return created.ID, true, nil
	}

	// Currency is immutable once money changed hands (spec §13.2 step 10).
	currency := plan.Currency
	if currency != sctx.Currency {
		sold, countErr := q.CountTicketsBySession(ctx, sessionID)
		if countErr != nil {
			return uuid.Nil, false, fmt.Errorf("count tickets: %w", countErr)
		}
		if sold > 0 {
			warnings.add(WarnCurrencyLocked,
				"payload currency "+currency+" ignored; session keeps "+sctx.Currency+" because it already has tickets")
			currency = sctx.Currency
		}
	}

	var capacityPtr *int32
	if capacity > 0 {
		capacityPtr = &capacity
	}
	status := ""
	if plan.Request.Publish && sctx.Status == "draft" {
		status = "scheduled"
	}
	// resolveEvent locked it with the other sessions of its event.
	before, err := sessionchange.Load(ctx, tx, sessionID, sctx.EventID != eventID)
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("lock session: %w", err)
	}
	if _, err := q.UpdateSession(ctx, sessionID, sctx.EventID, &venueID, &plan.StartAt, &endAt, capacityPtr, nil, status, nil, changedCurrency(currency, sctx.Currency), "override"); err != nil {
		return uuid.Nil, false, fmt.Errorf("update session: %w", err)
	}
	if err := applyImportSaleTimes(ctx, q, plan, sessionID, sctx.EventID, plan.StartAt); err != nil {
		return uuid.Nil, false, err
	}
	if err := applySessionChange(ctx, tx, plan, before); err != nil {
		return uuid.Nil, false, err
	}
	return sessionID, false, nil
}

// findBil24Session finds the session behind actionEvent.actionEventId,
// refusing a mapping whose session was deleted or belongs to another
// organization. uuid.Nil means the import creates it.
func findBil24Session(ctx context.Context, q *gen.Queries, tx pgx.Tx, plan importPlan) (uuid.UUID, gen.SessionImportContextRow, error) {
	ae := plan.Request.ActionEvent
	sessionID, err := compatids.Resolve(ctx, tx, compatids.KindActionEvent, ae.ActionEventID)
	if errors.Is(err, compatids.ErrNotFound) {
		return uuid.Nil, gen.SessionImportContextRow{}, nil
	}
	if err != nil {
		return uuid.Nil, gen.SessionImportContextRow{}, fmt.Errorf("resolve action event compat id: %w", err)
	}
	sctx, err := q.GetSessionImportContext(ctx, sessionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// The mapping outlived the session (soft-deleted catalog row). The
			// operator must clean that up; silently minting a second session
			// under the same Bil24 id would break idempotency for good.
			return uuid.Nil, sctx, failImportAt(http.StatusConflict, "import.session_deleted", "/actionEvent/actionEventId",
				"actionEvent "+externalIDString(ae.ActionEventID)+" maps to a deleted arena session")
		}
		return uuid.Nil, sctx, fmt.Errorf("read session %s: %w", sessionID, err)
	}
	if sctx.OrgID != plan.OrgID {
		return uuid.Nil, sctx, failImportAt(http.StatusConflict, "import.session_owned_by_other_org", "/actionEvent/actionEventId",
			"actionEvent "+externalIDString(ae.ActionEventID)+" is already imported into a different organization")
	}
	return sessionID, sctx, nil
}

// errCapacityRequired refuses a NEW general-admission session whose
// categories declare no place at all.
func errCapacityRequired() error {
	return failImportAt(http.StatusUnprocessableEntity, "import.capacity_required", "/categoryList",
		"categoryList must declare a positive total availability for a new general-admission session")
}

// syncInventoryLedger brings the session-level inventory_ledger row (tier_id IS
// NULL) in line with the session's settled capacity_total, creating it on the
// first import. It mirrors what hcatalog's session-create does for a
// hand-authored session; without it hcheckout's ReserveCapacity finds no row,
// reports pgx.ErrNoRows, and every hold on an imported session is refused as
// "sold out".
//
// A capacity the session already committed (held + sold) is never undercut:
// UpdateCapacityTotal refuses such a shrink with ErrNoRows, which is treated as
// a no-op here rather than as an import failure — the import must not be able
// to invalidate outstanding holds.
func (h *Handler) syncInventoryLedger(ctx context.Context, q *gen.Queries, eventID, sessionID uuid.UUID) error {
	// Plan 08_architecture/23: once the session has places, THEY are the
	// capacity — seats plus the places the categories own — and the quota
	// mechanism owns both sessions.capacity_total and the ledger row. The
	// payload-derived branch below only survives for a session that has no
	// place at all (a category-less import).
	places, err := q.CountSessionPlaces(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("count session places: %w", err)
	}
	if places > 0 {
		if err := gaquota.Recompute(ctx, q, sessionID); err != nil {
			return fmt.Errorf("recompute session capacity: %w", err)
		}
		return nil
	}

	sess, err := q.GetSessionByID(ctx, sessionID, eventID)
	if err != nil {
		return fmt.Errorf("read session for inventory ledger: %w", err)
	}
	capacity := sess.CapacityTotal
	if sess.CapacityOverride != nil {
		capacity = *sess.CapacityOverride
	}

	if _, err := q.GetInventoryLedger(ctx, sessionID, nil); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read inventory ledger: %w", err)
		}
		if _, insErr := q.InsertInventoryLedger(ctx, sessionID, nil, &capacity); insErr != nil {
			return fmt.Errorf("create inventory ledger: %w", insErr)
		}
		return nil
	}
	if _, err := q.UpdateCapacityTotal(ctx, sessionID, nil, &capacity); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("update inventory ledger capacity: %w", err)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Step 5 — ticket tiers
// ─────────────────────────────────────────────────────────────────────────────

// upsertTiers maps every categoryList entry onto a ticket tier, keyed by
// categoryPriceId through the compat mapping. The returned map is what the
// response's tier_ids object is built from, so its keys are the DECIMAL STRING
// form of the Bil24 categoryPriceId.
//
// The second return value is the same tier ids in categoryList ORDER, which is
// what compat_ids.category_price_ids is built from (event-bundle spec §4).
func (h *Handler) upsertTiers(ctx context.Context, q *gen.Queries, tx pgx.Tx, plan importPlan, sessionID uuid.UUID) (map[string]uuid.UUID, []uuid.UUID, []importedCategory, error) {
	out := make(map[string]uuid.UUID, len(plan.Request.CategoryList))
	ordered := make([]uuid.UUID, 0, len(plan.Request.CategoryList))
	cats := make([]importedCategory, 0, len(plan.Request.CategoryList))

	for i, c := range plan.Request.CategoryList {
		name := trimSpace(c.CategoryPriceName)
		if name == "" {
			name = "Category " + externalIDString(c.CategoryPriceID)
		}
		price := c.PriceMinorUnits()
		if err := checkCategoryPrice(i, price); err != nil {
			return nil, nil, nil, err
		}
		mode := "fixed"
		if price == 0 {
			mode = "free"
		}
		var capacity *int32
		if c.Availability > 0 {
			cap32 := c.Availability
			capacity = &cap32
		}
		sortOrder := int32(i) //nolint:gosec // categoryList length is bounded by the request body cap

		tierID, err := compatids.Resolve(ctx, tx, compatids.KindCategoryPrice, c.CategoryPriceID)
		if err != nil && !errors.Is(err, compatids.ErrNotFound) {
			return nil, nil, nil, fmt.Errorf("resolve category compat id: %w", err)
		}

		if errors.Is(err, compatids.ErrNotFound) {
			row, insErr := q.InsertTicketTier(ctx, sessionID, name, mode, price, plan.Currency, nil, nil, capacity, plan.SaleWindowStart, plan.SaleWindowEnd, sortOrder)
			if insErr != nil {
				return nil, nil, nil, fmt.Errorf("insert ticket tier: %w", insErr)
			}
			if regErr := registerExternal(ctx, tx, compatids.KindCategoryPrice, row.ID, c.CategoryPriceID); regErr != nil {
				return nil, nil, nil, regErr
			}
			out[externalIDString(c.CategoryPriceID)] = row.ID
			ordered = append(ordered, row.ID)
			cats = append(cats, importedCategory{TierID: row.ID, Availability: c.Availability, Created: true})
			continue
		}

		// capacity is deliberately NOT passed on the UPDATE: on a repeat
		// import the quantity is arena's, and the package's availability is
		// only the source system's remainder (plan 08_architecture/23
		// decision 7). Price, sale window and sort order do keep updating.
		updated, updErr := q.UpdateTicketTier(ctx, tierID, sessionID, name, mode, &price, plan.Currency, nil, nil, nil, plan.SaleWindowStart, plan.SaleWindowEnd, &sortOrder)
		if errors.Is(updErr, pgx.ErrNoRows) {
			// The mapping points at a tier of ANOTHER session — the Bil24
			// category id was reused across action events. Re-pointing the
			// mapping would corrupt the other session's outbound ids, so this
			// is a conflict the operator has to resolve upstream.
			return nil, nil, nil, failImportAt(http.StatusConflict, "import.category_bound_elsewhere",
				fmt.Sprintf("/categoryList/%d/categoryPriceId", i),
				"categoryPriceId "+externalIDString(c.CategoryPriceID)+" is already bound to a ticket tier of a different session")
		}
		if updErr != nil {
			return nil, nil, nil, fmt.Errorf("update ticket tier: %w", updErr)
		}
		out[externalIDString(c.CategoryPriceID)] = updated.ID
		ordered = append(ordered, updated.ID)
		cats = append(cats, importedCategory{TierID: updated.ID, Availability: c.Availability})
	}
	return out, ordered, cats, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Step 8 — publish
// ─────────────────────────────────────────────────────────────────────────────

// applyPublish moves the event to 'published' when the standard publish gate
// (AB-42: at least one session, every session priced) allows it. A refusal is
// a warning, never a failure — the catalog rows imported successfully and the
// operator can publish manually after fixing the cause.
//
// The returned bool reports whether this call actually performed the
// 'published' transition (as opposed to it being a no-op because the event
// was already published, or skipped with a warning): the caller uses it to
// decide whether to fire the catalog-change outbox notification AFTER the
// enclosing transaction commits — see handleImport in bil24_session.go for
// why that firing must not happen from inside applyPublish itself.
func (h *Handler) applyPublish(ctx context.Context, q *gen.Queries, plan importPlan, eventID, sessionID uuid.UUID, warnings *warningSink) (bool, error) {
	event, err := q.GetEventRaw(ctx, eventID)
	if err != nil {
		return false, fmt.Errorf("read event before publish: %w", err)
	}
	if event.Status == "published" {
		return false, nil
	}
	if !catalogdomain.IsValidEventTransition(event.Status, "published") {
		warnings.add(WarnPublishSkipped,
			"publish requested but the event cannot move from "+event.Status+" to published")
		return false, nil
	}

	sessions, err := q.ListSessionsByEvent(ctx, eventID)
	if err != nil {
		return false, fmt.Errorf("list sessions before publish: %w", err)
	}
	for _, s := range sessions {
		tiers, tErr := q.ListTicketTiersBySession(ctx, s.ID)
		if tErr != nil {
			return false, fmt.Errorf("list tiers before publish: %w", tErr)
		}
		if len(tiers) == 0 {
			warnings.add(WarnPublishSkipped,
				"publish requested but session "+s.ID.String()+" has no ticket tier")
			return false, nil
		}
	}

	// A dry run stops at the gate: it reports the gate's warnings, never the
	// transition itself.
	if plan.Mode.DryRun {
		return false, nil
	}
	if _, err := q.UpdateEventStatus(ctx, eventID, plan.OrgID, "published"); err != nil {
		return false, fmt.Errorf("publish event: %w", err)
	}
	_ = sessionID // the session status was already set by resolveSession
	return true, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Poster side-load
// ─────────────────────────────────────────────────────────────────────────────

// currentPosterMediaID best-effort resolves the poster the addressed event
// already carries, so sideLoadPoster can skip re-creating a media object for
// bytes arena already stores (event-bundle spec §3.3).
//
// Every failure answers nil, which only means "no dedup this time": a wrong
// negative costs one redundant media object, never a wrong catalog write. It
// runs BEFORE the transaction on the pool-backed handle, matching the poster
// side-load it feeds.
func (h *Handler) currentPosterMediaID(ctx context.Context, orgID uuid.UUID, source, externalRef string, req bil24compat.ImportSessionRequest) *uuid.UUID {
	if h.queries == nil {
		return nil
	}
	var eventID uuid.UUID
	switch {
	case source == bil24compat.SourceArena && req.Action.ActionID > 0:
		row, err := h.queries.GetCompatibilityIDBySystemID(ctx, string(compatids.KindAction), req.Action.ActionID)
		if err != nil {
			return nil
		}
		eventID = row.PlatformID
	case source == bil24compat.SourceArena:
		if externalRef == "" {
			return nil
		}
		_, evID, err := h.queries.GetSessionByExternalRef(ctx, orgID, externalRef)
		if err != nil {
			return nil
		}
		eventID = evID
	default:
		row, err := h.queries.GetEventByBil24ExternalID(ctx, externalIDString(req.Action.ActionID))
		if err != nil {
			return nil
		}
		eventID = row.ID
	}

	event, err := h.queries.GetEventRaw(ctx, eventID)
	if err != nil || event.OrgID != orgID {
		return nil
	}
	return event.PosterMediaID
}

// sideLoadPoster downloads action.bigPosterUrl and records it as an
// event_poster media object. Every failure path degrades to a warning: an
// unreachable poster host must never cost the operator a catalog import.
//
// currentPoster is the media object the event already carries, if any. The
// bytes are buffered and hashed BEFORE anything is written: an unchanged
// poster then costs neither a storage object nor a media_objects row, which is
// what makes repeated event-bundle edits cheap (event-bundle spec §3.3).
//
// Runs OUTSIDE the import transaction (mediastore.Insert uses its own pool and
// a third-party download must not hold row locks).
func (h *Handler) sideLoadPoster(ctx context.Context, orgID uuid.UUID, req bil24compat.ImportSessionRequest, currentPoster *uuid.UUID, warnings *warningSink) *uuid.UUID {
	raw := trimSpace(req.Action.BigPosterURL)
	if raw == "" {
		return nil
	}
	skip := func(reason string) *uuid.UUID {
		warnings.add(WarnPosterSkipped, "poster "+raw+" was not imported: "+reason)
		return nil
	}
	if reason := h.posterPrecheck(ctx, raw); reason != "" {
		return skip(reason)
	}

	fetchCtx, cancel := context.WithTimeout(ctx, posterFetchTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, raw, nil)
	if err != nil {
		return skip(err.Error())
	}
	resp, err := h.http.Do(httpReq)
	if err != nil {
		// Never the transport error itself: it would tell the caller which
		// hosts and ports answer from inside the platform's network.
		if errors.Is(err, egress.ErrDestinationNotAllowed) {
			return skip(posterNotPublic)
		}
		return skip("the poster could not be downloaded")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return skip("upstream answered HTTP " + strconv.Itoa(resp.StatusCode))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPosterBytes))
	if err != nil {
		return skip(err.Error())
	}
	if len(body) == 0 {
		return skip("upstream returned an empty body")
	}
	// The bytes decide what the poster is, not the upstream's header: a
	// media object uploaded without a type (the bot's first version sent
	// none, so arena's own signed URL answered application/octet-stream)
	// is still a PNG or a JPEG, and the poster of every bot-created event
	// was silently dropped until 2026-09-30 because of that header alone.
	contentType := trimSpace(resp.Header.Get("Content-Type"))
	if idx := strings.IndexByte(contentType, ';'); idx >= 0 {
		contentType = trimSpace(contentType[:idx])
	}
	if !strings.HasPrefix(contentType, "image/") {
		contentType = http.DetectContentType(body)
	}
	if !strings.HasPrefix(contentType, "image/") {
		return skip("upstream content type " + contentType + " is not an image")
	}
	sum := sha256.Sum256(body)
	checksum := hex.EncodeToString(sum[:])

	// Unchanged bytes → keep the existing object and its id. The event's
	// poster_media_id is then re-set to the value it already had, which is a
	// harmless no-op write.
	if currentPoster != nil {
		if existing, getErr := h.media.GetByID(ctx, *currentPoster); getErr == nil && existing.ChecksumSHA256 == checksum {
			return currentPoster
		}
	}

	key, err := mediastore.NewStorageKey("event_poster")
	if err != nil {
		return skip(err.Error())
	}
	storedChecksum, size, err := h.media.PutAndStream(fetchCtx, key, contentType, bytes.NewReader(body))
	if err != nil {
		return skip(err.Error())
	}
	if storedChecksum != checksum || size != int64(len(body)) {
		return skip("storage returned a different checksum than the downloaded bytes")
	}

	obj, err := h.media.Insert(ctx, mediastore.InsertInput{
		OrgID:          &orgID,
		OwnerType:      "event_poster",
		StorageBackend: h.media.Backend(),
		StorageKey:     key,
		ContentType:    contentType,
		ByteSize:       size,
		ChecksumSHA256: checksum,
	})
	if err != nil {
		return skip(err.Error())
	}
	id := obj.ID
	return &id
}

// posterNotPublic is the reason a poster on a private, loopback or otherwise
// non-public address is skipped. Deliberately one sentence for every such
// address, so the answer reveals nothing about the platform's network.
const posterNotPublic = "the poster address is not on the public internet"

// posterPrecheck is the part of the poster side-load that fetches nothing:
// why the poster at raw cannot be fetched at all, "" when it can be tried.
// The dry run reports exactly these reasons. It may resolve the host name
// (egress.Policy.CheckURL); the real guard is the fetch client's dialer.
func (h *Handler) posterPrecheck(ctx context.Context, raw string) string {
	if h.media == nil || h.http == nil {
		return "media storage is not configured on this deployment"
	}
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		return "only http(s) poster urls are supported"
	}
	switch err := h.posterEgress.CheckURL(ctx, raw); {
	case err == nil:
		return ""
	case errors.Is(err, egress.ErrDestinationNotAllowed):
		return posterNotPublic
	default:
		return "the poster url is not a valid absolute address"
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Helpers
// ─────────────────────────────────────────────────────────────────────────────

// registerExternal wraps compatids.RegisterExternal, mapping the two mapping
// conflicts onto operator-readable HTTP errors instead of a bare 500.
func registerExternal(ctx context.Context, tx pgx.Tx, kind compatids.Kind, platformID uuid.UUID, systemID int64) error {
	err := compatids.RegisterExternal(ctx, tx, kind, platformID, systemID)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, compatids.ErrExternalIDOutOfRange):
		return failImport(http.StatusUnprocessableEntity, "compat.external_id_out_of_range", err.Error())
	case errors.Is(err, compatids.ErrExternalIDCollision), errors.Is(err, compatids.ErrExternalIDConflict):
		return failImport(http.StatusConflict, "compat.external_id_conflict", err.Error())
	default:
		return fmt.Errorf("register %s compat id: %w", kind, err)
	}
}

// checkCategoryPrice refuses a negative category price (both importers).
func checkCategoryPrice(i int, price int64) error {
	if price < 0 {
		return failImportAt(http.StatusUnprocessableEntity, "import.invalid_price", fmt.Sprintf("/categoryList/%d/price", i),
			fmt.Sprintf("categoryList[%d].price must not be negative", i))
	}
	return nil
}

// externalIDString renders a Bil24 identifier the way both the compat mapping
// mirror columns and the tier_ids response keys spell it.
func externalIDString(id int64) string { return strconv.FormatInt(id, 10) }

func trimSpace(s string) string { return strings.TrimSpace(s) }

// optString converts a possibly-empty payload string into the nullable form
// the gen wrappers expect.
func optString(s string) *string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// normalizeCurrency upper-cases and validates the ISO-4217 alpha-3 code from
// actionEvent.currency. It is required: arena stores prices in minor units and
// cannot guess the denomination.
func normalizeCurrency(raw string) (string, error) {
	code := strings.ToUpper(strings.TrimSpace(raw))
	if code == "" {
		return "", errors.New("actionEvent.currency is required (ISO 4217 alpha-3)")
	}
	if len(code) != 3 {
		return "", fmt.Errorf("actionEvent.currency %q is not an ISO 4217 alpha-3 code", raw)
	}
	for _, r := range code {
		if r < 'A' || r > 'Z' {
			return "", fmt.Errorf("actionEvent.currency %q is not an ISO 4217 alpha-3 code", raw)
		}
	}
	return code, nil
}

// slugify renders a free-form place name as an arena geo slug. The
// implementation lives in geoslug so the organization-side city create
// derives slugs exactly the same way.
func slugify(raw string) string { return geoslug.Slugify(raw) }
