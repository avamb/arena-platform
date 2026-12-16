package shopsub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// Consent is the buyer's agreement to the recurring charge (spec 73 §10.1).
type Consent struct {
	At           time.Time
	TermsVersion int32
	// TextSHA256 is the hex SHA-256 of the exact text the buyer agreed to,
	// with the amount and the day in it.
	TextSHA256 string
	// IPHash is the salted hash of the buyer's address ("" when unknown).
	IPHash string
}

// StartInput is one "subscribe" of the storefront.
type StartInput struct {
	OrgID  uuid.UUID
	PlanID uuid.UUID
	// IdemKey is the storefront's Idempotency-Key; RequestSHA256 the
	// fingerprint of the request (RequestFingerprint).
	IdemKey       string
	RequestSHA256 string
	BuyerName     string
	BuyerEmail    string
	BuyerPhone    string
	CustomerID    *uuid.UUID
	Locale        string
	BoxSize       int
	Items         []ItemChoice
	Address       AddressInput
	// AgeConfirmedMin is the age the buyer confirmed ("I am N or older"); it
	// must reach the plan's min_age.
	AgeConfirmedMin int16
	Consent         Consent
	// PaymentMode is token (default) or link.
	PaymentMode string
	// ExpectedTotal is the monthly total the buyer confirmed (nil skips it).
	ExpectedTotal *int64
	Now           time.Time
}

// StartResult is the subscription, its first cycle and whether the call
// replayed an earlier one with the same key.
type StartResult struct {
	Subscription gen.ShopSubscriptionRow
	Cycle        gen.ShopSubscriptionCycleRow
	Replayed     bool
}

// Start refusals.
var (
	ErrStartKeyReused = newErr(http.StatusConflict, "shop_subscription.idempotency_key_reused",
		"this request key was already used for a different subscription request")
	ErrStartKeyMissing = newErr(http.StatusBadRequest, "shop_subscription.idempotency_key_required",
		"send an Idempotency-Key header of 8-200 characters")
	ErrPlanNotFound = newErr(http.StatusNotFound, "shop_subscription.plan_not_found", "plan not found")
	ErrAgeRequired  = newErr(http.StatusUnprocessableEntity, "shop_subscription.age_confirmation_required",
		"confirm that you are old enough to subscribe to this plan")
	ErrConsentRequired = newErr(http.StatusUnprocessableEntity, "shop_subscription.consent_required",
		"agree to the monthly charge to subscribe")
	ErrInvalidBuyer = newErr(http.StatusUnprocessableEntity, "shop_subscription.invalid_buyer",
		"the buyer needs a name and a valid e-mail address")
	ErrCurrencyChanged = newErr(http.StatusConflict, "shop_subscription.currency_changed",
		"the shop's currency no longer matches the plan")
)

// RequestFingerprint is the hex SHA-256 of the request parts, each separated
// by a NUL so "ab"+"c" never equals "a"+"bc".
func RequestFingerprint(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Start creates a subscription on the caller's transaction, once per
// Idempotency-Key (spec 73 §3.2): the key is locked first, so two equal
// requests serialize; the same key with the same fingerprint answers the
// first subscription and its first cycle (Replayed), a different fingerprint
// is ErrStartKeyReused. A new subscription starts in pending_payment with the
// box and the address as version 1 and cycle 1 due now; no payment is made
// here (the payment link is the next stage).
func Start(ctx context.Context, tx pgx.Tx, in StartInput) (StartResult, error) {
	in.IdemKey = strings.TrimSpace(in.IdemKey)
	if n := utf8.RuneCountInString(in.IdemKey); n < 8 || n > 200 {
		return StartResult{}, ErrStartKeyMissing
	}
	if in.RequestSHA256 == "" {
		return StartResult{}, ErrStartKeyMissing
	}
	q := gen.New(tx)
	if err := q.LockShopSubscriptionStart(ctx, in.OrgID, in.IdemKey); err != nil {
		return StartResult{}, err
	}
	prev, err := q.GetShopSubscriptionStart(ctx, in.OrgID, in.IdemKey)
	switch {
	case err == nil:
		if prev.RequestSHA256 != in.RequestSHA256 {
			return StartResult{}, ErrStartKeyReused
		}
		return replayStart(ctx, q, in.OrgID, prev.SubscriptionID)
	case !errors.Is(err, pgx.ErrNoRows):
		return StartResult{}, err
	}

	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	plan, err := q.GetShopSubscriptionPlan(ctx, in.PlanID, in.OrgID)
	if isNoRows(err) || (err == nil && plan.State != PlanActive) {
		return StartResult{}, ErrPlanNotFound
	}
	if err != nil {
		return StartResult{}, err
	}
	loc, err := LoadLocation(plan.Timezone)
	if err != nil {
		return StartResult{}, err
	}
	settings, err := q.GetShopSettings(ctx, in.OrgID)
	if isNoRows(err) || (err == nil && !settings.Enabled) {
		return StartResult{}, ErrPlanNotFound
	}
	if err != nil {
		return StartResult{}, err
	}
	if settings.Currency != plan.Currency {
		return StartResult{}, ErrCurrencyChanged
	}

	name, email := strings.TrimSpace(in.BuyerName), strings.TrimSpace(in.BuyerEmail)
	emailNorm := strings.ToLower(email)
	if name == "" || utf8.RuneCountInString(name) > shop.MaxShortTextLen || !plausibleEmail(emailNorm) {
		return StartResult{}, ErrInvalidBuyer
	}
	if plan.MinAge != nil && in.AgeConfirmedMin < *plan.MinAge {
		return StartResult{}, ErrAgeRequired
	}
	if in.Consent.TextSHA256 == "" || in.Consent.TermsVersion != plan.TermsVersion || in.Consent.At.IsZero() {
		return StartResult{}, ErrConsentRequired
	}
	mode := in.PaymentMode
	if mode == "" {
		mode = PaymentToken
	}
	if mode != PaymentToken && mode != PaymentLink {
		return StartResult{}, newErr(http.StatusUnprocessableEntity, "shop_subscription.invalid_payment_mode", "payment_mode is token or link")
	}
	addr, err := NormalizeAddress(in.Address, name, plan)
	if err != nil {
		return StartResult{}, err
	}
	planVariants, current, err := planPrices(ctx, q, plan)
	if err != nil {
		return StartResult{}, err
	}
	items, err := BuildItems(plan, planVariants, in.BoxSize, in.Items, current, nil)
	if err != nil {
		return StartResult{}, err
	}
	total, err := BoxTotal(items, plan.ShippingFeeMinor)
	if err != nil {
		return StartResult{}, err
	}
	if in.ExpectedTotal != nil && *in.ExpectedTotal != total {
		e := *ErrPriceChanged
		e.Details = map[string]any{"total_minor": total}
		return StartResult{}, &e
	}
	if total > plan.MaxCycleMinor {
		return StartResult{}, ErrOverLimit
	}

	ageMin := in.AgeConfirmedMin
	if plan.MinAge != nil && ageMin < *plan.MinAge {
		ageMin = *plan.MinAge
	}
	sub, err := q.InsertShopSubscription(ctx, gen.InsertShopSubscriptionParams{
		OrgID: in.OrgID, PlanID: plan.ID, Status: StatusPendingPayment, PaymentMode: mode, Currency: plan.Currency,
		CustomerID: in.CustomerID, BuyerName: name, BuyerEmail: email, BuyerPhone: strings.TrimSpace(in.BuyerPhone),
		BuyerEmailNorm: emailNorm, Locale: NormalizeLocale(in.Locale), AnchorDay: int16(AnchorDayOf(now, loc)), //nolint:gosec // <= 28
		AgeConfirmedAt: now, AgeConfirmedMin: ageMin,
		ConsentAt: in.Consent.At, ConsentTermsVersion: in.Consent.TermsVersion,
		ConsentTextSHA256: in.Consent.TextSHA256, ConsentIPHash: in.Consent.IPHash,
	})
	if err != nil {
		return StartResult{}, err
	}
	// Lock the box's variants and the plan's gift (FOR UPDATE, id order)
	// BEFORE the positions reference them. The position insert takes FOR KEY
	// SHARE on each variant through its foreign key, and the first cycle's
	// order (reserveLinkSlotTx -> PlaceSubscriptionOrderTx) then locks the
	// same variants FOR UPDATE: two subscribes of the same box would each
	// hold the KEY SHARE the other's FOR UPDATE waits for (40P01). Taken
	// first, the second subscribe simply waits here; the later lock of the
	// order re-takes rows this transaction already holds.
	lockIDs := make([]uuid.UUID, 0, len(items)+1)
	for _, it := range items {
		lockIDs = append(lockIDs, it.VariantID)
	}
	if plan.GiftVariantID != nil {
		lockIDs = append(lockIDs, *plan.GiftVariantID)
	}
	if err := q.LockShopVariantRows(ctx, in.OrgID, lockIDs); err != nil {
		return StartResult{}, err
	}
	set, err := q.InsertShopSubscriptionItemSet(ctx, sub.ID, 1, int16(in.BoxSize), plan.ShippingFeeMinor) //nolint:gosec // box size <= 48
	if err != nil {
		return StartResult{}, err
	}
	for i := range items {
		items[i].ItemSetID = set.ID
		if err := q.InsertShopSubscriptionItem(ctx, items[i]); err != nil {
			return StartResult{}, err
		}
	}
	addr.SubscriptionID, addr.FromCycleNo = sub.ID, 1
	if _, err := q.InsertShopSubscriptionAddress(ctx, addr); err != nil {
		return StartResult{}, err
	}
	actor := Actor{Type: ActorBuyer}
	if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventCreated, Actor: actor, Data: map[string]any{
		"plan_id": plan.ID.String(), "box_size": in.BoxSize, "total_minor": total, "currency": plan.Currency,
		"payment_mode": mode, "terms_version": in.Consent.TermsVersion, "consent_text_sha256": in.Consent.TextSHA256,
		"age_confirmed_min": ageMin,
	}}); err != nil {
		return StartResult{}, err
	}
	cycle, err := CreateCycleTx(ctx, tx, sub, PeriodMonthOf(now, loc), now, actor)
	if err != nil {
		return StartResult{}, err
	}
	if err := q.InsertShopSubscriptionStart(ctx, in.OrgID, in.IdemKey, in.RequestSHA256, sub.ID); err != nil {
		return StartResult{}, err
	}
	// CreateCycleTx moved cycle_seq: answer the row as it is now.
	sub, err = q.GetShopSubscription(ctx, sub.ID, in.OrgID)
	if err != nil {
		return StartResult{}, err
	}
	return StartResult{Subscription: sub, Cycle: cycle}, nil
}

// replayStart answers the subscription an earlier start created and its first
// cycle.
func replayStart(ctx context.Context, q *gen.Queries, orgID, subID uuid.UUID) (StartResult, error) {
	sub, err := q.GetShopSubscription(ctx, subID, orgID)
	if err != nil {
		return StartResult{}, err
	}
	cycles, err := q.ListShopSubscriptionCycles(ctx, subID)
	if err != nil {
		return StartResult{}, err
	}
	res := StartResult{Subscription: sub, Replayed: true}
	if len(cycles) > 0 {
		res.Cycle = cycles[0]
	}
	return res, nil
}

// plausibleEmail is the shape check of an e-mail address: one @, something on
// both sides, a dot in the domain, no spaces.
func plausibleEmail(e string) bool {
	if e == "" || len(e) > 254 || strings.ContainsAny(e, " \t\r\n") {
		return false
	}
	at := strings.LastIndex(e, "@")
	if at <= 0 || at == len(e)-1 || strings.Count(e, "@") != 1 {
		return false
	}
	return strings.Contains(e[at+1:], ".")
}

// GiftKeys are the buyer keys that claim the first-subscription gift, e-mail
// first: "e:" + lower(trim(email)) and, when the phone parses, "p:" + E.164
// (spec 73 §3.7). phoneE164 is the phone as customers.NormalizePhone gives
// it, "" when the buyer has none.
func GiftKeys(emailNorm, phoneE164 string) []string {
	keys := []string{"e:" + strings.ToLower(strings.TrimSpace(emailNorm))}
	if p := strings.TrimSpace(phoneE164); p != "" {
		keys = append(keys, "p:"+p)
	}
	return keys
}
