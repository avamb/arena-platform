// payment_start.go — taking money for a widget checkout (hosted redirect flow).
//
// Until this landed, POST /v1/public/feeds/{feed_token}/checkout/start
// answered a hardcoded, dead redirect_url ("/checkout/<id>"): the widget
// navigated to it, got a 404 from whatever site embedded it, and the buyer's
// seats sat held until they expired. No payment provider was ever called.
//
// The flow now is:
//
//  1. The checkout transaction commits exactly as before (hold, checkout
//     session, pricing snapshot, order aggregate). Money is never taken
//     inside that transaction — a provider call can hang for seconds.
//  2. The channel says WHICH provider (sales_channels.provider) and the org's
//     payment_provider_configs row supplies the credentials, through the
//     existing hcheckout.ResolveSaleProviderConfig (test/live + KYB rules
//     unchanged). Each organizer has their OWN Stripe account: the adapter is
//     built per request from that row's secrets.api_key, never from a
//     process-wide key.
//  3. The provider mints a hosted checkout page. Its session id (cs_…) is
//     stored as payment_intents.provider_payment_id — that is what every
//     checkout.session.* webhook event is keyed by — and its URL becomes the
//     redirect_url the widget navigates to.
//
// Failure never leaves a dead redirect: the handler answers a specific error
// code. When the provider refused for good, the hold goes back at once
// through the buyer-cancel path; otherwise it expires through the existing
// sweeps.
package hfeed

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	paymodules "github.com/abhteam/arena_new/apps/backend/internal/app/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/txretry"
)

// Error codes answered by the payment-start step. They are deliberately
// distinct: an operator reading the log must be able to tell "this org never
// finished connecting Stripe" from "Stripe itself refused us".
const (
	// ErrCodePaymentProviderUnsupported — the channel names a provider that
	// cannot host a checkout page (only stripe can, in this wave).
	ErrCodePaymentProviderUnsupported = "checkout.payment_provider_unsupported"
	// ErrCodePaymentNotConfigured — no usable payment_provider_configs row.
	ErrCodePaymentNotConfigured = "checkout.payment_not_configured"
	// ErrCodePaymentStartFailed — the provider call itself failed.
	ErrCodePaymentStartFailed = "checkout.payment_start_failed"
	// ErrCodeInvalidReturnURL — the buyer's return_url is not on the
	// allow-list and no PUBLIC_TICKETS_BASE_URL fallback is configured.
	ErrCodeInvalidReturnURL = "checkout.invalid_return_url"
	// ErrCodeInvalidEmail — the buyer's e-mail address is malformed: refused
	// by arena before the hold, or by the provider after it (F-BR-03). The
	// buyer can fix it; it is not a payment outage.
	ErrCodeInvalidEmail = "checkout.invalid_email"
)

// invalidEmailMessage is the buyer-facing text of ErrCodeInvalidEmail.
const invalidEmailMessage = "Check the e-mail address. It must look like anna@example.com, without spaces. Fix it and try again."

// writeInvalidEmail answers 400 checkout.invalid_email for holder_email.
func writeInvalidEmail(w http.ResponseWriter, r *http.Request) {
	httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
		ErrCodeInvalidEmail, invalidEmailMessage, r,
		map[string]any{"field": "holder_email"},
	))
}

// checkoutTokenQueryParam is the query parameter the widget already reads on
// load to resume an order (see getCheckoutTokenFromSearch in
// apps/widget/src/lib/store.ts). success_url and cancel_url both carry it, so
// after paying — or after abandoning — the buyer lands back on the embedding
// page and the widget shows the order status instead of an empty cart.
const checkoutTokenQueryParam = "checkout_token"

// PaymentStartError is a typed failure of the payment-start step, carrying
// the error code the HTTP layer must answer with.
type PaymentStartError struct {
	Code    string
	Message string
	// Status is the HTTP status the handler should use.
	Status int
}

func (e *PaymentStartError) Error() string { return e.Code + ": " + e.Message }

// ReturnURLPolicy decides whether a buyer-supplied return URL may be used and
// what to fall back to. Keeping the decision in ONE type means a later wave
// that adds per-channel allowed domains swaps this out and nothing else
// changes.
type ReturnURLPolicy struct {
	// AllowedOrigins is the configured allow-list (CORS_ALLOWED_ORIGINS plus
	// PUBLIC_TICKETS_BASE_URL). An entry of "*" allows any origin — that is
	// the local/dev default and production config validation already forbids
	// it.
	AllowedOrigins []string
	// Fallback is PUBLIC_TICKETS_BASE_URL: used when the request carries no
	// return_url, or one this policy refuses.
	Fallback string
}

// normalizeOrigin reduces a URL to its scheme://host[:port] form, lower-cased
// scheme and host. It returns "" for anything that is not an absolute http(s)
// URL — a relative path, a javascript: URI, or garbage.
func normalizeOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	if u.Host == "" {
		return ""
	}
	return scheme + "://" + strings.ToLower(u.Host)
}

// Resolve validates the buyer-supplied return URL and returns the base URL
// the success/cancel URLs are built from.
//
// The returned URL keeps the caller's PATH (the embedding page may live at
// /tickets, not at the site root) but drops its query and fragment — the only
// query parameter the provider redirect may carry is arena's own
// checkout_token, and letting a caller smuggle extra ones in is how an open
// redirect starts.
//
// An absent or refused return_url falls back to PUBLIC_TICKETS_BASE_URL.
// With neither, the checkout cannot be completed at all and the caller must
// answer 400 checkout.invalid_return_url rather than hand out a URL the buyer
// will never come back from.
func (p ReturnURLPolicy) Resolve(candidate string) (string, error) {
	if origin := normalizeOrigin(candidate); origin != "" && p.allows(origin) {
		u, err := url.Parse(strings.TrimSpace(candidate))
		if err == nil {
			u.RawQuery = ""
			u.Fragment = ""
			u.Scheme = strings.ToLower(u.Scheme)
			u.Host = strings.ToLower(u.Host)
			return strings.TrimRight(u.String(), "/"), nil
		}
	}
	if fallback := strings.TrimSpace(p.Fallback); fallback != "" {
		return strings.TrimRight(fallback, "/"), nil
	}
	return "", &PaymentStartError{
		Code:    ErrCodeInvalidReturnURL,
		Message: "The page to return to after payment is missing or not allowed. Open the ticket page again. Details: return_url is not an allowed origin and PUBLIC_TICKETS_BASE_URL is not set.",
		Status:  400,
	}
}

// AllowsOrigin reports whether an absolute http(s) URL's origin is on the
// allow-list (the "notify me" page check). An empty or relative URL is not.
func (p ReturnURLPolicy) AllowsOrigin(raw string) bool {
	origin := normalizeOrigin(raw)
	return origin != "" && p.allows(origin)
}

// allows reports whether the normalized origin is on the allow-list.
func (p ReturnURLPolicy) allows(origin string) bool {
	for _, a := range p.AllowedOrigins {
		a = strings.TrimSpace(a)
		if a == "*" {
			return true
		}
		if allowed := normalizeOrigin(a); allowed != "" && allowed == origin {
			return true
		}
	}
	return false
}

// ReturnURLWithToken appends arena's checkout_token to a resolved return URL.
// Both success_url and cancel_url use it: whichever way the buyer comes back,
// the widget resumes the same checkout.
func ReturnURLWithToken(base, checkoutToken string) string {
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	return base + sep + checkoutTokenQueryParam + "=" + url.QueryEscape(checkoutToken)
}

// ─────────────────────────────────────────────────────────────────────────────
// Payment starter
// ─────────────────────────────────────────────────────────────────────────────

// HostedCheckoutRequest is what the checkout/start handler asks the payment
// starter for once its own transaction has committed.
type HostedCheckoutRequest struct {
	OrgID             uuid.UUID
	ChannelID         uuid.UUID
	CheckoutSessionID uuid.UUID
	CheckoutToken     string
	OrderID           *uuid.UUID
	Amount            int64
	Currency          string
	ProductName       string
	// Lines optionally splits Amount into receipt lines (payments.CreateHostedCheckoutRequest.Lines).
	Lines      []payments.HostedCheckoutLine
	BuyerEmail string
	// BuyerName and BuyerPhone are what the buyer typed, if anything. A
	// provider may pre-fill its page with them (AllPay also hides its
	// Israeli ID field for a foreign phone).
	BuyerName  string
	BuyerPhone string
	ReturnURL  string
	// CancelReturnURL, when set, is where the buyer goes back after leaving
	// or failing the payment page (already policy-resolved, like ReturnURL).
	// Empty keeps the one page for both outcomes.
	CancelReturnURL string
	ExpiresAtUnix   int64
	// BuyerLocale is the language the buyer is shopping in, as stored on
	// checkout_sessions.buyer_locale. Forwarded so the provider's hosted
	// page speaks it too; empty leaves the provider to guess.
	BuyerLocale string
	// ShopOrderID, when set, makes this the payment of a merchandise shop
	// order (internal/platform/shop) instead of a ticket checkout: the shop
	// order id is the reference the provider knows the payment by (client
	// reference, idempotency key, Flitt's order_id) and CheckoutSessionID is
	// ignored. CheckoutToken is then the shop order's token.
	ShopOrderID *uuid.UUID
	// RecordAttempt, when set, is called for a provider whose payment id is
	// arena's own reference (Capabilities.ReferenceIsPaymentID — AllPay)
	// AFTER the configuration is resolved and BEFORE the provider is called,
	// so the payment attempt exists even if the answer is lost or the process
	// dies mid-call (П-19). An error stops the start: nothing is sent to the
	// provider. Never called for any other provider.
	RecordAttempt func(ctx context.Context, attempt PaymentAttempt) error
	// ExpectProvider, when set, refuses the start (before any provider call)
	// unless the channel's provider is still this one. The recovery job sets
	// it: a page asked again for a recorded attempt must come from the
	// provider the attempt is filed under.
	ExpectProvider string
	// IdempotencyKey, when set, replaces the reference as the provider
	// idempotency key. The hosted fallback of an embedded session sets it:
	// the reference alone already named the embedded session.
	IdempotencyKey string
	// Reference, when set, is the arena id the payment is filed under at the
	// provider instead of the shop order or checkout id: a shop subscription
	// files each payment attempt under the attempt's own id (spec 73 §6.1),
	// recorded before this call.
	Reference string
	// HideWallets asks the provider for the card form only (a subscription's
	// payment must leave a card token; wallets do not, spec 73 §4.1).
	HideWallets bool
}

// PaymentAttempt is a hosted payment recorded before the provider call.
type PaymentAttempt struct {
	// Provider is the registry name the payment is filed under.
	Provider string
	// ProviderPaymentID is the id the provider will know the payment by: the
	// request's reference.
	ProviderPaymentID string
	// Config is the payment configuration the provider is about to be asked with.
	Config gen.PaymentConfigRef
}

// reference is the arena id a hosted payment is filed under at the provider.
func (r HostedCheckoutRequest) reference() string {
	if ref := strings.TrimSpace(r.Reference); ref != "" {
		return ref
	}
	if r.ShopOrderID != nil {
		return r.ShopOrderID.String()
	}
	return r.CheckoutSessionID.String()
}

// idempotencyKey is the provider idempotency key of the request: the
// override when set, else the reference.
func (r HostedCheckoutRequest) idempotencyKey() string {
	if k := strings.TrimSpace(r.IdempotencyKey); k != "" {
		return k
	}
	return r.reference()
}

// HostedCheckoutResult is the provider's answer: where to send the buyer and
// under which provider-side id.
type HostedCheckoutResult struct {
	RedirectURL string
	SessionID   string
	PaymentID   string
	// Provider is the provider that actually hosts the page (its registry
	// name); it is what payment_intents.provider is recorded with.
	Provider string
	// AttemptRecorded reports that HostedCheckoutRequest.RecordAttempt ran
	// and succeeded: the payment row exists, the caller only fills its page.
	AttemptRecorded bool
	// Config is the payment configuration the page was created with.
	Config gen.PaymentConfigRef
}

// PaymentStarter creates the provider-hosted payment page for a confirmed
// checkout. It is an interface so tests can substitute a stub without
// standing up a fake Stripe, and so a future provider joins without the
// handler learning about it.
type PaymentStarter interface {
	// CheckPaymentConfigured reports whether a hosted payment COULD be
	// created for this org on this sales channel, from CONFIGURATION ALONE —
	// it must never call the provider or any other network service.
	//
	// It exists so the checkout handler can refuse a paid cart while its
	// hold transaction is still open. Before it, a missing or unusable
	// Stripe config was only discovered after the commit, and every buyer
	// attempt left a real hold that only the ~31-minute TTL sweep released:
	// a handful of failed attempts "sold out" a small session (observed
	// live 2026-09-20, availability 15 → 12 from three failures).
	//
	// It returns the SAME *PaymentStartError StartHostedCheckout would have
	// returned for the same configuration, so both paths answer identical
	// codes and statuses.
	CheckPaymentConfigured(ctx context.Context, orgID, channelID uuid.UUID) error

	StartHostedCheckout(ctx context.Context, req HostedCheckoutRequest) (*HostedCheckoutResult, error)
}

// StripePaymentStarter resolves the org's own Stripe credentials per request
// and calls Stripe.
//
// It holds NO adapter: each organizer has a separate Stripe account, so the
// adapter must be constructed from the org's config row on every call. The
// only shared state is the queries handle and the (test-only) BaseURL
// override.
type StripePaymentStarter struct {
	// orgQueries reads payment_provider_configs + organizations.kyb_status.
	orgQueries *gen.Queries
	// channelQueries reads sales_channels.provider.
	channelQueries *gen.Queries
	// opts carries the provider endpoint overrides (Stripe, Flitt, AllPay).
	// Empty values mean the real providers; integration tests point them at
	// stub servers.
	opts payments.Options
	// callbackBase is the public origin of arena-api ("https://api…"); the
	// per-config webhook path is appended to it for providers that take a
	// callback URL per order (Flitt). Empty means no callback URL is sent.
	callbackBase string
}

// NewStripePaymentStarter builds the starter. Nil queries are allowed — the
// starter then answers ErrCodePaymentNotConfigured, which is the correct
// "this deployment cannot take money" answer rather than a nil dereference.
//
// Despite the name it serves every registered module with
// Capabilities.HostedCheckout; the name is kept so the wiring and the tests
// that stub it need no churn. baseURL is the Stripe endpoint override.
func NewStripePaymentStarter(orgQ, channelQ *gen.Queries, baseURL string) *StripePaymentStarter {
	return &StripePaymentStarter{orgQueries: orgQ, channelQueries: channelQ, opts: payments.Options{StripeAPIBaseURL: baseURL}}
}

// WithFlitt sets the Flitt test seam and the public API origin the Flitt
// callback URL is built from.
func (s *StripePaymentStarter) WithFlitt(baseURL, callbackBase string) *StripePaymentStarter {
	s.opts.FlittAPIBaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	s.callbackBase = strings.TrimRight(strings.TrimSpace(callbackBase), "/")
	return s
}

// WithAllPay sets the AllPay test seam (the callback base is the one WithFlitt
// set: both take their webhook URL per order).
func (s *StripePaymentStarter) WithAllPay(baseURL string) *StripePaymentStarter {
	s.opts.AllPayAPIBaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return s
}

// WithPayPlus sets the PayPlus test seam (the callback base is the one
// WithFlitt set). Empty keeps the real hosts, chosen by the config's mode.
func (s *StripePaymentStarter) WithPayPlus(baseURL string) *StripePaymentStarter {
	s.opts.PayPlusAPIBaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return s
}

// hostedEntry returns the registry entry of a provider that can host a
// checkout page: registered, with a module behind it, and declaring
// Capabilities.HostedCheckout. A channel's provider must be one of these for
// a widget purchase to be payable.
func hostedEntry(provider string) (payments.Entry, bool) {
	e, ok := paymodules.Registry().Get(provider)
	if !ok || e.New == nil || !e.Descriptor.Capabilities.HostedCheckout {
		return payments.Entry{}, false
	}
	return e, true
}

// hostedProviderNames lists, in registry order, the providers that can host
// a checkout page, for the "supported: ..." part of the refusal.
func hostedProviderNames() string {
	return strings.Join(paymodules.Registry().NamesWhere(func(d payments.Descriptor) bool {
		return d.Capabilities.HostedCheckout
	}), ", ")
}

// hostedPaymentConfig is what the configuration checks yield: the provider
// the channel names and the org's own credentials for it.
type hostedPaymentConfig struct {
	entry payments.Entry
	// secrets is the config's secrets blob, decoded; the module is built
	// from it.
	secrets map[string]string
	// Which payment_provider_configs row this came from. Carried only so a
	// failure can name it: an org has one row per (provider, mode) and
	// SelectProviderConfig prefers an active `live` row over an active
	// `test` one, so "the provider rejected our key" is ambiguous until you
	// know WHICH key was used. Diagnosing that on production cost an hour
	// of guessing (2026-09-20). Never log the key itself.
	configID string
	mode     string
	ref      gen.PaymentConfigRef
	// verification is the config's verification_status: what the provider
	// itself said about the credential the last time arena asked ("ok",
	// "failed" or "unverified").
	verification string
	// channelSettings is sales_channels.settings of the channel the payment
	// is taken on (settings.checkout.stripe_ui, payment_embedded.go).
	channelSettings []byte
}

// resolveConfig is the ONE implementation of "can this org take money on this
// channel?": the channel's provider, that provider being one arena can host a
// page with, the org's usable payment_provider_configs row (active,
// configured, KYB-cleared for live), and a non-empty api_key on it.
//
// It reads configuration only — no provider call, no network — which is what
// lets the checkout handler run it as a pre-flight inside an open
// transaction. Both CheckPaymentConfigured and StartHostedCheckout go through
// it, so the pre-flight can never drift from the real thing.
//
// It serves NEW payments (hcheckout.ResolveSaleProviderConfig). Reading or
// closing a page that already exists uses resolveExistingConfig.
func (s *StripePaymentStarter) resolveConfig(ctx context.Context, orgID, channelID uuid.UUID) (hostedPaymentConfig, error) {
	return s.resolveConfigWith(ctx, orgID, channelID, hcheckout.ResolveSaleProviderConfig)
}

// resolveExistingConfig is the configuration of a payment page that is already
// open: the one it was opened with (hcheckout.ResolvePaymentAccount). A page
// arena has not recorded was opened a moment ago with what the channel uses.
func (s *StripePaymentStarter) resolveExistingConfig(ctx context.Context, orgID, channelID uuid.UUID, reference string) (hostedPaymentConfig, error) {
	if s == nil || s.orgQueries == nil {
		return s.resolveConfigWith(ctx, orgID, channelID, hcheckout.ResolveProviderConfig)
	}
	pi, err := s.orgQueries.GetPaymentIntentByProviderID(ctx, reference)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.resolveConfigWith(ctx, orgID, channelID, hcheckout.ResolveProviderConfig)
	}
	if err != nil {
		return hostedPaymentConfig{}, fmt.Errorf("hfeed: load the payment of page %s: %w", reference, err)
	}
	entry, ok := hostedEntry(pi.Provider)
	if !ok || pi.OrgID != orgID {
		return hostedPaymentConfig{}, fmt.Errorf("hfeed: page %s is not a hosted payment of org %s", reference, orgID)
	}
	cfg, cfgErr := hcheckout.ResolvePaymentAccount(ctx, s.orgQueries, s.opts, pi.ID)
	if cfgErr != nil {
		return hostedPaymentConfig{}, fmt.Errorf("hfeed: configuration of payment %s: %w", pi.ID, cfgErr)
	}
	return hostedPaymentConfig{
		entry: entry, secrets: payments.SecretsFromJSON(cfg.Secrets), configID: cfg.ID.String(), mode: cfg.Mode, ref: cfg.Ref(),
	}, nil
}

type providerConfigResolver func(context.Context, *gen.Queries, uuid.UUID, string) (gen.PaymentProviderConfigRow, *hcheckout.ProviderConfigError)

func (s *StripePaymentStarter) resolveConfigWith(ctx context.Context, orgID, channelID uuid.UUID, resolve providerConfigResolver) (hostedPaymentConfig, error) {
	if s == nil || s.orgQueries == nil || s.channelQueries == nil {
		return hostedPaymentConfig{}, &PaymentStartError{
			Code:    ErrCodePaymentNotConfigured,
			Message: "Online payment is temporarily unavailable. Try again in a minute.",
			Status:  503,
		}
	}

	ch, err := s.channelQueries.GetSalesChannelByID(ctx, channelID, orgID)
	if err != nil {
		return hostedPaymentConfig{}, &PaymentStartError{
			Code:    ErrCodePaymentNotConfigured,
			Message: "Online payment is temporarily unavailable. Try again in a minute.",
			Status:  503,
		}
	}
	entry, hostable := hostedEntry(ch.Provider)
	if !hostable {
		return hostedPaymentConfig{}, &PaymentStartError{
			Code: ErrCodePaymentProviderUnsupported,
			Message: fmt.Sprintf(
				"Online payment for this event is not set up yet. Contact the organizer. Details: the sales channel's payment provider %q cannot host a checkout page. Supported: %s.",
				ch.Provider, hostedProviderNames()),
			Status: 422,
		}
	}
	provider := entry.Descriptor.Name

	cfg, cfgErr := resolve(ctx, s.orgQueries, orgID, provider)
	if cfgErr != nil {
		return hostedPaymentConfig{}, &PaymentStartError{
			Code:    ErrCodePaymentNotConfigured,
			Message: cfgErr.Message,
			Status:  422,
		}
	}
	for _, field := range entry.Descriptor.CredentialKeys() {
		if hcheckout.SecretFieldFromConfig(cfg, field) == "" {
			return hostedPaymentConfig{}, &PaymentStartError{
				Code:    ErrCodePaymentNotConfigured,
				Message: fmt.Sprintf("Online payment for this event is not set up yet. Contact the organizer. Details: the organization's %s config has no %s.", provider, field),
				Status:  422,
			}
		}
	}
	return hostedPaymentConfig{
		entry:           entry,
		secrets:         payments.SecretsFromJSON(cfg.Secrets),
		configID:        cfg.ID.String(),
		mode:            cfg.Mode,
		ref:             cfg.Ref(),
		verification:    cfg.VerificationStatus,
		channelSettings: ch.Settings,
	}, nil
}

// receiptEmail is the address the provider is asked to e-mail its own
// receipt to (spec 51, decision R-6): the buyer's, when the organization's
// owner left the setting on or the platform operator set "always send". A
// setting that cannot be read counts as the default, which is on.
func (s *StripePaymentStarter) receiptEmail(ctx context.Context, orgID uuid.UUID, buyerEmail string) string {
	email := strings.TrimSpace(buyerEmail)
	if email == "" {
		return ""
	}
	settings, err := s.orgQueries.GetOrgProviderReceiptSettings(ctx, orgID)
	if err != nil || settings.Effective() {
		return email
	}
	return ""
}

// PaymentVerifier is the stricter pre-flight a shop storefront is OPENED
// with (spec 61 section 3.4): CheckPaymentConfigured, plus the provider having
// accepted the very credential the checkout would use
// (verification_status 'ok'). A buyer's checkout keeps the plain pre-flight.
type PaymentVerifier interface {
	CheckPaymentVerified(ctx context.Context, orgID, channelID uuid.UUID) error
}

// ErrCodePaymentNotVerified refuses a credential the provider has not
// accepted yet (verification_status other than 'ok').
const ErrCodePaymentNotVerified = "checkout.payment_not_verified"

// CheckPaymentVerified implements PaymentVerifier through the same
// resolveConfig the checkout uses, so the two can never pick different
// configs.
func (s *StripePaymentStarter) CheckPaymentVerified(ctx context.Context, orgID, channelID uuid.UUID) error {
	cfg, err := s.resolveConfig(ctx, orgID, channelID)
	if err != nil {
		return err
	}
	if cfg.verification != "ok" {
		return &PaymentStartError{
			Code:    ErrCodePaymentNotVerified,
			Message: "the payment provider has not confirmed this organization's credentials yet; check them in the payment settings",
			Status:  422,
		}
	}
	return nil
}

// CheckPaymentConfigured implements the PaymentStarter pre-flight: the
// configuration half of StartHostedCheckout, and nothing else.
func (s *StripePaymentStarter) CheckPaymentConfigured(ctx context.Context, orgID, channelID uuid.UUID) error {
	_, err := s.resolveConfig(ctx, orgID, channelID)
	return err
}

// hostedReturnURLs builds the success and the cancel address of a hosted
// page. Both are the same page unless the request names a CancelReturnURL.
func hostedReturnURLs(callbackBase string, viaArena bool, req HostedCheckoutRequest) (success, cancel string) {
	build := func(base string) string {
		if viaArena {
			return PaymentReturnURL(callbackBase, base, req.CheckoutToken)
		}
		return ReturnURLWithToken(base, req.CheckoutToken)
	}
	success = build(req.ReturnURL)
	cancel = success
	if req.CancelReturnURL != "" {
		cancel = build(req.CancelReturnURL)
	}
	return success, cancel
}

// StartHostedCheckout resolves the channel's provider and the org's usable
// config, then creates the hosted page.
func (s *StripePaymentStarter) StartHostedCheckout(ctx context.Context, req HostedCheckoutRequest) (*HostedCheckoutResult, error) {
	cfg, err := s.resolveConfig(ctx, req.OrgID, req.ChannelID)
	if err != nil {
		return nil, err
	}

	provider := cfg.entry.Descriptor.Name
	caps := cfg.entry.Descriptor.Capabilities
	if req.ExpectProvider != "" && !strings.EqualFold(req.ExpectProvider, provider) {
		return nil, &PaymentStartError{
			Code:    ErrCodePaymentProviderUnsupported,
			Message: fmt.Sprintf("the sales channel now uses %s, the payment was started with %s", provider, req.ExpectProvider),
			Status:  http.StatusConflict,
		}
	}
	// The module learns which mode its config is filed under: a provider
	// that takes it per request (AllPay's test_mode) then never charges a
	// real card on a config filed as test.
	opts := s.opts
	opts.Mode = cfg.mode
	module, err := cfg.entry.Build(cfg.secrets, opts)
	if err != nil {
		return nil, fmt.Errorf("%s hosted checkout (config %s, mode %s): %w", provider, cfg.configID, cfg.mode, err)
	}
	adapter, ok := module.(payments.HostedCheckoutProvider)
	if !ok {
		return nil, fmt.Errorf("%s hosted checkout (config %s, mode %s): module %T is not a HostedCheckoutProvider",
			provider, cfg.configID, cfg.mode, module)
	}
	callbackURL := ""
	if caps.WebhookConfigRouteOnly && s.callbackBase != "" {
		// A provider whose callbacks only the per-config route can verify
		// (Flitt, AllPay) takes the callback URL per order. The config id in the
		// path names the key the callback is verified with.
		callbackURL = s.callbackBase + "/v1/payment-intents/webhook/" + cfg.configID
	}

	metadata := map[string]string{
		"arena_checkout_session_id": req.CheckoutSessionID.String(),
		"arena_org_id":              req.OrgID.String(),
	}
	if req.ShopOrderID != nil {
		delete(metadata, "arena_checkout_session_id")
		metadata["arena_shop_order_id"] = req.ShopOrderID.String()
	}
	if req.OrderID != nil {
		metadata["arena_order_id"] = req.OrderID.String()
	}

	// A provider that may send the buyer back with a POST (Flitt: the method
	// is set in ITS portal, default POST, changeable only after director
	// identification) cannot return straight to the buyer's page, an
	// ordinary web page. Route the return through arena instead, so the
	// buyer's last screen never depends on that setting (payment_return.go).
	// The outcome itself comes from the server callback, never from this hop.
	returnWithToken, cancelWithToken := hostedReturnURLs(s.callbackBase, caps.BuyerReturnsByPOST, req)

	attemptRecorded := false
	if caps.ReferenceIsPaymentID && req.RecordAttempt != nil {
		if err := req.RecordAttempt(ctx, PaymentAttempt{Provider: provider, ProviderPaymentID: req.reference(), Config: cfg.ref}); err != nil {
			// Nothing has been sent to the provider: refusing now loses the
			// cart, never a payment.
			return nil, &PaymentStartError{
				Code:    ErrCodePaymentStartFailed,
				Message: "We could not start the payment. Try again in a minute.",
				// 503, never 500/502, on this Cloudflare-fronted public route.
				Status: http.StatusServiceUnavailable,
			}
		}
		attemptRecorded = true
	}

	resp, err := adapter.CreateCheckoutSession(ctx, payments.CreateHostedCheckoutRequest{
		Amount:            req.Amount,
		Currency:          req.Currency,
		ProductName:       req.ProductName,
		Lines:             req.Lines,
		CustomerEmail:     req.BuyerEmail,
		ReceiptEmail:      s.receiptEmail(ctx, req.OrgID, req.BuyerEmail),
		CustomerName:      strings.TrimSpace(req.BuyerName),
		CustomerPhone:     strings.TrimSpace(req.BuyerPhone),
		ClientReferenceID: req.reference(),
		Metadata:          metadata,
		// The buyer returns to the SAME page either way. Stripe's own
		// cancel flow and a successful payment differ only in what the
		// order-status endpoint then reports, and the widget polls it.
		SuccessURL:    returnWithToken,
		CancelURL:     cancelWithToken,
		ExpiresAtUnix: req.ExpiresAtUnix,
		Locale:        req.BuyerLocale,
		CallbackURL:   callbackURL,
		// One hosted session per arena checkout: a retry of this call for the
		// same checkout must return the SAME cs_ id, never charge twice.
		IdempotencyKey: req.idempotencyKey(),
		HideWallets:    req.HideWallets,
	})
	if err != nil {
		// Name the config the key came from. An org keeps one row per
		// (provider, mode) and an active `live` row is preferred over an
		// active `test` one, so "the provider rejected our key" does not
		// say WHICH key — on production that ambiguity cost an hour.
		return nil, fmt.Errorf("%s hosted checkout (config %s, mode %s): %w", provider, cfg.configID, cfg.mode, err)
	}

	if attemptRecorded && resp.SessionID != req.reference() {
		// The recorded row is keyed by the reference: a page filed under
		// another id would never meet its webhook.
		return nil, fmt.Errorf("%s hosted checkout (config %s, mode %s): the provider filed the payment as %q, not under the recorded reference %q",
			provider, cfg.configID, cfg.mode, resp.SessionID, req.reference())
	}

	return &HostedCheckoutResult{
		RedirectURL:     resp.URL,
		SessionID:       resp.SessionID,
		PaymentID:       resp.PaymentID,
		Provider:        provider,
		AttemptRecorded: attemptRecorded,
		Config:          cfg.ref,
	}, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Handler glue
// ─────────────────────────────────────────────────────────────────────────────

// paymentPreflight is the configuration-only go/no-go for a cart that may
// have to be paid for, gathered BEFORE the hold transaction opens and
// decided AFTER pricing, inside it.
//
// The two halves are split on purpose. The decision needs the total, and
// the total is only known once pricing has run — a seated cart is priced
// from the tier bindings of the seats it has just locked. But the READS
// the decision rests on (return-URL policy, channel provider, the org's
// usable config) depend only on the channel and the organization, both
// known before the transaction. Until 2026-09-22 they ran inside the
// transaction, on the POOL, while it held the sessions row lock; the
// server load test traced the widget's first ceiling to exactly that: a
// request holding the lock waited for a pool connection that the requests
// queued behind it were holding (docs/loadtest/2026-09-22_server_step2_ru.md
// §4.4). Nothing here touches the transaction any more.
//
// A zero-total cart still passes without looking at anything: a free
// checkout has no provider and must keep working for an organization that
// has never connected one. The codes and statuses are the ones the
// post-commit payment step answers, because PaymentStarter.CheckPaymentConfigured
// runs exactly the checks StartHostedCheckout runs first
// (StripePaymentStarter.resolveConfig is the single implementation of both).
type paymentPreflight struct {
	// gathered is false when the caller knew the cart cannot be paid (no
	// priced line, no seats) and skipped the reads; applyPaymentPreflight
	// then gathers late in the impossible case that a total shows up.
	gathered       bool
	returnURL      string
	returnURLErr   error
	starterMissing bool
	configErr      error
}

// preparePaymentPreflight runs the configuration reads on the pool, before
// the hold transaction. mayBePaid lets a cart that cannot have a total skip
// them (a free GA cart) — the reads are three queries per checkout.
func (h *Handler) preparePaymentPreflight(
	ctx context.Context,
	checkCtx gen.PublicCheckoutContextRow,
	returnURL string,
	mayBePaid bool,
) paymentPreflight {
	pre := paymentPreflight{returnURL: returnURL}
	if !mayBePaid {
		return pre
	}
	pre.gathered = true
	// A buyer with nowhere to be sent back to cannot complete a payment
	// either, and that failure burns inventory in exactly the same way.
	if _, err := h.returnURLPolicy.Resolve(returnURL); err != nil {
		pre.returnURLErr = err
	}
	if h.paymentStarter == nil {
		pre.starterMissing = true
		return pre
	}
	pre.configErr = h.paymentStarter.CheckPaymentConfigured(ctx, checkCtx.OrgID, checkCtx.SalesChannelID)
	return pre
}

// applyPaymentPreflight takes the decision once the total is known. On
// failure it writes the HTTP error itself and reports false; the caller must
// return immediately, which lets its deferred tx.Rollback release everything
// the request had taken — "after pricing, before commit" is the narrowest
// point at which a refusal costs the session nothing, and it needs no undo
// path beyond the rollback the caller already defers.
func (h *Handler) applyPaymentPreflight(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	checkCtx gen.PublicCheckoutContextRow,
	total int64,
	pre paymentPreflight,
) bool {
	if total <= 0 {
		return true
	}
	if !pre.gathered {
		pre = h.preparePaymentPreflight(ctx, checkCtx, pre.returnURL, true)
	}

	if pre.returnURLErr != nil {
		h.writePaymentStartError(w, r, pre.returnURLErr, checkCtx,
			"public_feed_checkout: refusing a paid cart before it takes inventory (return_url)")
		return false
	}

	if pre.starterMissing {
		// Loud on purpose: a deployment that confirms carts it cannot charge
		// is misconfigured, and every buyer hitting this loses their seats.
		h.logger.Error("public_feed_checkout: no payment starter is wired; a paid checkout cannot be completed",
			slog.String("org_id", checkCtx.OrgID.String()),
			slog.String("session_id", checkCtx.SessionID.String()),
		)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			ErrCodePaymentNotConfigured, "Online payment is not set up here yet. Contact the organizer.", r,
		))
		return false
	}

	if pre.configErr != nil {
		h.writePaymentStartError(w, r, pre.configErr, checkCtx,
			"public_feed_checkout: refusing a paid cart before it takes inventory (payment config)")
		return false
	}
	return true
}

// writePaymentStartError logs and answers a typed payment-start failure. An
// untyped error cannot be attributed to a specific misconfiguration, so it
// degrades to the "this deployment cannot take money" answer rather than
// leaking an internal message to a public caller.
func (h *Handler) writePaymentStartError(
	w http.ResponseWriter,
	r *http.Request,
	err error,
	checkCtx gen.PublicCheckoutContextRow,
	logMessage string,
) {
	pse, isTyped := AsPaymentStartError(err)
	if !isTyped || pse == nil {
		pse = &PaymentStartError{
			Code:    ErrCodePaymentNotConfigured,
			Message: "Online payment is temporarily unavailable. Try again in a minute.",
			Status:  http.StatusServiceUnavailable,
		}
	}
	// A typed refusal (organization without a payment config, unsupported
	// provider, bad return URL) is an expected answer, not a fault: WARN. An
	// untyped error could be anything, so it stays at ERROR.
	level := slog.LevelWarn
	if !isTyped {
		level = slog.LevelError
	}
	h.logger.Log(r.Context(), level, logMessage,
		slog.String("code", pse.Code),
		slog.String("org_id", checkCtx.OrgID.String()),
		slog.String("session_id", checkCtx.SessionID.String()),
		slog.String("error", err.Error()),
	)
	httputil.WriteJSON(w, pse.Status, httputil.ErrorEnvelope(pse.Code, pse.Message, r))
}

// hostedPaymentInput carries everything the payment step needs from the
// just-committed checkout transaction.
type hostedPaymentInput struct {
	CheckCtx      gen.PublicCheckoutContextRow
	Session       gen.CheckoutSessionRow
	CheckoutToken string
	OrderID       *uuid.UUID
	Breakdown     hcheckout.PricingBreakdown
	ShopAmount    int64
	Lines         []payments.HostedCheckoutLine
	Buyer         publicOrderBuyer
	ReturnBase    string
	ExpiresAt     time.Time
	// PageExpiresAt, when set, is the expiry of the provider page of a seat
	// hold of the click (spec 67 section 3.3), written to the payment
	// attempt's page_expires_at. Zero on the old path: the page dies at
	// ExpiresAt minus the grace.
	PageExpiresAt time.Time
	// KeepHold: the checkout is of a seat hold of the click, so a refused
	// payment start closes the order but keeps the seats in the hold.
	KeepHold bool
	// RefusedPaymentID is the attempt recorded before a provider call that
	// was refused for good (releaseRefusedCheckout); uuid.Nil without one.
	RefusedPaymentID uuid.UUID
}

func (in hostedPaymentInput) amount() int64 {
	return in.Breakdown.Total + in.ShopAmount
}

type hostedLineStore interface {
	DB() gen.DBTX
	ListShopOrderItems(context.Context, []uuid.UUID) ([]gen.ShopOrderItemRow, error)
}

func loadHostedLines(ctx context.Context, q hostedLineStore, cs gen.CheckoutSessionRow, ticketPart, shopPart int64) ([]payments.HostedCheckoutLine, error) {
	rows, err := q.DB().Query(ctx, `
		SELECT id FROM shop_orders
		WHERE checkout_session_id = $1 AND org_id = $2 AND origin = 'ticket_cart'
		  AND status = 'pending_payment'
		ORDER BY id`, cs.ID, cs.OrgID)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, errors.New("no linked product orders for payment lines")
	}
	items, err := q.ListShopOrderItems(ctx, ids)
	if err != nil {
		return nil, err
	}
	return hostedLines(ticketPart, shopPart, derefInt64(cs.PlatformFee)+derefInt64(cs.ProviderFee), items)
}

func hostedLines(ticketPart, shopPart, fee int64, items []gen.ShopOrderItemRow) ([]payments.HostedCheckoutLine, error) {
	lines := make([]payments.HostedCheckoutLine, 0, len(items)+2)
	if fee < 0 || fee > ticketPart {
		return nil, errors.New("invalid ticket fee for payment lines")
	}
	if ticketPart > fee {
		lines = append(lines, payments.HostedCheckoutLine{Name: "Tickets", Amount: ticketPart - fee})
	}
	if fee > 0 {
		lines = append(lines, payments.HostedCheckoutLine{Name: "Service fee", Amount: fee})
	}
	var itemTotal int64
	for _, item := range items {
		if item.TotalMinor < 0 || item.TotalMinor > shopPart-itemTotal {
			return nil, errors.New("invalid product amount for payment lines")
		}
		itemTotal += item.TotalMinor
		if item.TotalMinor > 0 {
			lines = append(lines, payments.HostedCheckoutLine{
				Name: strings.TrimSpace(item.ProductTitle), Amount: item.TotalMinor, Quantity: item.Qty,
			})
		}
	}
	if itemTotal != shopPart || !payments.LinesMatch(lines, ticketPart+shopPart) {
		return nil, errors.New("payment lines disagree with the checkout")
	}
	return lines, nil
}

// recordCartPageAttempt writes both payment portions together and records
// fallback attempts under the same lock order, even without paid products.
func (h *Handler) recordCartPageAttempt(ctx context.Context, a pageAttempt, shopPart int64, lines []payments.HostedCheckoutLine) (gen.PaymentIntentRow, error) {
	if shopPart == 0 && a.supersededID == uuid.Nil {
		return h.recordPageAttempt(ctx, a)
	}
	var pi gen.PaymentIntentRow
	err := txretry.Do(ctx, txretry.DefaultAttempts, func() error {
		var err error
		pi, err = h.recordCartPageAttemptOnce(ctx, a, shopPart, lines)
		return err
	})
	return pi, err
}

func (h *Handler) recordCartPageAttemptOnce(ctx context.Context, a pageAttempt, shopPart int64, lines []payments.HostedCheckoutLine) (gen.PaymentIntentRow, error) {
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return gen.PaymentIntentRow{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := gen.New(tx)
	// Change the old attempt before locking the checkout, as the webhook
	// does. A refused page rolls this write back with the rest of the attempt.
	if a.supersededID != uuid.Nil {
		if _, err := q.MarkPaymentIntentSuperseded(ctx, a.supersededID); err != nil {
			return gen.PaymentIntentRow{}, err
		}
	}
	cs, err := q.LockLinkedShopCheckout(ctx, a.checkoutSessionID)
	if err != nil {
		return gen.PaymentIntentRow{}, err
	}
	if cs.State != "pricing_confirmed" || cs.OrgID != a.orgID ||
		(a.holdReservationID != uuid.Nil && cs.ReservationID != a.holdReservationID) {
		return gen.PaymentIntentRow{}, errHoldClosedForPage
	}
	hold, err := q.LockHoldAfterCheckout(ctx, cs.ReservationID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !holdLive(hold, time.Now().UTC())) {
		return gen.PaymentIntentRow{}, errHoldClosedForPage
	}
	if err != nil {
		return gen.PaymentIntentRow{}, err
	}
	if shopPart > 0 {
		order, err := q.GetOrderByCheckoutSession(ctx, cs.ID)
		if err == nil {
			order, err = q.LockOrderForUpdate(ctx, order.ID, cs.OrgID)
		}
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && (order.Status != ordering.StatusPendingPayment || order.ReservationID != cs.ReservationID)) {
			return gen.PaymentIntentRow{}, errHoldClosedForPage
		}
		if err != nil {
			return gen.PaymentIntentRow{}, err
		}
	}
	tickets, products, err := hcheckout.PayableTotal(ctx, tx, cs)
	if err != nil {
		return gen.PaymentIntentRow{}, err
	}
	if products != shopPart || tickets+products != a.amount {
		return gen.PaymentIntentRow{}, errors.New("checkout amount changed before payment was recorded")
	}
	if products > 0 {
		currentLines, err := loadHostedLines(ctx, q, cs, tickets, products)
		if err != nil {
			return gen.PaymentIntentRow{}, err
		}
		if !slices.Equal(currentLines, lines) {
			return gen.PaymentIntentRow{}, errors.New("checkout lines changed before payment was recorded")
		}
	}
	var pi gen.PaymentIntentRow
	if a.reuseExisting {
		pi, err = q.GetPaymentIntentByProviderID(ctx, a.providerPaymentID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return gen.PaymentIntentRow{}, err
		}
	}
	if pi.ID == uuid.Nil {
		pi, err = insertPageAttempt(ctx, q, a)
		if err != nil {
			return gen.PaymentIntentRow{}, err
		}
		if shopPart > 0 {
			if _, err := tx.Exec(ctx, `UPDATE payment_intents SET shop_amount = $2 WHERE id = $1`, pi.ID, shopPart); err != nil {
				return gen.PaymentIntentRow{}, err
			}
			pi.ShopAmount = shopPart
		}
	}
	if pi.CheckoutSessionID == nil || *pi.CheckoutSessionID != cs.ID || pi.Amount != a.amount || pi.ShopAmount != shopPart {
		return gen.PaymentIntentRow{}, errors.New("stored payment attempt disagrees with the checkout")
	}
	return pi, tx.Commit(ctx)
}

// pageExpiry is the expiry the provider page is created with.
func (in hostedPaymentInput) pageExpiry(grace time.Duration) time.Time {
	if !in.PageExpiresAt.IsZero() {
		return in.PageExpiresAt
	}
	return in.ExpiresAt.Add(-grace)
}

// hostedPaymentStartTimeout bounds the post-commit payment step (provider
// call plus the payment_intents writes) once it is detached from the
// client's request context.
const hostedPaymentStartTimeout = 45 * time.Second

// startHostedPayment creates the provider-hosted payment page and records the
// payment_intents row, returning the URL to redirect the buyer to.
//
// On any failure it writes the HTTP error itself and reports ok=false.
//
// When the refusal is DEFINITIVE (a typed PaymentStartError, so nothing was
// sent to the provider, or a payments.HostedCheckoutRefusedError, so the
// provider answered and no page the buyer could pay on was handed out)
// the hold is released and the order closed at once through the buyer-cancel
// path (hcheckout.CancelUnpaidCheckout, reason payment_start_refused) — the
// one existing write path for "close an unpaid checkout", never a
// hand-written rollback. A payment attempt recorded before the call (AllPay)
// stays open without a page: payment.allpay_cancel_links closes the order at
// AllPay. Any other failure (a timeout, a 5xx, a lost answer: the provider
// MAY have created a page) leaves the hold to the reservation / order
// sweeps, exactly as an abandoned cart.
func (h *Handler) startHostedPayment(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	in hostedPaymentInput,
) (redirectURL string, ok bool) {
	// The checkout transaction has already committed: a buyer who closes the
	// tab now must not abort the provider call or the writes after it, or
	// the order exists with no payment behind it. Detached from the client,
	// bounded on its own.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hostedPaymentStartTimeout)
	defer cancel()
	if h.paymentStarter == nil {
		// Loud on purpose: a deployment that confirms carts it cannot charge
		// is misconfigured, and every buyer hitting this loses their seats.
		h.logger.Error("public_feed_checkout: no payment starter is wired; a paid checkout cannot be completed",
			slog.String("checkout_session_id", in.Session.ID.String()),
			slog.String("org_id", in.CheckCtx.OrgID.String()),
		)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			ErrCodePaymentNotConfigured, "Online payment is not set up here yet. Contact the organizer.", r,
		))
		return "", false
	}

	// For a provider that files the payment under arena's own reference
	// (AllPay), the payment_intents row is written BEFORE the provider call:
	// a lost answer or a crash mid-call then leaves an attempt the
	// checkout.payment_recover job can ask the provider about, never a
	// checkout with no payment behind it (П-19).
	csID := in.Session.ID
	var attemptID uuid.UUID
	var recordAttempt func(context.Context, PaymentAttempt) error
	if h.checkoutQueries != nil {
		recordAttempt = func(ctx context.Context, a PaymentAttempt) error {
			var pi gen.PaymentIntentRow
			var err error
			if in.ShopAmount > 0 {
				attempt := newPageAttempt(in, a.Provider, a.ProviderPaymentID, "", a.Config)
				attempt.amount = in.amount()
				// Keep the deadline sent to the provider even when its answer is lost.
				attempt.pageExpiresAt = in.pageExpiry(h.paymentGrace)
				pi, err = h.recordCartPageAttempt(ctx, attempt, in.ShopAmount, in.Lines)
			} else {
				pi, err = h.checkoutQueries.InsertHostedPaymentAttempt(ctx,
					&csID, in.CheckCtx.OrgID, a.Provider, a.ProviderPaymentID,
					in.amount(), in.Breakdown.Currency, a.Config,
				)
			}
			if err != nil {
				h.logger.Error("public_feed_checkout: recording the payment attempt failed; the provider is not called",
					slog.String("checkout_session_id", csID.String()),
					slog.String("provider", a.Provider),
					slog.String("error", err.Error()),
				)
				return err
			}
			attemptID = pi.ID
			return nil
		}
	}

	result, err := h.paymentStarter.StartHostedCheckout(ctx, HostedCheckoutRequest{
		OrgID:             in.CheckCtx.OrgID,
		ChannelID:         in.CheckCtx.SalesChannelID,
		CheckoutSessionID: in.Session.ID,
		CheckoutToken:     in.CheckoutToken,
		OrderID:           in.OrderID,
		Amount:            in.amount(),
		Currency:          in.Breakdown.Currency,
		Lines:             in.Lines,
		ProductName:       h.hostedLineItemName(ctx, in.CheckCtx),
		BuyerEmail:        in.Buyer.Email,
		BuyerName:         derefOr(in.Buyer.Name),
		BuyerPhone:        derefOr(in.Buyer.Phone),
		ReturnURL:         in.ReturnBase,
		ExpiresAtUnix:     in.pageExpiry(h.paymentGrace).Unix(),
		BuyerLocale:       in.Buyer.Locale,
		RecordAttempt:     recordAttempt,
	})
	if err != nil {
		var refused *payments.HostedCheckoutRefusedError
		isRefused := errors.As(err, &refused)
		pse, isTyped := AsPaymentStartError(err)
		// A typed refusal (nothing was sent to the provider) or the
		// provider's definitive refusal leaves nothing the buyer could pay
		// on, so the places go back NOW instead of after the payment window
		// (F-BR-03: ~33 minutes, and the cheap price step used up). The
		// provider's own refusal does so after a recorded attempt too
		// (AllPay in test mode on a live config): the page address never
		// left arena.
		if isRefused || (isTyped && attemptID == uuid.Nil) {
			in.RefusedPaymentID = attemptID
			h.releaseRefusedCheckout(ctx, r, in)
		}
		if isRefused && refused.Reason == payments.HostedCheckoutRefusalInvalidEmail {
			h.logger.Warn("public_feed_checkout: the payment provider refused the buyer's e-mail address",
				slog.String("code", ErrCodeInvalidEmail),
				slog.String("checkout_session_id", in.Session.ID.String()),
				slog.String("org_id", in.CheckCtx.OrgID.String()),
				slog.String("error", err.Error()),
			)
			writeInvalidEmail(w, r)
			return "", false
		}
		if isTyped {
			h.logger.Error("public_feed_checkout: payment cannot be started",
				slog.String("code", pse.Code),
				slog.String("checkout_session_id", in.Session.ID.String()),
				slog.String("org_id", in.CheckCtx.OrgID.String()),
				slog.String("error", pse.Message),
			)
			httputil.WriteJSON(w, pse.Status, httputil.ErrorEnvelope(pse.Code, pse.Message, r))
			return "", false
		}
		h.logger.Error("public_feed_checkout: payment provider refused to create a hosted checkout",
			slog.String("checkout_session_id", in.Session.ID.String()),
			slog.String("org_id", in.CheckCtx.OrgID.String()),
			slog.String("error", err.Error()),
		)
		// 503, NOT 502, and that is not a cosmetic choice: this endpoint is
		// public and sits behind Cloudflare, which REPLACES an origin 502
		// with its own 16-byte "error code: 502" text/plain page. The JSON
		// envelope — and therefore the error code the widget shows the buyer
		// — never survives the hop. Verified 2026-09-20 by curling the origin
		// directly with --resolve: correct JSON at the origin, Cloudflare's
		// stub on the public URL. A 503 is passed through untouched. Do not
		// "fix" this back to 502.
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			ErrCodePaymentStartFailed, "The payment service could not start this payment. Try again in a minute.", r,
		))
		return "", false
	}

	if result.AttemptRecorded {
		// The payment row exists already; only its page is new. A failed
		// write does not stop the buyer: the URL is in hand, the webhook
		// finds the row by its id, and the recovery job fills the page.
		if _, err := h.checkoutQueries.SetPaymentIntentHostedURL(ctx, attemptID, result.RedirectURL); err != nil {
			h.logger.Warn("public_feed_checkout: storing the payment page of a recorded attempt failed",
				slog.String("checkout_session_id", in.Session.ID.String()),
				slog.String("payment_intent_id", attemptID.String()),
				slog.String("error", err.Error()),
			)
		}
	} else if h.checkoutQueries != nil {
		// The hosted SESSION id (cs_…) is the provider_payment_id: it is what
		// every checkout.session.* webhook event identifies this payment by.
		// The attempt and its page expiry in one row; on the hold path under
		// the hold's row lock, refused when the hold closed meanwhile.
		attempt := newPageAttempt(in, result.Provider, result.SessionID, result.RedirectURL, result.Config)
		attempt.amount = in.amount()
		_, err := h.recordCartPageAttempt(ctx, attempt, in.ShopAmount, in.Lines)
		if errors.Is(err, errHoldClosedForPage) {
			h.refuseClosedHoldPage(ctx, w, r, in.CheckCtx.OrgID, in.CheckCtx.SalesChannelID, csID, result.Provider, result.SessionID)
			return "", false
		}
		if err != nil {
			// The buyer's money would arrive against a payment intent that
			// does not exist and the webhook would 404 it, so this is fatal
			// — better to lose the cart now than the payment later.
			h.logger.Error("public_feed_checkout: recording the payment intent failed; refusing to redirect",
				slog.String("checkout_session_id", in.Session.ID.String()),
				slog.String("provider_payment_id", result.SessionID),
				slog.String("error", err.Error()),
			)
			httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
				ErrCodePaymentStartFailed, "We could not start the payment. Try again in a minute.", r,
			))
			return "", false
		}
	}

	h.logger.Info("public_feed_checkout: hosted payment started",
		slog.String("checkout_session_id", in.Session.ID.String()),
		slog.String("org_id", in.CheckCtx.OrgID.String()),
		slog.String("provider_payment_id", result.SessionID),
		slog.Int64("amount", in.amount()),
		slog.String("currency", in.Breakdown.Currency),
	)
	return result.RedirectURL, true
}

// hostedLineItemName labels the single line item on the hosted page. The
// event title is what a buyer recognises on their card statement and on
// Stripe's own receipt; a lookup failure degrades to a generic label rather
// than failing the sale.
func (h *Handler) hostedLineItemName(ctx context.Context, checkCtx gen.PublicCheckoutContextRow) string {
	if h.eventQueries != nil {
		if ev, err := h.eventQueries.GetEventByID(ctx, checkCtx.EventID, ""); err == nil {
			if title := strings.TrimSpace(ev.Name); title != "" {
				return title
			}
		}
	}
	return "Tickets"
}

// paymentStartRefusedActor is the audit actor_label of a checkout closed
// because the provider refused to open its payment page.
const paymentStartRefusedActor = "system:payment_start_refused"

// releaseRefusedCheckout gives the hold back and closes the order of a
// checkout whose payment page the provider definitively refused, through
// the buyer-cancel path. Best effort: a failure is logged and the sweeps
// release the hold as before.
func (h *Handler) releaseRefusedCheckout(ctx context.Context, r *http.Request, in hostedPaymentInput) {
	if h.pool == nil || h.checkoutQueries == nil {
		return
	}
	via, _ := audit.ClientChannelFromContext(r.Context())
	res, err := hcheckout.CancelUnpaidCheckout(ctx, h.pool, h.checkoutQueries, h.audit, hcheckout.BuyerCancelInput{
		CheckoutSessionID: in.Session.ID,
		ActorLabel:        paymentStartRefusedActor,
		Reason:            hcheckout.PaymentStartRefusedReason,
		RefusedPaymentID:  in.RefusedPaymentID,
		KeepHold:          in.KeepHold,
		Via:               via,
		IP:                h.clientIP(r),
		Now:               time.Now().UTC(),
	})
	if err != nil {
		h.logger.Warn("public_feed_checkout: releasing the hold of a refused payment failed; the sweeps release it",
			slog.String("checkout_session_id", in.Session.ID.String()),
			slog.String("error", err.Error()),
		)
		return
	}
	h.logger.Info("public_feed_checkout: the provider refused the payment page; the hold went back",
		slog.String("checkout_session_id", in.Session.ID.String()),
		slog.String("outcome", string(res.Outcome)),
	)
}

// AsPaymentStartError unwraps a typed payment-start failure, or reports false
// for a raw provider/transport error (which the caller answers 502 with).
func AsPaymentStartError(err error) (*PaymentStartError, bool) {
	var pse *PaymentStartError
	if errors.As(err, &pse) {
		return pse, true
	}
	return nil, false
}
