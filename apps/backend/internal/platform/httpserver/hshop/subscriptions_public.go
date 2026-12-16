// subscriptions_public.go - the buyer's side of the shop subscription (spec
// 08_architecture/73 §8, stage S6b) under /v1/public/shop. No JWT: who may do
// what is decided here from three proofs (§8.2):
//
//   - the signed letter link (X-Subscription-Link): look, skip, take a skip
//     back, cancel, ask for a code;
//   - the same link with the e-mailed code (X-Subscription-Code): also the
//     box, the address, a new card, removing the old card, resume, pay now
//     and revoking the links;
//   - a session from the e-mail sign-in (Authorization: Bearer): everything
//     the code allows, for every subscription of that address in that
//     organization (subscription_id picks one).
//
// An organization without a published (active) plan has nothing here: the
// plan and subscribe routes answer 404 shop_subscription.plan_not_found, the
// sign-in answers 202 and sends nothing (no subscription), and a page link
// exists only for a subscription that was made. Every money decision is the
// core's (shopsub); these handlers only check access and shape the answers.

package hshop

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
)

// Headers of the buyer's proofs.
const (
	headerSubscriptionLink = "X-Subscription-Link"
	headerSubscriptionCode = "X-Subscription-Code"
)

// initSubscriptions builds the subscription core of the handler from the
// options the server gives (the worker's own), with this handler's payment
// pages as the link starter.
func (h *Handler) initSubscriptions() {
	h.links = shopsub.NewLinkSigner(h.o.SubscriptionLinkKey)
	if h.o.Subscriptions == nil || h.o.Subscriptions.DB == nil {
		return
	}
	so := *h.o.Subscriptions
	so.Links = h.SubscriptionLinks()
	if so.Shop == nil {
		so.Shop = h.o.Service
	}
	if so.Logger == nil {
		so.Logger = h.o.Logger
	}
	h.subs = shopsub.NewService(so)
}

// subReady answers 503 while the subscription core is not wired.
func (h *Handler) subReady(w http.ResponseWriter, r *http.Request) bool {
	if h.subs == nil || h.subs.Pool() == nil {
		writeErr(w, r, http.StatusServiceUnavailable, "dependency.database_unavailable",
			"subscriptions are not available right now, please try again in a moment")
		return false
	}
	return true
}

// subFail answers a subscription refusal as it is (with its details), and
// anything else like the shop does.
func (h *Handler) subFail(w http.ResponseWriter, r *http.Request, what string, err error) {
	if e, ok := shopsub.AsError(err); ok {
		if e.Status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", strconv.Itoa(int(time.Hour/time.Second)))
		}
		if e.Details != nil {
			httputil.WriteJSON(w, e.Status, httputil.ErrorEnvelopeWithDetails(e.Code, e.Message, r, e.Details))
			return
		}
		writeErr(w, r, e.Status, e.Code, e.Message)
		return
	}
	h.fail(w, r, "subscription "+what, err)
}

// buyer is the actor of every change made on these routes.
var buyer = shopsub.Actor{Type: shopsub.ActorBuyer}

// subAccess is what a request proved.
type subAccess struct {
	sub gen.ShopSubscriptionRow
	// full: a session, or the link with a valid code.
	full    bool
	viaLink bool
	// others are the session's other subscriptions.
	others []gen.ShopSubscriptionRow
}

func (a subAccess) channel() string {
	if a.viaLink {
		return shopsub.ChannelBuyerLink
	}
	return shopsub.ChannelBuyerSession
}

// access resolves the request's proof. needFull asks for a session or the
// link with its code (403 shop_subscription.code_required without one). It
// answers the refusal itself.
func (h *Handler) access(w http.ResponseWriter, r *http.Request, needFull bool) (subAccess, bool) {
	if h.limited(w, r, "") || !h.subReady(w, r) {
		return subAccess{}, false
	}
	ctx := r.Context()
	if bearer, ok := bearerToken(r); ok {
		sess, err := h.subs.AuthenticateSession(ctx, bearer)
		if err != nil {
			h.subFail(w, r, "session", err)
			return subAccess{}, false
		}
		subs, err := h.subs.SessionSubscriptions(ctx, sess)
		if err != nil {
			h.subFail(w, r, "session", err)
			return subAccess{}, false
		}
		a := subAccess{full: true}
		want := strings.TrimSpace(r.URL.Query().Get("subscription_id"))
		found := false
		for _, s := range subs {
			if !found && (want == "" || s.ID.String() == strings.ToLower(want)) {
				a.sub, found = s, true
				continue
			}
			a.others = append(a.others, s)
		}
		if !found {
			h.subFail(w, r, "session", shopsub.ErrNotFound)
			return subAccess{}, false
		}
		return a, true
	}
	raw := strings.TrimSpace(r.Header.Get(headerSubscriptionLink))
	if raw == "" {
		h.subFail(w, r, "link", shopsub.ErrUnauthorized)
		return subAccess{}, false
	}
	link, err := h.links.Parse(raw)
	if err != nil {
		h.subFail(w, r, "link", err)
		return subAccess{}, false
	}
	sub, err := h.subs.SubscriptionByLink(ctx, link)
	if err != nil {
		h.subFail(w, r, "link", err)
		return subAccess{}, false
	}
	a := subAccess{sub: sub, viaLink: true}
	if code := strings.TrimSpace(r.Header.Get(headerSubscriptionCode)); code != "" {
		if err := h.subs.VerifyCode(ctx, sub.ID, code); err != nil {
			h.subFail(w, r, "code", err)
			return subAccess{}, false
		}
		a.full = true
	}
	if needFull && !a.full {
		h.subFail(w, r, "code", shopsub.ErrCodeRequired)
		return subAccess{}, false
	}
	return a, true
}

// bearerToken is the Authorization: Bearer value.
func bearerToken(r *http.Request) (string, bool) {
	v := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(v) < 7 || !strings.EqualFold(v[:7], "bearer ") {
		return "", false
	}
	t := strings.TrimSpace(v[7:])
	return t, t != ""
}

// answerView re-reads the subscription and answers the page.
func (h *Handler) answerView(w http.ResponseWriter, r *http.Request, a subAccess, status int) {
	if v, ok := h.reloadView(w, r, a); ok {
		w.Header().Set("Cache-Control", "no-store")
		httputil.WriteJSON(w, status, v)
	}
}

func (h *Handler) reloadView(w http.ResponseWriter, r *http.Request, a subAccess) (openapi.MyShopSubscription, bool) {
	sub, err := h.subs.Subscription(r.Context(), a.sub.OrgID, a.sub.ID)
	if err != nil {
		h.subFail(w, r, "page", err)
		return openapi.MyShopSubscription{}, false
	}
	a.sub = sub
	v, err := h.myView(r.Context(), a)
	if err != nil {
		h.subFail(w, r, "page", err)
		return openapi.MyShopSubscription{}, false
	}
	return v, true
}

// answerPayment answers the page together with where the buyer goes next.
func (h *Handler) answerPayment(w http.ResponseWriter, r *http.Request, a subAccess, url string) {
	if v, ok := h.reloadView(w, r, a); ok {
		w.Header().Set("Cache-Control", "no-store")
		httputil.WriteJSON(w, http.StatusOK, openapi.MyShopSubscriptionPayment{Subscription: v, PaymentUrl: url})
	}
}

// returnURL checks a return page against the allowed origins ("" is the
// default page). It answers 400 checkout.invalid_return_url itself.
func (h *Handler) returnURL(w http.ResponseWriter, r *http.Request, raw *string) (string, bool) {
	candidate := ""
	if raw != nil {
		candidate = *raw
	}
	base, err := h.o.ReturnPolicy.Resolve(candidate)
	if err != nil {
		h.fail(w, r, "return url", err)
		return "", false
	}
	return base, true
}

// HandlePublicSubscriptionPlan serves GET .../{org_slug}/subscription-plans/{plan_slug}.
func (h *Handler) HandlePublicSubscriptionPlan(w http.ResponseWriter, r *http.Request) {
	if h.limited(w, r, "") || !h.subReady(w, r) {
		return
	}
	ctx := r.Context()
	sf, err := h.o.Service.StorefrontBySlug(ctx, chi.URLParam(r, "org_slug"))
	if err != nil {
		h.subFail(w, r, "plan", shopsub.ErrPlanNotFound)
		return
	}
	plan, err := h.subs.ActivePlan(ctx, sf.Org.ID, chi.URLParam(r, "plan_slug"))
	if err != nil {
		h.subFail(w, r, "plan", err)
		return
	}
	g, err := h.loadGoods(ctx, sf.Org.ID)
	if err != nil {
		h.subFail(w, r, "plan", err)
		return
	}
	out, err := h.publicPlan(ctx, plan, g)
	if err != nil {
		h.subFail(w, r, "plan", err)
		return
	}
	cacheable(w)
	httputil.WriteJSON(w, http.StatusOK, out)
}

// subscribeFingerprint is the request's identity for the Idempotency-Key:
// everything the buyer chose, without the captcha and the return page (a
// retry carries a new captcha token).
func subscribeFingerprint(org uuid.UUID, b openapi.PublicShopSubscribeRequest) string {
	items := make([]string, 0, len(b.Items))
	for _, it := range b.Items {
		items = append(items, uuid.UUID(it.VariantId).String()+"x"+strconv.Itoa(it.Qty))
	}
	sort.Strings(items)
	parts := []string{org.String(), strings.TrimSpace(b.PlanSlug), strconv.Itoa(b.BoxSize), strings.Join(items, ","),
		strings.TrimSpace(b.BuyerName), strings.ToLower(strings.TrimSpace(b.BuyerEmail)), strVal(b.BuyerPhone),
		strVal(b.Address.Name), b.Address.Line1, strVal(b.Address.Line2), b.Address.City, b.Address.Postal,
		strings.ToUpper(strings.TrimSpace(b.Address.Country)), shopsub.NormalizeLocale(strVal(b.Locale)),
		strconv.Itoa(intVal(b.AgeConfirmedMin)), strconv.FormatBool(b.Consent), strconv.Itoa(b.TermsVersion),
		itoa(b.ExpectedTotal), strVal(b.PaymentMode)}
	return shopsub.RequestFingerprint(parts...)
}

// anchorDayAt is the day of the month a subscription started at now is
// charged on (0 when the plan's zone does not load).
func anchorDayAt(plan gen.ShopSubscriptionPlanRow, now time.Time) int {
	if loc, err := shopsub.LoadLocation(plan.Timezone); err == nil {
		return shopsub.AnchorDayOf(now, loc)
	}
	return 0
}

// consentTextSHA256 fingerprints the agreement the buyer gave: the plan's
// terms (version and text), the monthly amount, the currency and the day of
// the month the charge runs on (spec 73 §8.1 item 4).
func consentTextSHA256(plan gen.ShopSubscriptionPlanRow, total int64, day int) string {
	return shopsub.RequestFingerprint("consent", plan.ID.String(), strconv.Itoa(int(plan.TermsVersion)), plan.TermsText,
		itoa(total), plan.Currency, strconv.Itoa(day))
}

func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func intVal(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// ageValue narrows a confirmed age to the column's type (ages are 0-99 in
// the plan; anything else simply fails the plan's check).
func ageValue(p *int) int16 {
	a := intVal(p)
	if a < 0 || a > 150 {
		return 0
	}
	return int16(a) //nolint:gosec // bounded above
}

func itemChoices(in []openapi.ShopSubscriptionItemInput) []shopsub.ItemChoice {
	out := make([]shopsub.ItemChoice, 0, len(in))
	for _, it := range in {
		out = append(out, shopsub.ItemChoice{VariantID: uuid.UUID(it.VariantId), Qty: it.Qty})
	}
	return out
}

func addressInput(a openapi.ShopSubscriptionAddressInput) shopsub.AddressInput {
	return shopsub.AddressInput{Name: strVal(a.Name), Line1: a.Line1, Line2: strVal(a.Line2), City: a.City,
		Postal: a.Postal, Country: a.Country}
}

// HandlePublicSubscribe serves POST .../{org_slug}/subscriptions: subscribe
// and pay the first month (spec 73 §8.1). The same Idempotency-Key with the
// same choices answers the same subscription and its page; a page whose
// answer was lost is asked for again under the same reference (S2).
func (h *Handler) HandlePublicSubscribe(w http.ResponseWriter, r *http.Request) {
	if h.limited(w, r, "") {
		return
	}
	ctx := r.Context()
	var b openapi.PublicShopSubscribeRequest
	if !readBody(w, r, &b, false) {
		return
	}
	if h.checkoutLimited(w, r, checkoutShopKey(chi.URLParam(r, "org_slug"))) {
		return
	}
	if !h.captchaPassed(w, r, strVal(b.CaptchaToken)) || !h.subReady(w, r) {
		return
	}
	sf, err := h.o.Service.StorefrontBySlug(ctx, chi.URLParam(r, "org_slug"))
	if err != nil {
		h.subFail(w, r, "subscribe", shopsub.ErrPlanNotFound)
		return
	}
	plan, err := h.subs.ActivePlan(ctx, sf.Org.ID, b.PlanSlug)
	if err != nil {
		h.subFail(w, r, "subscribe", err)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if n := len([]rune(key)); n < 8 || n > 200 {
		h.subFail(w, r, "subscribe", shopsub.ErrStartKeyMissing)
		return
	}
	if _, ok := h.returnURL(w, r, b.ReturnUrl); !ok {
		return
	}
	if !b.Consent {
		h.subFail(w, r, "subscribe", shopsub.ErrConsentRequired)
		return
	}
	now := h.subs.Now()
	total := b.ExpectedTotal
	in := shopsub.SubscribeInput{
		Start: shopsub.StartInput{
			OrgID: sf.Org.ID, PlanID: plan.ID, IdemKey: key, RequestSHA256: subscribeFingerprint(sf.Org.ID, b),
			BuyerName: b.BuyerName, BuyerEmail: b.BuyerEmail, BuyerPhone: strVal(b.BuyerPhone),
			Locale: strVal(b.Locale), BoxSize: b.BoxSize, Items: itemChoices(b.Items), Address: addressInput(b.Address),
			AgeConfirmedMin: ageValue(b.AgeConfirmedMin), PaymentMode: strVal(b.PaymentMode), ExpectedTotal: &total,
			Consent: shopsub.Consent{At: now, TermsVersion: int32(b.TermsVersion), //nolint:gosec // compared with the plan's int32
				TextSHA256: consentTextSHA256(plan, total, anchorDayAt(plan, now)), IPHash: h.clientKeyHash(r)},
			Now: now,
		},
		ReturnURL: strVal(b.ReturnUrl),
	}
	res, err := h.subs.Subscribe(ctx, in)
	if err != nil {
		// The subscription exists but its page could not be made: the same key
		// asks again (spec 73 §3.2), the answer says the page is not ready.
		if e, ok := shopsub.AsError(err); !ok || e.Code != shopsub.ErrPaymentPageUnavailable.Code || res.Subscription.ID == uuid.Nil {
			h.subFail(w, r, "subscribe", err)
			return
		}
	}
	amount := total
	if res.Cycle.AmountMinor != nil {
		amount = *res.Cycle.AmountMinor
	}
	w.Header().Set("Cache-Control", "no-store")
	httputil.WriteJSON(w, http.StatusCreated, openapi.PublicShopSubscribeResponse{
		SubscriptionId: res.Subscription.ID, Number: int(res.Subscription.Number), Status: res.Subscription.Status,
		TotalMinor: amount, Currency: res.Subscription.Currency, PaymentUrl: res.Link.URL,
	})
}

// HandlePublicSubscriptionLoginLink serves POST .../{org_slug}/subscriptions/link:
// always 202, a letter only to an address that subscribes in this shop.
func (h *Handler) HandlePublicSubscriptionLoginLink(w http.ResponseWriter, r *http.Request) {
	if h.limited(w, r, "") {
		return
	}
	var b openapi.ShopSubscriptionLoginLinkRequest
	if !readBody(w, r, &b, false) {
		return
	}
	if h.checkoutLimited(w, r, checkoutShopKey(chi.URLParam(r, "org_slug"))) {
		return
	}
	if !h.captchaPassed(w, r, strVal(b.CaptchaToken)) || !h.subReady(w, r) {
		return
	}
	ctx := r.Context()
	sf, err := h.o.Service.StorefrontBySlug(ctx, chi.URLParam(r, "org_slug"))
	if err != nil {
		h.fail(w, r, "subscription sign-in", err)
		return
	}
	if err := h.subs.RequestLogin(ctx, shopsub.LoginInput{
		OrgID: sf.Org.ID, Email: b.Email, Locale: strVal(b.Locale), IPHash: h.clientKeyHash(r),
	}); err != nil {
		h.subFail(w, r, "sign-in", err)
		return
	}
	httputil.WriteJSON(w, http.StatusAccepted, openapi.ShopSubscriptionAccepted{Accepted: true})
}

// HandlePublicSubscriptionSession serves POST .../subscriptions/session.
func (h *Handler) HandlePublicSubscriptionSession(w http.ResponseWriter, r *http.Request) {
	if h.limited(w, r, "") {
		return
	}
	var b openapi.ShopSubscriptionSessionRequest
	if !readBody(w, r, &b, false) || !h.subReady(w, r) {
		return
	}
	token, expires, err := h.subs.ExchangeLogin(r.Context(), b.Token)
	if err != nil {
		h.subFail(w, r, "session", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httputil.WriteJSON(w, http.StatusOK, openapi.ShopSubscriptionSession{SessionToken: token, ExpiresAt: expires})
}

// HandleGetMySubscription serves GET .../subscription.
func (h *Handler) HandleGetMySubscription(w http.ResponseWriter, r *http.Request) {
	a, ok := h.access(w, r, false)
	if !ok {
		return
	}
	h.answerView(w, r, a, http.StatusOK)
}

// cycleParam reads {cycle_id}; a malformed one is the route's 404.
func (h *Handler) cycleParam(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "cycle_id")))
	if err != nil {
		h.subFail(w, r, "cycle", shopsub.ErrNotFound)
		return uuid.Nil, false
	}
	return id, true
}

// HandleSkipMyCycle serves POST .../subscription/cycles/{cycle_id}/skip.
func (h *Handler) HandleSkipMyCycle(w http.ResponseWriter, r *http.Request) {
	h.skipOrUnskip(w, r, true)
}

// HandleUnskipMyCycle serves POST .../subscription/cycles/{cycle_id}/unskip.
func (h *Handler) HandleUnskipMyCycle(w http.ResponseWriter, r *http.Request) {
	h.skipOrUnskip(w, r, false)
}

func (h *Handler) skipOrUnskip(w http.ResponseWriter, r *http.Request, skip bool) {
	a, ok := h.access(w, r, false)
	if !ok {
		return
	}
	cycle, ok := h.cycleParam(w, r)
	if !ok {
		return
	}
	in := shopsub.SkipInput{OrgID: a.sub.OrgID, SubscriptionID: a.sub.ID, CycleID: cycle, Actor: buyer,
		Channel: a.channel(), Counted: true}
	var err error
	if skip {
		_, err = h.subs.Skip(r.Context(), in)
	} else {
		_, err = h.subs.Unskip(r.Context(), in)
	}
	if err != nil {
		h.subFail(w, r, "skip", err)
		return
	}
	h.answerView(w, r, a, http.StatusOK)
}

// HandleCancelMySubscription serves POST .../subscription/cancel: at once, one
// press, no survey (spec 73 §8.2).
func (h *Handler) HandleCancelMySubscription(w http.ResponseWriter, r *http.Request) {
	a, ok := h.access(w, r, false)
	if !ok {
		return
	}
	var b openapi.MyShopSubscriptionCancelRequest
	if !readBody(w, r, &b, true) {
		return
	}
	if _, err := h.subs.Cancel(r.Context(), shopsub.CancelRequest{
		OrgID: a.sub.OrgID, SubscriptionID: a.sub.ID, Actor: buyer, Channel: shopsub.CancelBuyerPage, Note: strVal(b.Note),
	}); err != nil {
		h.subFail(w, r, "cancel", err)
		return
	}
	h.answerView(w, r, a, http.StatusOK)
}

// HandleRequestMySubscriptionCode serves POST .../subscription/code: only
// with the letter link (a session needs no code).
func (h *Handler) HandleRequestMySubscriptionCode(w http.ResponseWriter, r *http.Request) {
	if _, ok := bearerToken(r); ok && strings.TrimSpace(r.Header.Get(headerSubscriptionLink)) == "" {
		h.subFail(w, r, "code", shopsub.ErrUnauthorized)
		return
	}
	r.Header.Del("Authorization")
	r.Header.Del(headerSubscriptionCode)
	a, ok := h.access(w, r, false)
	if !ok {
		return
	}
	req, err := h.subs.RequestCode(r.Context(), a.sub.OrgID, a.sub.ID, a.channel())
	if err != nil {
		h.subFail(w, r, "code", err)
		return
	}
	httputil.WriteJSON(w, http.StatusAccepted, openapi.ShopSubscriptionCodeSent{ExpiresAt: req.ExpiresAt})
}

// latestTotal is the monthly total of the newest box version.
func (h *Handler) latestTotal(ctx context.Context, sub gen.ShopSubscriptionRow) (int64, error) {
	v, err := h.subs.LoadBuyerView(ctx, sub)
	if err != nil {
		return 0, err
	}
	switch {
	case v.NextBox != nil:
		return v.NextBox.Total, nil
	case v.CurrentBox != nil:
		return v.CurrentBox.Total, nil
	}
	return 0, nil
}

// HandlePutMySubscriptionItems serves PUT .../subscription/items: a new box
// from the nearest cycle still open for changes. A higher total needs the
// buyer's agreement again (spec 73 §8.2).
func (h *Handler) HandlePutMySubscriptionItems(w http.ResponseWriter, r *http.Request) {
	a, ok := h.access(w, r, true)
	if !ok {
		return
	}
	var b openapi.MyShopSubscriptionItemsRequest
	if !readBody(w, r, &b, false) {
		return
	}
	ctx := r.Context()
	if int32(b.Version) != a.sub.Version { //nolint:gosec // a version is a small counter
		h.subFail(w, r, "items", shopsub.ErrVersionConflict)
		return
	}
	current, err := h.latestTotal(ctx, a.sub)
	if err != nil {
		h.subFail(w, r, "items", err)
		return
	}
	total := b.ExpectedTotal
	var consent *shopsub.Consent
	if total > current {
		// A higher monthly amount is a new agreement: checked here and recorded
		// with the change (terms version, time, text and address fingerprints).
		plan, err := h.subs.Plan(ctx, a.sub)
		if err != nil {
			h.subFail(w, r, "items", err)
			return
		}
		if b.Consent == nil || !*b.Consent || b.TermsVersion == nil || int32(*b.TermsVersion) != plan.TermsVersion { //nolint:gosec // compared only
			h.subFail(w, r, "items", shopsub.ErrConsentRequired)
			return
		}
		consent = &shopsub.Consent{At: h.subs.Now(), TermsVersion: plan.TermsVersion,
			TextSHA256: consentTextSHA256(plan, total, int(a.sub.AnchorDay)), IPHash: h.clientKeyHash(r)}
	}
	if _, err := h.subs.SaveItems(ctx, shopsub.SaveItemsInput{
		OrgID: a.sub.OrgID, SubscriptionID: a.sub.ID, ExpectedVersion: a.sub.Version, ExpectedTotal: &total,
		BoxSize: b.BoxSize, Items: itemChoices(b.Items), Actor: buyer, Channel: a.channel(), Consent: consent,
	}); err != nil {
		h.subFail(w, r, "items", err)
		return
	}
	h.answerView(w, r, a, http.StatusOK)
}

// HandlePutMySubscriptionAddress serves PUT .../subscription/address.
func (h *Handler) HandlePutMySubscriptionAddress(w http.ResponseWriter, r *http.Request) {
	a, ok := h.access(w, r, true)
	if !ok {
		return
	}
	var b openapi.MyShopSubscriptionAddressRequest
	if !readBody(w, r, &b, false) {
		return
	}
	if _, err := h.subs.SaveAddress(r.Context(), shopsub.SaveAddressInput{
		OrgID: a.sub.OrgID, SubscriptionID: a.sub.ID, ExpectedVersion: int32(b.Version), //nolint:gosec // a version is a small counter
		Address: addressInput(b.Address), Actor: buyer, Channel: a.channel(),
	}); err != nil {
		h.subFail(w, r, "address", err)
		return
	}
	h.answerView(w, r, a, http.StatusOK)
}

// HandleAddMySubscriptionCard serves POST .../subscription/card: the page
// where the buyer saves a new card; it is charged first at the next payment.
func (h *Handler) HandleAddMySubscriptionCard(w http.ResponseWriter, r *http.Request) {
	a, ok := h.access(w, r, true)
	if !ok {
		return
	}
	var b openapi.MyShopSubscriptionReturnRequest
	if !readBody(w, r, &b, true) {
		return
	}
	ret, ok := h.returnURL(w, r, b.ReturnUrl)
	if !ok {
		return
	}
	capture, err := h.subs.StartCardCapture(r.Context(), shopsub.CardCaptureRequest{
		OrgID: a.sub.OrgID, SubscriptionID: a.sub.ID, ReturnURL: ret,
	})
	if err != nil {
		h.subFail(w, r, "card", err)
		return
	}
	h.answerPayment(w, r, a, capture.URL)
}

// HandleDeleteMyOldCard serves DELETE .../subscription/card/old.
func (h *Handler) HandleDeleteMyOldCard(w http.ResponseWriter, r *http.Request) {
	a, ok := h.access(w, r, true)
	if !ok {
		return
	}
	if err := h.subs.RemoveOldCard(r.Context(), a.sub.OrgID, a.sub.ID, buyer, a.channel()); err != nil {
		h.subFail(w, r, "old card", err)
		return
	}
	h.answerView(w, r, a, http.StatusOK)
}

// HandleResumeMySubscription serves POST .../subscription/resume: a new
// agreement, the age against the plan's current rule and a way to pay
// (spec 73 §6.4).
func (h *Handler) HandleResumeMySubscription(w http.ResponseWriter, r *http.Request) {
	a, ok := h.access(w, r, true)
	if !ok {
		return
	}
	var b openapi.MyShopSubscriptionResumeRequest
	if !readBody(w, r, &b, false) {
		return
	}
	ctx := r.Context()
	if int32(b.Version) != a.sub.Version { //nolint:gosec // a version is a small counter
		h.subFail(w, r, "resume", shopsub.ErrVersionConflict)
		return
	}
	if !b.Consent {
		h.subFail(w, r, "resume", shopsub.ErrResumeConsentRequired)
		return
	}
	ret, ok := h.returnURL(w, r, b.ReturnUrl)
	if !ok {
		return
	}
	total, err := h.latestTotal(ctx, a.sub)
	if err != nil {
		h.subFail(w, r, "resume", err)
		return
	}
	if b.ExpectedTotal != total {
		e := *shopsub.ErrPriceChanged
		e.Details = map[string]any{"total_minor": total}
		h.subFail(w, r, "resume", &e)
		return
	}
	plan, err := h.subs.Plan(ctx, a.sub)
	if err != nil {
		h.subFail(w, r, "resume", err)
		return
	}
	now := h.subs.Now()
	res, err := h.subs.Resume(ctx, shopsub.ResumeRequest{
		OrgID: a.sub.OrgID, SubscriptionID: a.sub.ID, Actor: buyer,
		Consent: shopsub.Consent{At: now, TermsVersion: int32(b.TermsVersion), //nolint:gosec // compared with the plan's int32
			TextSHA256: consentTextSHA256(plan, total, anchorDayAt(plan, now)), IPHash: h.clientKeyHash(r)},
		AgeConfirmedMin: ageValue(b.AgeConfirmedMin), PaymentChoice: b.Payment, ReturnURL: ret,
	})
	if err != nil {
		h.subFail(w, r, "resume", err)
		return
	}
	h.answerPayment(w, r, a, res.PageURL)
}

// HandlePayMySubscriptionNow serves POST .../subscription/pay-now: the
// payment link of the month that is due (a live link is returned, never a
// second one).
func (h *Handler) HandlePayMySubscriptionNow(w http.ResponseWriter, r *http.Request) {
	a, ok := h.access(w, r, true)
	if !ok {
		return
	}
	var b openapi.MyShopSubscriptionReturnRequest
	if !readBody(w, r, &b, true) {
		return
	}
	ret, ok := h.returnURL(w, r, b.ReturnUrl)
	if !ok {
		return
	}
	link, err := h.subs.PayNow(r.Context(), shopsub.PayNowRequest{OrgID: a.sub.OrgID, SubscriptionID: a.sub.ID,
		Actor: buyer, ReturnURL: ret})
	if err != nil {
		h.subFail(w, r, "pay now", err)
		return
	}
	h.answerPayment(w, r, a, link.URL)
}

// HandleRevokeMySubscriptionLinks serves POST .../subscription/revoke-links.
func (h *Handler) HandleRevokeMySubscriptionLinks(w http.ResponseWriter, r *http.Request) {
	a, ok := h.access(w, r, true)
	if !ok {
		return
	}
	if _, err := h.subs.RevokeLinks(r.Context(), a.sub.OrgID, a.sub.ID, buyer, a.channel()); err != nil {
		h.subFail(w, r, "revoke links", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, openapi.MyShopSubscriptionLinksRevoked{Revoked: true})
}
