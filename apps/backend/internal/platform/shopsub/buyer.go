package shopsub

// buyer.go — what the buyer's routes (spec 73 §8, stage S6b) need of the
// core: the published plan by its slug, the reads of the subscriber's page,
// and the buyer's changes on a transaction of their own. Every change goes
// through the same core functions an operator's does (SkipTx, SaveItemsTx,
// SaveAddressTx, Cancel, Resume, StartCyclePayLink); nothing here decides
// money on its own.

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Channels of the buyer's own changes (journal).
const (
	ChannelBuyerLink    = "buyer_link"
	ChannelBuyerSession = "buyer_session"
)

// EventOldCardRemoved is the journal entry of "delete the old card".
const EventOldCardRemoved = "old_card_removed"

// Buyer refusals.
var (
	ErrNothingToPay = newErr(http.StatusConflict, "shop_subscription.transition_refused",
		"there is nothing to pay now, or a payment is already under way")
	ErrNoOldCard = newErr(http.StatusConflict, "shop_subscription.transition_refused",
		"there is no old card to delete: it is removed only while a new card waits for its first charge")
)

const activePlanBySlug = `SELECT id FROM shop_subscription_plans
WHERE org_id = $1 AND slug = $2 AND state = 'active'`

// ActivePlanBySlug reads a published (active) plan of an organization;
// ErrPlanNotFound for a draft, an archived plan or another slug.
func ActivePlanBySlug(ctx context.Context, db gen.DBTX, orgID uuid.UUID, slug string) (gen.ShopSubscriptionPlanRow, error) {
	slug = strings.TrimSpace(slug)
	if slug == "" || len(slug) > 200 {
		return gen.ShopSubscriptionPlanRow{}, ErrPlanNotFound
	}
	var id uuid.UUID
	if err := db.QueryRow(ctx, activePlanBySlug, orgID, slug).Scan(&id); err != nil {
		if isNoRows(err) {
			return gen.ShopSubscriptionPlanRow{}, ErrPlanNotFound
		}
		return gen.ShopSubscriptionPlanRow{}, err
	}
	plan, err := gen.New(db).GetShopSubscriptionPlan(ctx, id, orgID)
	if isNoRows(err) {
		return gen.ShopSubscriptionPlanRow{}, ErrPlanNotFound
	}
	return plan, err
}

// PlanItems lists the goods a plan offers, in order.
func (s *Service) PlanItems(ctx context.Context, planID uuid.UUID) ([]gen.ShopSubscriptionPlanItemRow, error) {
	if err := s.wired(); err != nil {
		return nil, err
	}
	return gen.New(s.o.DB).ListShopSubscriptionPlanItems(ctx, planID)
}

// Plan reads a subscription's plan.
func (s *Service) Plan(ctx context.Context, sub gen.ShopSubscriptionRow) (gen.ShopSubscriptionPlanRow, error) {
	if err := s.wired(); err != nil {
		return gen.ShopSubscriptionPlanRow{}, err
	}
	return gen.New(s.o.DB).GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
}

// ActivePlan reads a published plan of an organization by its slug.
func (s *Service) ActivePlan(ctx context.Context, orgID uuid.UUID, slug string) (gen.ShopSubscriptionPlanRow, error) {
	if err := s.wired(); err != nil {
		return gen.ShopSubscriptionPlanRow{}, err
	}
	return ActivePlanBySlug(ctx, s.o.DB, orgID, slug)
}

// Organizer is the organization's name and contact for the subscriber's
// page (the shop's own contact, when it has one, is the caller's).
func (s *Service) Organizer(ctx context.Context, orgID uuid.UUID) (name, email, phone string, err error) {
	if err := s.wired(); err != nil {
		return "", "", "", err
	}
	org, err := gen.New(s.o.DB).GetOrganizationByID(ctx, orgID)
	if err != nil {
		return "", "", "", err
	}
	if org.ContactEmail != nil {
		email = *org.ContactEmail
	}
	if org.ContactPhone != nil {
		phone = *org.ContactPhone
	}
	return org.Name, email, phone, nil
}

// SubscriptionByLink loads the subscription of a checked letter link.
func (s *Service) SubscriptionByLink(ctx context.Context, l SignedLink) (gen.ShopSubscriptionRow, error) {
	if err := s.wired(); err != nil {
		return gen.ShopSubscriptionRow{}, err
	}
	return SubscriptionByLink(ctx, s.o.DB, l)
}

// VerifyCode checks the e-mailed code of a subscription (VerifyCode).
func (s *Service) VerifyCode(ctx context.Context, subscriptionID uuid.UUID, code string) error {
	if err := s.wired(); err != nil {
		return err
	}
	return VerifyCode(ctx, s.o.DB, subscriptionID, code, s.o.Now())
}

// Subscription re-reads a subscription.
func (s *Service) Subscription(ctx context.Context, orgID, id uuid.UUID) (gen.ShopSubscriptionRow, error) {
	if err := s.wired(); err != nil {
		return gen.ShopSubscriptionRow{}, err
	}
	sub, err := gen.New(s.o.DB).GetShopSubscription(ctx, id, orgID)
	if isNoRows(err) {
		return sub, ErrNotFound
	}
	return sub, err
}

// Pool is the service's database (nil when not wired).
func (s *Service) Pool() DB {
	if s == nil {
		return nil
	}
	return s.o.DB
}

// Now is the service's clock.
func (s *Service) Now() time.Time {
	if s == nil {
		return time.Now()
	}
	return s.o.Now()
}

func (s *Service) wired() error {
	if s == nil || s.o.DB == nil {
		return errors.New("shopsub: the subscription service is not wired")
	}
	return nil
}

// Skip skips a cycle on a transaction of its own (SkipTx).
func (s *Service) Skip(ctx context.Context, in SkipInput) (SkipResult, error) {
	if err := s.wired(); err != nil {
		return SkipResult{}, err
	}
	if in.Now.IsZero() {
		in.Now = s.o.Now()
	}
	var res SkipResult
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		res, err = SkipTx(ctx, tx, in)
		return err
	})
	return res, err
}

// Unskip takes a skip back on a transaction of its own (UnskipTx).
func (s *Service) Unskip(ctx context.Context, in SkipInput) (SkipResult, error) {
	if err := s.wired(); err != nil {
		return SkipResult{}, err
	}
	if in.Now.IsZero() {
		in.Now = s.o.Now()
	}
	var res SkipResult
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		res, err = UnskipTx(ctx, tx, in)
		return err
	})
	return res, err
}

// SaveItems writes a new box version on a transaction of its own
// (SaveItemsTx).
func (s *Service) SaveItems(ctx context.Context, in SaveItemsInput) (SaveItemsResult, error) {
	if err := s.wired(); err != nil {
		return SaveItemsResult{}, err
	}
	if in.Now.IsZero() {
		in.Now = s.o.Now()
	}
	var res SaveItemsResult
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		res, err = SaveItemsTx(ctx, tx, in)
		return err
	})
	return res, err
}

// SaveAddress writes a new address version on a transaction of its own
// (SaveAddressTx).
func (s *Service) SaveAddress(ctx context.Context, in SaveAddressInput) (SaveAddressResult, error) {
	if err := s.wired(); err != nil {
		return SaveAddressResult{}, err
	}
	if in.Now.IsZero() {
		in.Now = s.o.Now()
	}
	var res SaveAddressResult
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		res, err = SaveAddressTx(ctx, tx, in)
		return err
	})
	return res, err
}

// RemoveOldCard retires the active card while a new (pending) card waits for
// its first charge (spec 73 §3.3 "delete the old card"): the retries of the
// cycle then never fall back to it. The card becomes replaced; its provider
// token goes with the subscription's other cards (token_cleanup.go).
func (s *Service) RemoveOldCard(ctx context.Context, orgID, subscriptionID uuid.UUID, actor Actor, channel string) error {
	if err := s.wired(); err != nil {
		return err
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		sub, err := lockSubscription(ctx, q, subscriptionID, orgID)
		if err != nil {
			return err
		}
		pending, active, err := liveCardsTx(ctx, q, sub.ID)
		if err != nil {
			return err
		}
		if pending == nil || active == nil {
			return ErrNoOldCard
		}
		if err := q.SetShopSubscriptionCardState(ctx, active.ID, CardReplaced); err != nil {
			return err
		}
		return Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventOldCardRemoved, Actor: actor, Channel: channel,
			Data: map[string]any{"card_id": active.ID.String(), "card_mask": active.CardMask, "pending_card_id": pending.ID.String()}})
	})
}

// PayNowRequest is the buyer's "pay now" of a running subscription.
type PayNowRequest struct {
	OrgID          uuid.UUID
	SubscriptionID uuid.UUID
	Actor          Actor
	// ReturnURL is where the payment page sends the buyer back (already
	// checked by the caller).
	ReturnURL string
}

// PayNow opens (or returns) the payment link of the month that is due: the
// oldest cycle whose charge time passed and that still waits for money
// (scheduled, dunning) or whose link is open. ErrNothingToPay otherwise.
func (s *Service) PayNow(ctx context.Context, req PayNowRequest) (PayLink, error) {
	if err := s.wired(); err != nil {
		return PayLink{}, err
	}
	q := gen.New(s.o.DB)
	sub, err := q.GetShopSubscription(ctx, req.SubscriptionID, req.OrgID)
	if isNoRows(err) {
		return PayLink{}, ErrNotFound
	}
	if err != nil {
		return PayLink{}, err
	}
	switch sub.Status {
	case StatusActive, StatusPastDue, StatusPendingPayment:
	default:
		return PayLink{}, ErrNothingToPay
	}
	cycles, err := q.ListShopSubscriptionCycles(ctx, sub.ID)
	if err != nil {
		return PayLink{}, err
	}
	now := s.o.Now()
	var due *gen.ShopSubscriptionCycleRow
	for i := range cycles {
		c := cycles[i]
		payable := c.State == CycleDunning || c.State == CycleLinkOpen || (c.State == CycleScheduled && !c.ChargeAt.After(now))
		if payable && (due == nil || c.ChargeAt.Before(due.ChargeAt)) {
			due = &cycles[i]
		}
	}
	if due == nil {
		return PayLink{}, ErrNothingToPay
	}
	return s.StartCyclePayLink(ctx, PayLinkRequest{OrgID: req.OrgID, SubscriptionID: sub.ID, CycleID: due.ID,
		Actor: req.Actor, ReturnURL: req.ReturnURL})
}

// ─────────────────────────────────────────────────────────────────────────────
// The subscriber's page
// ─────────────────────────────────────────────────────────────────────────────

// BuyerCycle is one month as the buyer sees it.
type BuyerCycle struct {
	Cycle           gen.ShopSubscriptionCycleRow
	Set             *gen.ShopSubscriptionItemSetRow
	Items           []gen.ShopSubscriptionItemRow
	Address         *gen.ShopSubscriptionAddressRow
	ReceiptStatus   string
	ReceiptURL      string
	FulfillmentStep string
	CanSkip         bool
	CanUnskip       bool
}

// BuyerBox is a version of the box with its positions and total.
type BuyerBox struct {
	Set   gen.ShopSubscriptionItemSetRow
	Items []gen.ShopSubscriptionItemRow
	Total int64
}

// BuyerView is everything the subscriber's page shows of one subscription.
type BuyerView struct {
	Subscription gen.ShopSubscriptionRow
	Plan         gen.ShopSubscriptionPlanRow
	CurrentBox   *BuyerBox
	NextBox      *BuyerBox
	Address      *gen.ShopSubscriptionAddressRow
	NextAddress  *gen.ShopSubscriptionAddressRow
	NextCycle    *BuyerCycle
	History      []BuyerCycle
	Card         *gen.ShopSubscriptionCardRow
	PendingCard  *gen.ShopSubscriptionCardRow
	SkipsLeft    int
}

// LoadBuyerView reads the page of one subscription. Read-only, on the pool.
func (s *Service) LoadBuyerView(ctx context.Context, sub gen.ShopSubscriptionRow) (BuyerView, error) {
	if err := s.wired(); err != nil {
		return BuyerView{}, err
	}
	q := gen.New(s.o.DB)
	v := BuyerView{Subscription: sub}
	var err error
	if v.Plan, err = q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID); err != nil {
		return BuyerView{}, err
	}
	loc, err := LoadLocation(v.Plan.Timezone)
	if err != nil {
		return BuyerView{}, err
	}
	now := s.o.Now()
	cycles, err := q.ListShopSubscriptionCycles(ctx, sub.ID)
	if err != nil {
		return BuyerView{}, err
	}
	skips, err := q.ListShopSubscriptionSkips(ctx, sub.ID)
	if err != nil {
		return BuyerView{}, err
	}
	v.SkipsLeft = int(v.Plan.MaxSkipsPerYear) - CountedSkipsInYear(skips, now.In(loc).Year())
	if v.SkipsLeft < 0 {
		v.SkipsLeft = 0
	}
	running := sub.Status == StatusActive || sub.Status == StatusPastDue

	// The nearest month: the earliest cycle that is not over yet.
	nextIdx := -1
	for i, c := range cycles {
		open := !CycleFinal(c.State) && c.State != CycleSkipped
		if c.State == CycleSkipped && c.ChargeAt.After(now) {
			open = true
		}
		if open && (nextIdx < 0 || c.ChargeAt.Before(cycles[nextIdx].ChargeAt)) {
			nextIdx = i
		}
	}
	for i := len(cycles) - 1; i >= 0; i-- {
		bc, err := s.buyerCycle(ctx, q, sub, v.Plan, loc, cycles[i], now, running, v.SkipsLeft)
		if err != nil {
			return BuyerView{}, err
		}
		if i == nextIdx {
			v.NextCycle = &bc
			continue
		}
		v.History = append(v.History, bc)
	}

	// The box and the address in force for the nearest cycle, and the
	// versions that start later.
	at := sub.CycleSeq
	if v.NextCycle != nil {
		at = v.NextCycle.Cycle.CycleNo
	} else if at < 1 {
		at = 1
	}
	if v.CurrentBox, err = boxAt(ctx, q, sub.ID, at); err != nil {
		return BuyerView{}, err
	}
	if latest, err := boxAt(ctx, q, sub.ID, math.MaxInt32); err != nil {
		return BuyerView{}, err
	} else if latest != nil && (v.CurrentBox == nil || latest.Set.ID != v.CurrentBox.Set.ID) {
		v.NextBox = latest
	}
	if a, err := q.GetShopSubscriptionAddressAt(ctx, sub.ID, at); err == nil {
		v.Address = &a
	} else if !isNoRows(err) {
		return BuyerView{}, err
	}
	if a, err := q.GetShopSubscriptionAddressAt(ctx, sub.ID, math.MaxInt32); err == nil {
		if v.Address == nil || a.ID != v.Address.ID {
			v.NextAddress = &a
		}
	} else if !isNoRows(err) {
		return BuyerView{}, err
	}
	for _, st := range []string{CardActive, CardPending} {
		c, err := q.GetShopSubscriptionCardInState(ctx, sub.ID, st)
		if isNoRows(err) {
			continue
		}
		if err != nil {
			return BuyerView{}, err
		}
		if st == CardActive {
			v.Card = &c
		} else {
			v.PendingCard = &c
		}
	}
	return v, nil
}

func boxAt(ctx context.Context, q *gen.Queries, subID uuid.UUID, cycleNo int32) (*BuyerBox, error) {
	set, err := q.GetShopSubscriptionItemSetAt(ctx, subID, cycleNo)
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	items, err := q.ListShopSubscriptionItems(ctx, set.ID)
	if err != nil {
		return nil, err
	}
	total, err := BoxTotal(items, set.ShippingFeeMinor)
	if err != nil {
		return nil, err
	}
	return &BuyerBox{Set: set, Items: items, Total: total}, nil
}

const cycleOrderOf = `SELECT shop_order_id FROM shop_subscription_charges
WHERE cycle_id = $1
ORDER BY (id = $2) DESC, (state = 'succeeded') DESC, created_at DESC
LIMIT 1`

func (s *Service) buyerCycle(ctx context.Context, q *gen.Queries, sub gen.ShopSubscriptionRow, plan gen.ShopSubscriptionPlanRow,
	loc *time.Location, c gen.ShopSubscriptionCycleRow, now time.Time, running bool, skipsLeft int) (BuyerCycle, error) {
	bc := BuyerCycle{Cycle: c}
	setID, addrID := c.ItemSetID, c.AddressID
	if setID != nil {
		set, err := q.GetShopSubscriptionItemSetByID(ctx, *setID, sub.ID)
		if err != nil {
			return bc, err
		}
		bc.Set = &set
	} else if set, err := q.GetShopSubscriptionItemSetAt(ctx, sub.ID, c.CycleNo); err == nil {
		bc.Set = &set
	} else if !isNoRows(err) {
		return bc, err
	}
	if bc.Set != nil {
		items, err := q.ListShopSubscriptionItems(ctx, bc.Set.ID)
		if err != nil {
			return bc, err
		}
		bc.Items = items
	}
	if addrID != nil {
		a, err := q.GetShopSubscriptionAddressByID(ctx, *addrID, sub.ID)
		if err != nil {
			return bc, err
		}
		bc.Address = &a
	} else if a, err := q.GetShopSubscriptionAddressAt(ctx, sub.ID, c.CycleNo); err == nil {
		bc.Address = &a
	} else if !isNoRows(err) {
		return bc, err
	}
	credited := uuid.Nil
	if c.CreditedChargeID != nil {
		credited = *c.CreditedChargeID
	}
	var orderID uuid.UUID
	err := s.o.DB.QueryRow(ctx, cycleOrderOf, c.ID, credited).Scan(&orderID)
	switch {
	case err == nil:
		o, err := q.GetShopOrder(ctx, orderID, sub.OrgID)
		if err != nil && !isNoRows(err) {
			return bc, err
		}
		if err == nil {
			if o.FulfillmentStep != nil {
				bc.FulfillmentStep = *o.FulfillmentStep
			}
			bc.ReceiptStatus, bc.ReceiptURL = receiptOf(o)
		}
	case !errors.Is(err, pgx.ErrNoRows):
		return bc, err
	}
	if running {
		bc.CanSkip = c.State == CycleScheduled && skipsLeft > 0 && SkipAllowedAt(now, c.ChargeAt, loc, int(plan.SkipNoticeDays))
		bc.CanUnskip = c.State == CycleSkipped && SkipAllowedAt(now, c.ChargeAt, loc, int(plan.SkipNoticeDays))
	}
	return bc, nil
}

// receiptOf reads the receipt state an attempt's order carries in its
// metadata (spec 73 §6.6): receipt_status and receipt_url. A paid order
// without them waits for its receipt.
func receiptOf(o gen.ShopOrderRow) (string, string) {
	var m struct {
		Status string `json:"receipt_status"`
		URL    string `json:"receipt_url"`
	}
	if len(o.Metadata) > 0 {
		_ = json.Unmarshal(o.Metadata, &m)
	}
	if m.Status == "" && o.PaidAt != nil {
		m.Status = "pending"
	}
	// Only an https address is ever handed to the page: the metadata is the
	// provider's, and a javascript: or plain-http link must not become a button.
	if u, err := url.Parse(strings.TrimSpace(m.URL)); err != nil || u.Scheme != "https" || u.Host == "" {
		m.URL = ""
	}
	return m.Status, m.URL
}
