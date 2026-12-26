// category_gate.go — the ONE "may this category still be sold?" check,
// shared by every entry point that creates a NEW hold.
//
// Plan 08_architecture/23 step 4 gives a ticket category two ways of being
// withdrawn from sale without touching its places:
//
//   - ticket_tiers.is_open = false — an operator closed it (migration
//     0101). Decision 4: the gateway wire has no "closed" flag, so a
//     closed category reports availability 0 and reads as sold out on the
//     site.
//   - ticket_tiers.sale_window_start / sale_window_end — decision 5 turns
//     the previously-unused columns into an automatic close by date.
//
// Both refuse only a NEW hold. Decision 1: an order already placed can
// still be paid, so ReacquireHoldTx (hold_shrink.go) and the gateway's
// PAY_ORDER deliberately do NOT call this — the places behind that order
// are already the buyer's.
//
// The check runs INSIDE the hold transaction, after the
// sessions.seat_status_version bump, so an operator closing a category
// concurrently either loses the race cleanly or wins it before the places
// are taken. It reads ticket_tiers only and takes no lock of its own, so
// it cannot disturb the platform-wide hold-mutation lock order
// (sessions → seats/ledger).
package hcheckout

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesstate"
)

// Reasons a category may refuse a new hold. They are the errors.Is
// targets of *CategoryNotSellableError, so a caller can either test the
// sentinel or unwrap the struct for the tier id and the window bounds.
var (
	// ErrCategoryClosed — the category's is_open flag is false.
	ErrCategoryClosed = errors.New("hcheckout: ticket category is closed")
	// ErrCategoryNotOnSale — now is outside the category's sale window.
	ErrCategoryNotOnSale = errors.New("hcheckout: ticket category is not on sale")
	// ErrCategoryNotFound — the category does not exist, belongs to
	// another session, or has been soft-deleted.
	ErrCategoryNotFound = errors.New("hcheckout: ticket category not found")
	// ErrSessionCancelled — the session itself was cancelled (for example
	// through the session-change flow). Its row and categories stay, so the
	// gate has to refuse the hold on the session's status.
	ErrSessionCancelled = errors.New("hcheckout: session is cancelled")
	// ErrSessionNotScheduled — the event is published, this date of it is
	// still a draft: no surface shows it and nobody can buy it.
	ErrSessionNotScheduled = errors.New("hcheckout: session is still a draft")
	// ErrSessionSalesSoon — the organizer set the session to "coming soon"
	// (session_sales_states, migration 0183). Every channel refuses a new
	// hold until the state is lifted.
	ErrSessionSalesSoon = errors.New("hcheckout: session sales have not started")
	// ErrSessionSoldOut — the organizer declared the session sold out
	// (session_sales_states, migration 0183), whatever places are left.
	ErrSessionSoldOut = errors.New("hcheckout: session is sold out")
	// ErrSessionSoldExternally — a partner box office sells the tickets of
	// the session (sessions.sales_mode = 'external', migration 0221). The
	// platform never holds or sells its places: REST 409
	// session.sold_externally, gateway 101.
	ErrSessionSoldExternally = errors.New("hcheckout: session is sold by a partner box office")
)

// SessionSellable reports whether the platform itself sells the tickets of
// a session with the given sales mode (sessions.sales_mode, migration
// 0221). It is the ONE predicate of spec 63 §14.2: every hold path reaches
// it through CheckSessionSalesOpen, and the gateway catalog and seat list
// use it to leave an external session out. An empty mode (a row read
// without the column) counts as the platform's.
func SessionSellable(mode string) bool {
	return mode != gen.SessionSalesModeExternal
}

// SalesModeRefusal reports the refusal for a session a partner box office
// sells (ErrSessionSoldExternally), or nil.
func SalesModeRefusal(mode string, tierID uuid.UUID, now time.Time) error {
	if !SessionSellable(mode) {
		return &CategoryNotSellableError{TierID: tierID, Reason: ErrSessionSoldExternally, Now: now}
	}
	return nil
}

// CategoryNotSellableError reports which category refused the hold and
// why. Start / End carry the stored sale window when the reason is
// ErrCategoryNotOnSale (either bound may be nil — only the violated one is
// guaranteed set).
type CategoryNotSellableError struct {
	TierID uuid.UUID
	Reason error
	Start  *time.Time
	End    *time.Time
	Now    time.Time
}

// Error implements the error interface.
func (e *CategoryNotSellableError) Error() string {
	switch {
	case errors.Is(e.Reason, ErrCategoryClosed):
		return fmt.Sprintf("hcheckout: category %s is closed", e.TierID)
	case errors.Is(e.Reason, ErrCategoryNotFound):
		return fmt.Sprintf("hcheckout: category %s not found in this session", e.TierID)
	case errors.Is(e.Reason, ErrSessionCancelled):
		return "hcheckout: session is cancelled"
	case errors.Is(e.Reason, ErrSessionNotScheduled):
		return "hcheckout: session is still a draft"
	case errors.Is(e.Reason, ErrSessionSalesSoon):
		return "hcheckout: session sales have not started"
	case errors.Is(e.Reason, ErrSessionSoldOut):
		return "hcheckout: session is sold out"
	case errors.Is(e.Reason, ErrSessionSoldExternally):
		return "hcheckout: session is sold by a partner box office"
	case e.Start != nil && e.Now.Before(*e.Start):
		return fmt.Sprintf("hcheckout: category %s is not on sale until %s",
			e.TierID, e.Start.UTC().Format(time.RFC3339))
	case e.End != nil:
		return fmt.Sprintf("hcheckout: category %s stopped selling at %s",
			e.TierID, e.End.UTC().Format(time.RFC3339))
	default:
		return fmt.Sprintf("hcheckout: category %s is not on sale", e.TierID)
	}
}

// Is lets callers match the sentinel reasons with errors.Is.
func (e *CategoryNotSellableError) Is(target error) bool { return target == e.Reason }

// Unwrap exposes the reason so errors.Is walks to it as well.
func (e *CategoryNotSellableError) Unwrap() error { return e.Reason }

// CategorySellable reports whether a loaded category row may take a NEW
// hold at `now`. Split out from CheckCategorySellable so callers that
// already hold the row (availability projections) apply exactly the same
// rule as the sales paths.
func CategorySellable(t gen.TicketTierRow, now time.Time) error {
	if !t.IsOpen {
		return &CategoryNotSellableError{TierID: t.ID, Reason: ErrCategoryClosed, Now: now}
	}
	if (t.SaleWindowStart != nil && now.Before(*t.SaleWindowStart)) ||
		(t.SaleWindowEnd != nil && now.After(*t.SaleWindowEnd)) {
		return &CategoryNotSellableError{
			TierID: t.ID, Reason: ErrCategoryNotOnSale,
			Start: t.SaleWindowStart, End: t.SaleWindowEnd, Now: now,
		}
	}
	return nil
}

// CheckCategorySellable loads one category of a session and applies
// CategorySellable. A refusal is always a *CategoryNotSellableError; any
// other error is an infrastructure failure.
func CheckCategorySellable(ctx context.Context, txq *gen.Queries, sessionID, tierID uuid.UUID, now time.Time) error {
	if txq == nil {
		return errors.New("hcheckout: CheckCategorySellable requires queries")
	}
	if err := CheckSessionSalesOpen(ctx, txq, sessionID, tierID, now); err != nil {
		return err
	}
	return checkCategory(ctx, txq, sessionID, tierID, now)
}

// SessionSalesClosed reports the refusal for a session whose own sales end
// (sessions.sales_end_at, migration 0128) has passed, or nil. It is a
// category-gate refusal with reason ErrCategoryNotOnSale and End set to the
// session's sales end, so every caller maps it exactly like a category
// whose sale window ended (409 tier.not_on_sale, gateway 101).
func SessionSalesClosed(salesEnd time.Time, tierID uuid.UUID, now time.Time) error {
	if salesEnd.IsZero() || !now.After(salesEnd) {
		return nil
	}
	end := salesEnd
	return &CategoryNotSellableError{TierID: tierID, Reason: ErrCategoryNotOnSale, End: &end, Now: now}
}

// CapSaleWindow returns the category with its sale window end pulled back
// to the session's sales end when that comes first. Availability
// projections (gateway catalog, seat list, public feed) apply it before
// CategorySellable, so a session whose sales closed reports every category
// as unavailable by the very rule the hold gate uses.
func CapSaleWindow(t gen.TicketTierRow, salesEnd time.Time) gen.TicketTierRow {
	if salesEnd.IsZero() {
		return t
	}
	if t.SaleWindowEnd == nil || salesEnd.Before(*t.SaleWindowEnd) {
		end := salesEnd
		t.SaleWindowEnd = &end
	}
	return t
}

// SessionStatusRefusal reports the refusal for a cancelled session, or nil.
// A cancelled date keeps its row and its categories (buyers who already hold
// tickets must still see it), so the status is the only thing that stops a
// new hold on it: ErrSessionCancelled.
//
// Only 'cancelled' is refused by the status alone (owner decision): a 'draft'
// session usually belongs to an event that is not published either, and
// 'completed' ones are already closed by sessions.sales_end_at. A draft date
// of a PUBLISHED event is refused by CheckSessionSalesOpen.
func SessionStatusRefusal(status string, tierID uuid.UUID, now time.Time) error {
	if status == "cancelled" {
		return &CategoryNotSellableError{TierID: tierID, Reason: ErrSessionCancelled, Now: now}
	}
	return nil
}

// ManualSalesStateRefusal reports the refusal for a session the organizer
// set to "coming soon" or "sold out" (session_sales_states, migration 0183),
// or nil. The state is one for every sales channel (owner decision
// 2026-10-31), so this is the only place it is enforced: every hold path
// runs CheckSessionSalesOpen. Holds taken before the state was set are not
// touched — CREATE_ORDER_EXT of a held cart, PAY_ORDER and the payment
// webhook do not run the gate, so a payment already under way completes.
func ManualSalesStateRefusal(manual string, tierID uuid.UUID, now time.Time) error {
	switch manual {
	case salesstate.Soon:
		return &CategoryNotSellableError{TierID: tierID, Reason: ErrSessionSalesSoon, Now: now}
	case salesstate.SoldOut:
		return &CategoryNotSellableError{TierID: tierID, Reason: ErrSessionSoldOut, Now: now}
	}
	return nil
}

// CheckSessionSalesOpen refuses a NEW hold on a session a partner box office
// sells (SalesModeRefusal, checked first), on a cancelled session
// (SessionStatusRefusal), on a draft date of a published event
// (ErrSessionNotScheduled), on a session the organizer set to "coming soon" or
// "sold out" (ManualSalesStateRefusal) and once the session's sales end has
// passed. A session it cannot find (unknown, deleted, or of a deleted event)
// is refused with ErrCategoryNotFound. Every hold runs the gate after the
// session row lock, so a hold that waited for the deletion is refused here.
func CheckSessionSalesOpen(ctx context.Context, txq *gen.Queries, sessionID, tierID uuid.UUID, now time.Time) error {
	end, status, manual, mode, err := txq.GetSessionSalesState(ctx, sessionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return &CategoryNotSellableError{TierID: tierID, Reason: ErrCategoryNotFound, Now: now}
		}
		return fmt.Errorf("hcheckout: load session sales state: %w", err)
	}
	if err := SalesModeRefusal(mode, tierID, now); err != nil {
		return err
	}
	if err := SessionStatusRefusal(status, tierID, now); err != nil {
		return err
	}
	if status == "draft" {
		var published bool
		if err := txq.DB().QueryRow(ctx, `SELECT e.status = 'published' FROM sessions s
			JOIN events e ON e.id = s.event_id WHERE s.id = $1`, sessionID).Scan(&published); err != nil {
			return fmt.Errorf("hcheckout: load the event of a draft session: %w", err)
		}
		if published {
			return &CategoryNotSellableError{TierID: tierID, Reason: ErrSessionNotScheduled, Now: now}
		}
	}
	if err := ManualSalesStateRefusal(manual, tierID, now); err != nil {
		return err
	}
	return SessionSalesClosed(end, tierID, now)
}

// CheckSessionSellable is the sales-mode half of CheckSessionSalesOpen alone:
// ErrSessionSoldExternally for a session a partner box office sells, nil
// otherwise. The public checkout/start and checkout/quote run it right after
// resolving the session, before any tier lookup, because an external session
// has no tiers and would otherwise answer a misleading tier error. It is a
// best-effort early answer: a session row it cannot read, or nil queries,
// is left to the later checks, and the hold itself still runs
// CheckSessionSalesOpen inside its transaction.
func CheckSessionSellable(ctx context.Context, q *gen.Queries, sessionID uuid.UUID, now time.Time) error {
	if q == nil {
		return nil
	}
	_, _, _, mode, err := q.GetSessionSalesState(ctx, sessionID)
	if err != nil {
		return nil //nolint:nilerr // best effort, see above
	}
	return SalesModeRefusal(mode, uuid.Nil, now)
}

// checkCategory is CheckCategorySellable without the session-wide check.
func checkCategory(ctx context.Context, txq *gen.Queries, sessionID, tierID uuid.UUID, now time.Time) error {
	t, err := txq.GetTicketTierByID(ctx, tierID, sessionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return &CategoryNotSellableError{TierID: tierID, Reason: ErrCategoryNotFound, Now: now}
		}
		return fmt.Errorf("hcheckout: load ticket category: %w", err)
	}
	return CategorySellable(t, now)
}

// CheckCategoriesSellable applies CheckCategorySellable to every distinct
// category id, in the order given, and returns the first refusal.
func CheckCategoriesSellable(ctx context.Context, txq *gen.Queries, sessionID uuid.UUID, tierIDs []uuid.UUID, now time.Time) error {
	if txq == nil {
		return errors.New("hcheckout: CheckCategoriesSellable requires queries")
	}
	first := uuid.Nil
	if len(tierIDs) > 0 {
		first = tierIDs[0]
	}
	if err := CheckSessionSalesOpen(ctx, txq, sessionID, first, now); err != nil {
		return err
	}
	seen := make(map[uuid.UUID]struct{}, len(tierIDs))
	for _, id := range tierIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if err := checkCategory(ctx, txq, sessionID, id, now); err != nil {
			return err
		}
	}
	return nil
}

// GALine is one General Admission category and the number of places a hold
// is about to take from it.
type GALine struct {
	TierID   uuid.UUID
	Quantity int32
}

// maxChainSpill bounds how many waiting categories one hold may reach
// through, a guard against a malformed chain rather than a business rule.
const maxChainSpill = 8

// CheckGALinesSellable is CheckCategoriesSellable for the GA lines of a
// hold, with one exception for a chain of categories (migrations 0112/0114):
// a category still waiting for its turn — closed, or its sale not yet
// started — may be sold in the SAME hold that takes the last free places of
// the category selling before it. A company asking for five tickets when the
// cheaper step has three left gets three at that price and two at the next,
// instead of a refusal; the cheaper places can never be skipped, because the
// waiting category only sells once nothing is left before it. A hold that
// grows a cart which already took those places qualifies the same way.
//
// The step it exhausts is handed over by tier.chain_sweep within a sweep
// period, exactly as if the places had been sold one by one. A waiting
// category whose own sale window has ENDED is never sold this way.
func CheckGALinesSellable(ctx context.Context, txq *gen.Queries, sessionID uuid.UUID, lines []GALine, now time.Time) error {
	if txq == nil {
		return errors.New("hcheckout: CheckGALinesSellable requires queries")
	}
	if len(lines) > 0 {
		if err := CheckSessionSalesOpen(ctx, txq, sessionID, lines[0].TierID, now); err != nil {
			return err
		}
	}
	want := make(map[uuid.UUID]int64, len(lines))
	order := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		if _, seen := want[l.TierID]; !seen {
			order = append(order, l.TierID)
		}
		want[l.TierID] += int64(l.Quantity)
	}

	tiers := map[uuid.UUID]gen.TicketTierRow{}
	load := func(id uuid.UUID) (gen.TicketTierRow, error) {
		if t, ok := tiers[id]; ok {
			return t, nil
		}
		t, err := txq.GetTicketTierByID(ctx, id, sessionID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return t, &CategoryNotSellableError{TierID: id, Reason: ErrCategoryNotFound, Now: now}
			}
			return t, fmt.Errorf("hcheckout: load ticket category: %w", err)
		}
		tiers[id] = t
		return t, nil
	}
	var links []gen.TierChainRow
	linksLoaded := false

	// spill reports whether a category that may not sell on its own is the
	// waiting next step of a chain whose selling step this hold exhausts.
	var spill func(t gen.TicketTierRow, depth int) (bool, error)
	spill = func(t gen.TicketTierRow, depth int) (bool, error) {
		if depth >= maxChainSpill || (t.SaleWindowEnd != nil && now.After(*t.SaleWindowEnd)) {
			return false, nil
		}
		if !linksLoaded {
			var err error
			if links, err = txq.ListTierChainForSession(ctx, sessionID); err != nil {
				return false, fmt.Errorf("hcheckout: read category chain: %w", err)
			}
			linksLoaded = true
		}
		for _, l := range links {
			if l.NextTierID != t.ID || l.HandedOverAt != nil {
				continue
			}
			src, err := load(l.TierID)
			if err != nil {
				return false, err
			}
			if CategorySellable(src, now) != nil {
				ok, err := spill(src, depth+1)
				if err != nil || !ok {
					return false, err
				}
			}
			_, free, err := txq.CountTierGAPlaces(ctx, sessionID, src.ID)
			if err != nil {
				return false, fmt.Errorf("hcheckout: count category places: %w", err)
			}
			return free <= want[src.ID], nil
		}
		return false, nil
	}

	// A category of a plan-bound session that owns no place yet (an extra
	// price category nobody painted seats into) has nothing to sell. The
	// allocation would come back short anyway; refusing here gives every
	// path, the price quote included, the same "not on sale" answer.
	var placeless map[uuid.UUID]bool
	if len(order) > 0 {
		var err error
		if placeless, err = txq.ListPlacelessPlanTierIDsBySessions(ctx, []uuid.UUID{sessionID}); err != nil {
			return fmt.Errorf("hcheckout: read categories without places: %w", err)
		}
	}

	for _, id := range order {
		t, err := load(id)
		if err != nil {
			return err
		}
		if placeless[id] {
			return &CategoryNotSellableError{TierID: id, Reason: ErrCategoryNotOnSale, Now: now}
		}
		gateErr := CategorySellable(t, now)
		if gateErr == nil {
			continue
		}
		ok, err := spill(t, 0)
		if err != nil {
			return err
		}
		if !ok {
			return gateErr
		}
	}
	return nil
}

// CheckSeatCategoriesSellable applies the same gate to the categories of a
// set of seat rows (decision 10: a closed SEATED category refuses a new
// hold of its seats too). Seats with no category bound are skipped — there
// is no category to close.
func CheckSeatCategoriesSellable(ctx context.Context, txq *gen.Queries, sessionID uuid.UUID, seats []gen.SessionSeatRow, now time.Time) error {
	ids := make([]uuid.UUID, 0, len(seats))
	for _, s := range seats {
		if s.TierID != nil {
			ids = append(ids, *s.TierID)
		}
	}
	return CheckCategoriesSellable(ctx, txq, sessionID, ids, now)
}

// CategoryGateErrorCode maps a category-gate refusal onto the REST /
// widget error envelope code, or "" when err is not one.
func CategoryGateErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrSessionSoldExternally):
		return "session.sold_externally"
	case errors.Is(err, ErrSessionCancelled):
		return "session.cancelled"
	case errors.Is(err, ErrSessionNotScheduled):
		return "session.not_scheduled"
	case errors.Is(err, ErrSessionSalesSoon):
		return "session.sales_not_started"
	case errors.Is(err, ErrSessionSoldOut):
		return "session.sold_out"
	case errors.Is(err, ErrCategoryClosed):
		return "tier.closed"
	case errors.Is(err, ErrCategoryNotOnSale):
		return "tier.not_on_sale"
	case errors.Is(err, ErrCategoryNotFound):
		return "tier.not_found"
	case errors.Is(err, ErrAddonWithoutMain):
		return "tier.addon_requires_main"
	default:
		return ""
	}
}

// CategoryGateMessage is the human-readable half of CategoryGateErrorCode.
func CategoryGateMessage(err error) string {
	switch {
	case errors.Is(err, ErrSessionSoldExternally):
		return "tickets for this session are sold by a partner box office"
	case errors.Is(err, ErrSessionCancelled):
		return "this session has been cancelled"
	case errors.Is(err, ErrSessionNotScheduled):
		return "this session is still a draft"
	case errors.Is(err, ErrSessionSalesSoon):
		return "tickets for this session are not on sale yet"
	case errors.Is(err, ErrSessionSoldOut):
		return "this session is sold out"
	case errors.Is(err, ErrCategoryClosed):
		return "ticket category is closed"
	case errors.Is(err, ErrCategoryNotOnSale):
		return "ticket category is not on sale right now"
	case errors.Is(err, ErrCategoryNotFound):
		return "ticket category not found in this session"
	case errors.Is(err, ErrAddonWithoutMain):
		return "this ticket can only be bought together with a main ticket of the same session"
	default:
		return ""
	}
}

// CategoryGateSalesState is the organizer's sales state behind a gate
// refusal ("soon" / "sold_out"), or "" when the refusal has another reason.
func CategoryGateSalesState(err error) string {
	switch {
	case errors.Is(err, ErrSessionSalesSoon):
		return salesstate.Soon
	case errors.Is(err, ErrSessionSoldOut):
		return salesstate.SoldOut
	default:
		return ""
	}
}

// CategoryGateTierID returns the category a gate refusal names, or
// uuid.Nil when err is not a gate refusal.
func CategoryGateTierID(err error) uuid.UUID {
	var gate *CategoryNotSellableError
	if errors.As(err, &gate) {
		return gate.TierID
	}
	return uuid.Nil
}

// writeCategoryGateError answers a REST / widget caller that hit the
// category gate: 409 tier.closed / tier.not_on_sale (the request is fine,
// the category simply is not selling) and 404 tier.not_found. Any other
// error is an infrastructure failure and answers 500.
func writeCategoryGateError(w http.ResponseWriter, r *http.Request, err error) {
	code := CategoryGateErrorCode(err)
	details := map[string]any{}
	if tid := CategoryGateTierID(err); tid != uuid.Nil {
		details["tier_id"] = tid.String()
	}
	if st := CategoryGateSalesState(err); st != "" {
		details["sales_state"] = st
	}
	switch code {
	case "":
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"reservation.tier_gate_failed", "failed to check the ticket category", r,
		))
	case "tier.not_found":
		httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelopeWithDetails(
			code, CategoryGateMessage(err), r, details,
		))
	default:
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			code, CategoryGateMessage(err), r, details,
		))
	}
}

// WriteCategoryGateError is the exported alias of writeCategoryGateError
// for hfeed, which serves the same envelopes on the widget surface.
func WriteCategoryGateError(w http.ResponseWriter, r *http.Request, err error) {
	writeCategoryGateError(w, r, err)
}
