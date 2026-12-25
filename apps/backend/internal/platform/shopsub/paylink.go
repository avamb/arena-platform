package shopsub

// paylink.go — the payment-link protocol of a cycle (spec 73 §6.1, stage S2).
//
// A cycle has ONE link slot. The slot is taken in a transaction BEFORE the
// provider is called (the attempt, its shop order, its payment intent keyed
// by the attempt id, state link_creating), so a lost answer is retried with
// the SAME provider order reference and never opens a second page. Only then
// is the provider asked for the page; its URL is stored in a second short
// transaction that moves the attempt to link_open. Every caller — the first
// payment of a new subscription, a manual "send link", the retry sweep — goes
// through this one slot: a live link is returned, a second is never created.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	paymodules "github.com/abhteam/arena_new/apps/backend/internal/app/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/customers"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// Attempt kinds (shop_subscription_charges.kind).
const (
	ChargeToken = "token"
	ChargeLink  = "link"
)

// Attempt states (shop_subscription_charges.state, spec 73 §3.9).
const (
	ChargePrepared              = "prepared"
	ChargeDispatched            = "dispatched"
	ChargeUnknown               = "unknown"
	ChargeSucceeded             = "succeeded"
	ChargeDeclined              = "declined"
	ChargeNotSent               = "not_sent"
	ChargeCancelledUnsent       = "cancelled_unsent"
	ChargeLinkCreating          = "link_creating"
	ChargeLinkOpen              = "link_open"
	ChargeLinkRevoking          = "link_revoking"
	ChargeLinkClosed            = "link_closed"
	ChargeRefundedBeforeConfirm = "refunded_before_confirm"
	ChargeLateSuccess           = "late_success"
)

// Journal event kinds of attempts.
const (
	EventChargeCreated   = "charge_created"
	EventLinkOpened      = "link_opened"
	EventChargeSucceeded = "charge_succeeded"
	EventChargeFailed    = "charge_failed"
	EventChargeReview    = "charge_review"
)

// LinkHoldExtra is how much longer than the page the order of a link attempt
// holds its goods (spec 73 §5.4: the link's life plus 15 minutes).
const LinkHoldExtra = 15 * time.Minute

// Link refusals.
var (
	ErrCycleBusy = newErr(http.StatusConflict, "shop_subscription.cycle_busy",
		"a payment of this cycle is already under way")
	ErrCycleNotPayable = newErr(http.StatusConflict, "shop_subscription.cycle_not_payable",
		"this cycle cannot be paid now")
	ErrCycleBlocked = newErr(http.StatusConflict, "shop_subscription.cycle_blocked",
		"this cycle cannot be paid until the reason is resolved")
	ErrPaymentNotSupported = newErr(http.StatusUnprocessableEntity, "shop_subscription.payment_not_supported",
		"subscriptions need a card payment provider that can save cards; this shop's provider cannot")
	ErrPaymentPageUnavailable = newErr(http.StatusServiceUnavailable, "shop_subscription.payment_page_unavailable",
		"the payment page could not be created; try again in a minute")
	// ErrPaymentLinkExpired: the cycle's link is past its time (or its order
	// no longer waits for payment) but the slot is not closed yet. Its page is
	// never handed out; a new link is possible once the slot is closed.
	ErrPaymentLinkExpired = newErr(http.StatusConflict, "shop_subscription.payment_link_expired",
		"the payment link of this cycle has expired; a new one can be sent once the old one is closed")
)

// LinkChannel is where the organization's shop takes payments: the sales
// channel and its provider (registry name).
type LinkChannel struct {
	ChannelID uuid.UUID
	// Provider is read from the channel itself by the service (registry
	// name); a starter's own value is ignored.
	Provider string
	// OrgName is the organization's name (the receipt's seller when the
	// shop has no name of its own); filled by the service.
	OrgName string
}

// LinkPageRequest asks the provider for the hosted page of ONE attempt.
type LinkPageRequest struct {
	OrgID     uuid.UUID
	ChannelID uuid.UUID
	// Reference is the attempt id: the provider's order reference and the
	// payment intent's provider_payment_id. A retry sends the same one.
	Reference string
	// Order is the attempt's shop order (amount, currency, buyer, token).
	Order  gen.ShopOrderRow
	Locale string
	// OrgName is the organization's name, for the receipt line.
	OrgName string
	// ReturnURL is where the buyer comes back to; the starter checks it
	// against the allowed origins and falls back to its default.
	ReturnURL string
	// ReturnByOutcome sends the buyer back to ReturnURL + "/done" after a
	// payment and to ReturnURL + "/cancelled" after leaving or failing the
	// page, so the plan page can tell a new subscription's two outcomes
	// apart. Only a NEW subscription's first page sets it.
	ReturnByOutcome bool
	// ExpiresAt closes the page.
	ExpiresAt time.Time
}

// LinkPage is the provider's answer.
type LinkPage struct {
	URL      string
	Provider string
	// Reference is what the provider filed the page under; it must equal the
	// request's.
	Reference string
}

// LinkStarter creates hosted payment pages for subscription attempts. The
// shop's HTTP layer implements it over the storefront's own payment starter
// (hshop), so a link is built exactly like a storefront payment, with the
// card form only.
type LinkStarter interface {
	// PrepareLink picks the channel the organization's shop takes payments
	// on and checks, from configuration alone (no provider call), that a page
	// can be created there.
	PrepareLink(ctx context.Context, orgID uuid.UUID) (LinkChannel, error)
	// StartLinkPage calls the provider.
	StartLinkPage(ctx context.Context, req LinkPageRequest) (LinkPage, error)
}

// DB is the pool the services open their transactions on.
type DB interface {
	gen.DBTX
	BeginTx(ctx context.Context, txOptions pgx.TxOptions) (pgx.Tx, error)
}

// Options wires the subscription service.
type Options struct {
	DB DB
	// Shop builds the order of each attempt.
	Shop *shop.Service
	// Links creates payment pages; nil refuses every payment with 503.
	Links LinkStarter
	// Vault seals saved cards; nil switches the token mode off (every
	// subscription is paid by link).
	Vault *CardVault
	// Modules reads a card charge back from the provider before an operator
	// credits a late payment (ResolveLateCharge); nil refuses every credit.
	Modules TokenModules
	// WebhookURL is the per-configuration callback a capture page reports
	// the saved card to (StartCardCapture); nil sends none.
	WebhookURL func(configID uuid.UUID) string
	// CardCaptureTTL is how long a capture page stays open (0:
	// DefaultCardCaptureTTL).
	CardCaptureTTL time.Duration
	Logger         *slog.Logger
	// Now is the clock (tests); nil is time.Now.
	Now func() time.Time
}

// Service runs the money steps of a subscription that need the provider:
// subscribing with the first payment, and the payment link of a cycle.
type Service struct {
	o Options
}

// NewService builds the service.
func NewService(o Options) *Service {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Service{o: o}
}

var _ PayLinker = (*Service)(nil)

// TokenProviderSupported tells whether a provider can carry subscriptions:
// it hosts a payment page AND can save and charge a card (spec 73 §3.1, §4.2:
// AllPay only in v1).
func TokenProviderSupported(provider string) bool {
	if !strings.EqualFold(strings.TrimSpace(provider), CardProvider) {
		return false
	}
	e, ok := paymodules.Registry().Get(CardProvider)
	return ok && e.Implemented() && e.Descriptor.Capabilities.HostedCheckout && e.Descriptor.Capabilities.TokenCharge
}

// prepare runs the configuration pre-flight on the pool, before any
// transaction: the channel must take payments through a provider that can
// carry subscriptions.
func (s *Service) prepare(ctx context.Context, orgID uuid.UUID) (LinkChannel, error) {
	if s == nil || s.o.DB == nil || s.o.Shop == nil {
		return LinkChannel{}, ErrPaymentPageUnavailable
	}
	if s.o.Links == nil {
		return LinkChannel{}, ErrPaymentPageUnavailable
	}
	ch, err := s.o.Links.PrepareLink(ctx, orgID)
	if err != nil {
		return LinkChannel{}, err
	}
	q := gen.New(s.o.DB)
	row, err := q.GetSalesChannelByID(ctx, ch.ChannelID, orgID)
	if isNoRows(err) {
		return LinkChannel{}, ErrPaymentNotSupported
	}
	if err != nil {
		return LinkChannel{}, err
	}
	if !TokenProviderSupported(row.Provider) {
		return LinkChannel{}, ErrPaymentNotSupported
	}
	org, err := q.GetOrganizationByID(ctx, orgID)
	if err != nil {
		return LinkChannel{}, err
	}
	ch.Provider, ch.OrgName = CardProvider, org.Name
	return ch, nil
}

// StartCyclePayLink opens (or returns the live) payment link of a cycle
// (PayLinker). A cycle that cannot be paid for a reason the operator or the
// stock must resolve is blocked with that reason, the block is committed and
// ErrCycleBlocked is returned with the reason in Details.
func (s *Service) StartCyclePayLink(ctx context.Context, req PayLinkRequest) (PayLink, error) {
	ch, err := s.prepare(ctx, req.OrgID)
	if err != nil {
		return PayLink{}, err
	}
	actor := req.Actor
	if actor.Type == "" {
		actor = Actor{Type: ActorSystem}
	}
	var slot linkSlot
	if err := s.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		sub, err := lockSubscription(ctx, q, req.SubscriptionID, req.OrgID)
		if err != nil {
			return err
		}
		cycle, err := q.GetShopSubscriptionCycleForUpdate(ctx, req.CycleID, sub.ID)
		if isNoRows(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		slot, err = s.reserveLinkSlotTx(ctx, tx, sub, cycle, ch, actor, false)
		return err
	}); err != nil {
		return PayLink{}, err
	}
	if slot.blocked != nil {
		return PayLink{}, blockedError(slot.blocked)
	}
	return s.openLink(ctx, slot, ch, req.ReturnURL, false, actor)
}

// linkSlot is the cycle's link attempt after the first transaction.
type linkSlot struct {
	charge gen.ShopSubscriptionChargeRow
	order  gen.ShopOrderRow
	intent gen.PaymentIntentRow
	locale string
	// existing: the slot was taken earlier (a live link or a page still being
	// created), nothing was written now.
	existing bool
	// blocked: the cycle was blocked instead (nothing else was written).
	blocked *blockOutcome
}

// blockOutcome is why a cycle could not be paid.
type blockOutcome struct {
	Reason string
	Items  []shop.SubscriptionShortage
	Code   string
}

func blockedError(b *blockOutcome) error {
	e := *ErrCycleBlocked
	e.Details = map[string]any{"reason": b.Reason}
	if len(b.Items) > 0 {
		e.Details["items"] = b.Items
	}
	if b.Code != "" {
		e.Details["code"] = b.Code
	}
	return &e
}

// reserveLinkSlotTx takes the link slot of a cycle on tx, which holds the
// subscription's and the cycle's locks (spec 73 §5.1: a path without an
// existing intent starts at the subscription; the new intent row is inserted
// later and nobody waits for it). With refuseOnBlock a cycle that cannot be
// paid is not blocked: the caller rolls everything back (the first payment of
// a new subscription refuses the whole subscription instead).
func (s *Service) reserveLinkSlotTx(ctx context.Context, tx pgx.Tx, sub gen.ShopSubscriptionRow, cycle gen.ShopSubscriptionCycleRow,
	ch LinkChannel, actor Actor, refuseOnBlock bool) (linkSlot, error) {
	q := gen.New(tx)
	slot := linkSlot{locale: sub.Locale}

	live, err := q.GetLiveShopSubscriptionChargeOfCycleForUpdate(ctx, cycle.ID)
	switch {
	case err == nil:
		if live.Kind != ChargeLink || (live.State != ChargeLinkCreating && live.State != ChargeLinkOpen) {
			e := *ErrCycleBusy
			e.Details = map[string]any{"charge_state": live.State}
			return linkSlot{}, &e
		}
		slot.charge, slot.existing = live, true
		if slot.intent, err = q.GetPaymentIntentByID(ctx, live.PaymentIntentID); err != nil {
			return linkSlot{}, err
		}
		if slot.order, err = q.GetShopOrder(ctx, live.ShopOrderID, sub.OrgID); err != nil {
			return linkSlot{}, err
		}
		if linkExpired(slot.order, s.o.Now()) {
			// Closing an expired link (the provider confirms, link_closed,
			// order closed, cycle dunning/unpaid; spec 73 §6.1 step 5) is the
			// sweep's (paylink_revoke.go). Until it ran the slot stays taken
			// and its dead page is never returned.
			e := *ErrPaymentLinkExpired
			e.Details = map[string]any{"charge_id": live.ID.String()}
			return linkSlot{}, &e
		}
		return slot, nil
	case !isNoRows(err):
		return linkSlot{}, err
	}

	switch sub.Status {
	case StatusPendingPayment, StatusActive, StatusPastDue:
	default:
		e := *ErrTransitionRefused
		e.Details = map[string]any{"status": sub.Status}
		return linkSlot{}, &e
	}
	if cycle.State != CycleScheduled && cycle.State != CycleDunning {
		e := *ErrCycleNotPayable
		e.Details = map[string]any{"cycle_state": cycle.State}
		return linkSlot{}, &e
	}

	block := func(b blockOutcome) (linkSlot, error) {
		if refuseOnBlock {
			return linkSlot{}, blockedError(&b)
		}
		if _, err := SetCycleStateTx(ctx, tx, cycle, CycleBlocked, b.Reason, actor); err != nil {
			return linkSlot{}, err
		}
		return linkSlot{blocked: &b}, nil
	}

	plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
	if err != nil {
		return linkSlot{}, err
	}
	if err := checkCurrency(ctx, q, sub, plan); err != nil {
		if errors.Is(err, ErrCurrencyChanged) {
			return block(blockOutcome{Reason: BlockCurrencyChanged})
		}
		return linkSlot{}, err
	}
	pinned, err := pinCycleTx(ctx, q, sub, cycle)
	if err != nil {
		return linkSlot{}, err
	}
	cycle = pinned.cycle
	switch {
	case *cycle.AmountMinor > plan.MaxCycleMinor:
		return block(blockOutcome{Reason: BlockOverLimit})
	case !PlanShipsTo(plan, pinned.address.ShipCountry):
		return block(blockOutcome{Reason: BlockCountryNotAllowed})
	case plan.MinAge != nil && sub.AgeConfirmedMin < *plan.MinAge:
		return block(blockOutcome{Reason: BlockAgeReconfirm})
	}

	in := shop.SubscriptionOrderInput{
		OrgID: sub.OrgID, SubscriptionID: sub.ID, CycleID: cycle.ID, CustomerID: sub.CustomerID,
		Buyer:  shop.Buyer{Name: sub.BuyerName, Email: sub.BuyerEmail, Phone: sub.BuyerPhone},
		Ship:   ShopAddress(pinned.address, pinned.address.ShipCountry),
		Locale: sub.Locale, Currency: sub.Currency, ShippingFeeMinor: pinned.set.ShippingFeeMinor,
		HoldFor: time.Duration(plan.LinkDays)*24*time.Hour + LinkHoldExtra,
		Now:     s.o.Now(),
	}
	for _, it := range pinned.items {
		in.Lines = append(in.Lines, shop.SubscriptionLine{VariantID: it.VariantID, Qty: int(it.Qty), UnitPriceMinor: it.UnitPriceMinor})
	}
	if cycle.CycleNo == 1 && plan.GiftVariantID != nil {
		in.Gift = plan.GiftVariantID
		phone, _ := customers.NormalizePhone(sub.BuyerPhone, pinned.address.ShipCountry)
		in.GiftKeys = GiftKeys(sub.BuyerEmailNorm, phone)
	}
	placed, err := s.o.Shop.PlaceSubscriptionOrderTx(ctx, tx, in)
	if b, ok := shop.AsSubscriptionBlocked(err); ok {
		return block(blockOutcome{Reason: b.Reason, Items: b.Items, Code: b.Code})
	}
	if err != nil {
		return linkSlot{}, err
	}
	slot.order = placed.Order

	chargeID := uuid.New()
	slot.intent, err = q.InsertHostedPaymentAttempt(ctx, nil, sub.OrgID, ch.Provider, chargeID.String(),
		placed.Order.Total, placed.Order.Currency, gen.PaymentConfigRef{}) // set by the starter
	if err != nil {
		return linkSlot{}, fmt.Errorf("shopsub: record the payment attempt: %w", err)
	}
	if err := q.SetShopOrderPayment(ctx, placed.Order.ID, slot.intent.ID, ch.Provider); err != nil {
		return linkSlot{}, err
	}
	slot.charge, err = q.InsertShopSubscriptionCharge(ctx, gen.InsertShopSubscriptionChargeParams{
		ID: chargeID, CycleID: cycle.ID, LifecycleNo: sub.LifecycleNo, Kind: ChargeLink,
		PaymentIntentID: slot.intent.ID, ShopOrderID: placed.Order.ID, State: ChargeLinkCreating,
	})
	if isUniqueViolation(err) {
		return linkSlot{}, ErrCycleBusy
	}
	if err != nil {
		return linkSlot{}, fmt.Errorf("shopsub: record the link attempt: %w", err)
	}
	if _, err := SetCycleStateTx(ctx, tx, cycle, CycleLinkOpen, "", actor); err != nil {
		return linkSlot{}, err
	}
	data := map[string]any{
		"charge_id": chargeID.String(), "kind": ChargeLink, "cycle_id": cycle.ID.String(), "cycle_no": cycle.CycleNo,
		"order_id": placed.Order.ID.String(), "amount_minor": placed.Order.Total, "currency": placed.Order.Currency,
		"gift_added": placed.GiftAdded,
	}
	if placed.GiftSkipped != "" {
		data["gift_skipped"] = placed.GiftSkipped
	}
	if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeCreated, Actor: actor, Data: data}); err != nil {
		return linkSlot{}, err
	}
	return slot, nil
}

// linkExpired tells whether a link attempt's page can no longer be paid: its
// order left pending_payment, or the page's time (the order's hold minus
// LinkHoldExtra) is over.
func linkExpired(o gen.ShopOrderRow, now time.Time) bool {
	if o.Status != shop.StatusPendingPayment {
		return true
	}
	return o.ExpiresAt != nil && !now.Before(o.ExpiresAt.Add(-LinkHoldExtra))
}

// pinnedCycle is a cycle with the box and the address it is paid with.
type pinnedCycle struct {
	cycle   gen.ShopSubscriptionCycleRow
	set     gen.ShopSubscriptionItemSetRow
	items   []gen.ShopSubscriptionItemRow
	address gen.ShopSubscriptionAddressRow
}

// pinCycleTx fixes the versions in force and the amount at the cycle's first
// attempt (spec 73 §3.4); a pinned cycle keeps what it pinned.
func pinCycleTx(ctx context.Context, q *gen.Queries, sub gen.ShopSubscriptionRow, cycle gen.ShopSubscriptionCycleRow) (pinnedCycle, error) {
	var p pinnedCycle
	var err error
	if cycle.ItemSetID != nil && cycle.AddressID != nil && cycle.AmountMinor != nil {
		if p.set, err = q.GetShopSubscriptionItemSetByID(ctx, *cycle.ItemSetID, sub.ID); err != nil {
			return p, err
		}
		if p.address, err = q.GetShopSubscriptionAddressByID(ctx, *cycle.AddressID, sub.ID); err != nil {
			return p, err
		}
		if p.items, err = q.ListShopSubscriptionItems(ctx, p.set.ID); err != nil {
			return p, err
		}
		p.cycle = cycle
		return p, nil
	}
	if p.set, err = q.GetShopSubscriptionItemSetAt(ctx, sub.ID, cycle.CycleNo); err != nil {
		return p, fmt.Errorf("shopsub: the box of cycle %d: %w", cycle.CycleNo, err)
	}
	if p.address, err = q.GetShopSubscriptionAddressAt(ctx, sub.ID, cycle.CycleNo); err != nil {
		return p, fmt.Errorf("shopsub: the address of cycle %d: %w", cycle.CycleNo, err)
	}
	if p.items, err = q.ListShopSubscriptionItems(ctx, p.set.ID); err != nil {
		return p, err
	}
	amount, err := BoxTotal(p.items, p.set.ShippingFeeMinor)
	if err != nil {
		return p, err
	}
	if p.cycle, err = q.PinShopSubscriptionCycle(ctx, cycle.ID, p.set.ID, p.address.ID, amount); err != nil {
		return p, fmt.Errorf("shopsub: pin cycle %d: %w", cycle.CycleNo, err)
	}
	return p, nil
}

// openLink asks the provider for the page of a slot and stores it. A live
// page is returned as is. A failed or lost call leaves the attempt in
// link_creating: the next call retries with the same reference.
func (s *Service) openLink(ctx context.Context, slot linkSlot, ch LinkChannel, returnURL string, byOutcome bool, actor Actor) (PayLink, error) {
	link := PayLink{ChargeID: slot.charge.ID}
	if slot.order.ExpiresAt != nil {
		link.ExpiresAt = slot.order.ExpiresAt.Add(-LinkHoldExtra)
	}
	if slot.charge.State == ChargeLinkOpen && slot.intent.HostedCheckoutURL != nil && *slot.intent.HostedCheckoutURL != "" {
		link.URL = *slot.intent.HostedCheckoutURL
		return link, nil
	}
	if slot.charge.State != ChargeLinkCreating {
		return link, nil
	}
	page, err := s.o.Links.StartLinkPage(ctx, LinkPageRequest{
		OrgID: slot.order.OrgID, ChannelID: ch.ChannelID, Reference: slot.charge.ID.String(), Order: slot.order,
		Locale: slot.locale, OrgName: ch.OrgName, ReturnURL: returnURL, ReturnByOutcome: byOutcome, ExpiresAt: link.ExpiresAt,
	})
	if err != nil {
		s.o.Logger.Warn("shop subscription: the payment page could not be created; the attempt stays in link_creating",
			slog.String("charge_id", slot.charge.ID.String()), slog.String("error", err.Error()))
		if e, ok := AsError(err); ok {
			return link, e
		}
		return link, ErrPaymentPageUnavailable
	}
	if page.Reference != slot.charge.ID.String() || strings.TrimSpace(page.URL) == "" {
		s.o.Logger.Error("shop subscription: the provider filed the payment page under another reference",
			slog.String("charge_id", slot.charge.ID.String()))
		return link, ErrPaymentPageUnavailable
	}
	opened := false
	if err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		opened, err = storeLinkPageTx(ctx, tx, slot, page.URL, actor)
		return err
	}); err != nil {
		return link, err
	}
	if !opened {
		// The attempt moved on while the page was being created (its closing
		// was asked for by a cancellation or a pause, S5 review): the page is
		// never handed out; the sweep closes it at the provider.
		e := *ErrCycleBusy
		e.Details = map[string]any{"charge_id": slot.charge.ID.String()}
		return PayLink{ChargeID: slot.charge.ID}, &e
	}
	link.URL = page.URL
	return link, nil
}

// storeLinkPageTx records the page of a slot: lock order intent →
// subscription → cycle → attempt (spec 73 §5.1). An attempt that moved on in
// the meantime (paid already, its closing asked for) only gets its page URL
// filled, and opened is false: such a page is never handed out.
func storeLinkPageTx(ctx context.Context, tx pgx.Tx, slot linkSlot, url string, actor Actor) (opened bool, err error) {
	q := gen.New(tx)
	if _, err := q.GetPaymentIntentByIDForUpdate(ctx, slot.intent.ID); err != nil {
		return false, err
	}
	ref, err := q.GetShopSubscriptionChargeRef(ctx, slot.charge.ID, slot.order.OrgID)
	if err != nil {
		return false, err
	}
	if _, err := lockSubscription(ctx, q, ref.SubscriptionID, ref.OrgID); err != nil {
		return false, err
	}
	if _, err := q.GetShopSubscriptionCycleForUpdate(ctx, ref.CycleID, ref.SubscriptionID); err != nil {
		return false, err
	}
	charge, err := q.GetShopSubscriptionChargeForUpdate(ctx, ref.ChargeID, ref.CycleID)
	if err != nil {
		return false, err
	}
	if _, err := q.SetPaymentIntentHostedURL(ctx, slot.intent.ID, url); err != nil {
		return false, err
	}
	switch charge.State {
	case ChargeLinkOpen:
		return true, nil
	case ChargeLinkCreating:
	default:
		return false, nil
	}
	if _, err := q.SetShopSubscriptionChargeState(ctx, charge.ID, ChargeLinkCreating, ChargeLinkOpen, false); err != nil {
		return false, err
	}
	// A page the buyer opened themselves (checkout, pay now, resume) is in
	// front of them already; a page the sweep or an operator opened is
	// e-mailed (spec 73 §6.1 step 3).
	if actor.Type != ActorBuyer {
		var ends *time.Time
		if slot.order.ExpiresAt != nil {
			e := slot.order.ExpiresAt.Add(-LinkHoldExtra)
			ends = &e
		}
		queuePayLinkLettersTx(ctx, tx, ref.SubscriptionID, ref.OrgID, charge.ID, ends, time.Now())
	}
	return true, Append(ctx, q, Event{SubscriptionID: ref.SubscriptionID, Kind: EventLinkOpened, Actor: actor, Data: map[string]any{
		"charge_id": charge.ID.String(), "cycle_id": ref.CycleID.String(),
	}})
}

// inTx runs fn on a fresh transaction and commits it.
func (s *Service) inTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := s.o.DB.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
