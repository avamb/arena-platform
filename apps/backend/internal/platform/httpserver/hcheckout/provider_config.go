// provider_config.go — AB-41: payment_provider_configs is READ by checkout.
//
// Before AB-41 the table, its CRUD API and the Payment Configs UI were a
// dead end: checkout resolved the provider from sales_channels and
// POST /v1/payment-intents took `provider` as free text from the client.
// Now:
//
//   - sales_channels keeps deciding WHICH provider (channel.provider);
//   - payment_provider_configs supplies THE CREDENTIALS and the go/no-go:
//     the org must hold an active, fully configured config for that
//     provider or the payment path fails with a specific 422 — never a
//     silent fall-through to a default;
//   - clients no longer choose the provider: a supplied value that
//     contradicts the channel is rejected.
//
// KYB decision (AB-41 step 5, decided here): organizations.kyb_status
// gates going LIVE. A `mode=live` config is only usable (and only
// activatable, see hpayments) when the org is `verified`; `test` configs
// are unrestricted so integration work never waits on verification.
package hcheckout

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	paymodules "github.com/abhteam/arena_new/apps/backend/internal/app/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/paymentmode"
)

// Provider-config error codes (422).
const (
	ErrCodeProviderNotConfigured = "payment.provider_not_configured"
	ErrCodeProviderInactive      = "payment.provider_inactive"
	ErrCodeProviderMissingFields = "payment.provider_missing_required_fields"
	ErrCodeProviderKYBRequired   = "payment.provider_kyb_required"
	ErrCodeProviderMismatch      = "payment.provider_mismatch"

	kybVerified                    = "verified"
	providerConfigStatusConfigured = "configured"
	providerConfigModeLive         = "live"
)

// ProviderConfigError is the typed outcome of a failed resolution.
type ProviderConfigError struct {
	Code    string
	Message string
	Details map[string]any
	// Transient: the configuration could not be READ (a database error),
	// as opposed to "the organization has no usable configuration". The
	// checkout paths answer it like before (same code); the refund engine
	// must treat it as an unknown outcome and retry, never as a refusal
	// (PAY-03 review H1).
	Transient bool
}

func (e *ProviderConfigError) Error() string { return e.Code + ": " + e.Message }

// SelectProviderConfig is the pure decision: given an org's config rows,
// the channel's provider and the org's kyb_status, pick the usable config
// or explain why none is. Preference when both modes are usable: live. It
// serves payments that already exist; see SelectSaleProviderConfig.
func SelectProviderConfig(rows []gen.PaymentProviderConfigRow, provider, kybStatus string) (gen.PaymentProviderConfigRow, *ProviderConfigError) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	var candidates []gen.PaymentProviderConfigRow
	for _, r := range rows {
		if r.DeletedAt == nil && strings.EqualFold(r.Provider, provider) {
			candidates = append(candidates, r)
		}
	}
	if len(candidates) == 0 {
		return gen.PaymentProviderConfigRow{}, &ProviderConfigError{
			Code:    ErrCodeProviderNotConfigured,
			Message: "the organization has no payment provider config for " + provider,
			Details: map[string]any{"provider": provider},
		}
	}
	var (
		best       *gen.PaymentProviderConfigRow
		sawMissing bool
		sawKYB     bool
	)
	for i := range candidates {
		c := candidates[i]
		switch {
		case !c.IsActive:
			// inactive — fall through to the generic inactive error below
		case c.Status != providerConfigStatusConfigured:
			sawMissing = true
		case c.Mode == "live" && kybStatus != kybVerified:
			sawKYB = true
		default:
			if best == nil || (c.Mode == "live" && best.Mode != "live") {
				cc := c
				best = &cc
			}
		}
	}
	if best != nil {
		return *best, nil
	}
	switch {
	case sawKYB:
		return gen.PaymentProviderConfigRow{}, &ProviderConfigError{
			Code:    ErrCodeProviderKYBRequired,
			Message: "only a live payment config exists and the organization is not KYB-verified",
			Details: map[string]any{"provider": provider, "kyb_status": kybStatus},
		}
	case sawMissing:
		return gen.PaymentProviderConfigRow{}, &ProviderConfigError{
			Code:    ErrCodeProviderMissingFields,
			Message: "the payment provider config is missing required credential fields",
			Details: map[string]any{"provider": provider},
		}
	default:
		return gen.PaymentProviderConfigRow{}, &ProviderConfigError{
			Code:    ErrCodeProviderInactive,
			Message: "the payment provider config is inactive",
			Details: map[string]any{"provider": provider},
		}
	}
}

// SelectSaleProviderConfig is the decision for a NEW sale. A provider the
// organization has any not deleted live config of, whatever its state, is
// sold through live configs only: a switched-off, incomplete or not yet
// verified live config refuses the sale, a test config never replaces it. An
// organization with only test configs keeps selling through them.
func SelectSaleProviderConfig(rows []gen.PaymentProviderConfigRow, provider, kybStatus string) (gen.PaymentProviderConfigRow, *ProviderConfigError) {
	name := strings.TrimSpace(provider)
	var live []gen.PaymentProviderConfigRow
	for _, r := range rows {
		if r.DeletedAt == nil && r.Mode == providerConfigModeLive && strings.EqualFold(r.Provider, name) {
			live = append(live, r)
		}
	}
	if len(live) > 0 {
		rows = live
	}
	return SelectProviderConfig(rows, provider, kybStatus)
}

// ResolveSaleProviderConfig is the configuration a NEW payment is taken
// with: a payment page or an embedded form, the pre-flights before a hold, a
// staff-created intent, a subscription capture or charge. Everything about a
// payment that already exists (refund, read-back, page expiry, webhook
// secret, a staff completion with a succeeded payment) uses
// ResolvePaymentConfig or ResolveProviderConfig.
func ResolveSaleProviderConfig(ctx context.Context, q *gen.Queries, orgID uuid.UUID, provider string) (gen.PaymentProviderConfigRow, *ProviderConfigError) {
	return resolveProviderConfig(ctx, q, orgID, provider, SelectSaleProviderConfig)
}

// ResolveProviderConfig is the configuration the organization works with now:
// the org's configs + kyb_status through SelectProviderConfig. It is for money
// that exists when no single payment is known; one payment is served through
// ResolvePaymentConfig, a new sale through ResolveSaleProviderConfig. A nil
// queries handle yields a not-configured error — the caller must never fall
// through to a default.
func ResolveProviderConfig(ctx context.Context, q *gen.Queries, orgID uuid.UUID, provider string) (gen.PaymentProviderConfigRow, *ProviderConfigError) {
	return resolveProviderConfig(ctx, q, orgID, provider, SelectProviderConfig)
}

// PaymentConfig is the configuration one existing payment is served with.
type PaymentConfig struct {
	gen.PaymentProviderConfigRow
	// Recorded: it is the one the payment was started with. false: nobody
	// recorded it, this is what the organization uses now.
	Recorded bool
	// Replaced: another configuration of the same provider account, because
	// the payment's own one has no working key (ResolvePaymentAccount).
	Replaced bool
}

// ResolvePaymentConfig is the configuration everything about ONE existing
// payment goes through: its refund, a read-back, a lookup, closing its page.
// It is the configuration the payment was started with
// (payment_intents.provider_config_id), switched off or deleted included: only
// that merchant account has the money. One without keys is refused (and
// returned with the error); a call to the provider goes through
// ResolvePaymentAccount. A payment recorded before migration 0265
// keeps ResolveProviderConfig, among the configurations of its mode when the
// mode is known (paymentmode).
func ResolvePaymentConfig(ctx context.Context, q *gen.Queries, paymentID uuid.UUID) (PaymentConfig, *ProviderConfigError) {
	refuse := func(code, message, provider string, transient bool) (PaymentConfig, *ProviderConfigError) {
		return PaymentConfig{}, &ProviderConfigError{Code: code, Message: message,
			Details: map[string]any{"provider": provider}, Transient: transient}
	}
	if q == nil {
		return refuse(ErrCodeProviderNotConfigured, "payment provider configs are not available", "", true)
	}
	var orgID uuid.UUID
	var provider string
	var configID *uuid.UUID
	var mode *string
	err := q.DB().QueryRow(ctx, `SELECT pi.org_id, pi.provider, pi.provider_config_id, `+paymentmode.SQL("pi")+`
		FROM payment_intents pi WHERE pi.id = $1`, paymentID).Scan(&orgID, &provider, &configID, &mode)
	if errors.Is(err, pgx.ErrNoRows) {
		return refuse(ErrCodeProviderNotConfigured, "there is no payment "+paymentID.String(), "", false)
	}
	if err != nil {
		return refuse(ErrCodeProviderNotConfigured, "failed to load the payment", "", true)
	}
	if configID == nil {
		cfg, cfgErr := resolveProviderConfig(ctx, q, orgID, provider,
			func(rows []gen.PaymentProviderConfigRow, provider, kyb string) (gen.PaymentProviderConfigRow, *ProviderConfigError) {
				if mode != nil {
					rows = slices.DeleteFunc(slices.Clone(rows), func(r gen.PaymentProviderConfigRow) bool { return r.Mode != *mode })
				}
				return SelectProviderConfig(rows, provider, kyb)
			})
		return PaymentConfig{PaymentProviderConfigRow: cfg}, cfgErr
	}
	cfg, err := q.GetPaymentProviderConfigByIDUnscoped(ctx, *configID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return refuse(ErrCodeProviderNotConfigured, "failed to load the payment provider config of the payment", provider, true)
	}
	if err != nil || cfg.OrgID != orgID || !strings.EqualFold(cfg.Provider, provider) || (mode != nil && cfg.Mode != *mode) {
		return refuse(ErrCodeProviderNotConfigured, "the payment provider config the payment was made with is gone", provider, false)
	}
	if e, ok := paymodules.Registry().Get(cfg.Provider); ok {
		for _, key := range e.Descriptor.CredentialKeys() {
			if SecretFieldFromConfig(cfg, key) == "" {
				_, err := refuse(ErrCodeProviderMissingFields,
					"the payment provider config the payment was made with ("+cfg.ID.String()+") has no "+key, provider, false)
				return PaymentConfig{PaymentProviderConfigRow: cfg, Recorded: true}, err
			}
		}
	}
	return PaymentConfig{PaymentProviderConfigRow: cfg, Recorded: true}, nil
}

type providerConfigSelector func([]gen.PaymentProviderConfigRow, string, string) (gen.PaymentProviderConfigRow, *ProviderConfigError)

func resolveProviderConfig(ctx context.Context, q *gen.Queries, orgID uuid.UUID, provider string, choose providerConfigSelector) (gen.PaymentProviderConfigRow, *ProviderConfigError) {
	if q == nil {
		return gen.PaymentProviderConfigRow{}, &ProviderConfigError{
			Code:      ErrCodeProviderNotConfigured,
			Message:   "payment provider configs are not available",
			Details:   map[string]any{"provider": provider},
			Transient: true,
		}
	}
	rows, err := q.ListPaymentProviderConfigsByOrg(ctx, orgID)
	if err != nil {
		return gen.PaymentProviderConfigRow{}, &ProviderConfigError{
			Code:      ErrCodeProviderNotConfigured,
			Message:   "failed to load payment provider configs",
			Details:   map[string]any{"provider": provider},
			Transient: true,
		}
	}
	kyb := ""
	if org, orgErr := q.GetOrganizationByID(ctx, orgID); orgErr == nil {
		kyb = org.KybStatus
	} else if !errors.Is(orgErr, pgx.ErrNoRows) {
		return gen.PaymentProviderConfigRow{}, &ProviderConfigError{
			Code:      ErrCodeProviderNotConfigured,
			Message:   "failed to load the organization",
			Details:   map[string]any{"provider": provider},
			Transient: true,
		}
	}
	return choose(rows, provider, kyb)
}

// defaultWebhookSecretKey is the secrets key read for a provider whose
// descriptor names no webhook secret (a declared provider, or one arena does
// not know) — the key the lookup used before the registry existed.
const defaultWebhookSecretKey = "webhook_secret"

// WebhookSecretFromConfig extracts the provider's webhook signing secret
// from a config's secrets blob: the key the provider's Descriptor marks as
// its WebhookSecret (a module that signs callbacks with its request key,
// like Flitt's payment key, marks that one). Empty when absent.
func WebhookSecretFromConfig(cfg gen.PaymentProviderConfigRow) string {
	if len(cfg.Secrets) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(cfg.Secrets, &m); err != nil {
		return ""
	}
	key := defaultWebhookSecretKey
	if e, ok := paymodules.Registry().Get(cfg.Provider); ok {
		if k := e.Descriptor.WebhookSecretKey(); k != "" {
			key = k
		}
	}
	if v, ok := m[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// SecretFieldFromConfig reads one named key out of a provider config's
// secrets blob (e.g. stripe's "api_key"). Empty when absent or unparsable.
//
// Each organizer holds their OWN provider account in this wave — there is no
// Stripe Connect and no platform key — so every call that talks to a
// provider on an org's behalf must take its credential from here, never from
// process env.
func SecretFieldFromConfig(cfg gen.PaymentProviderConfigRow, field string) string {
	if len(cfg.Secrets) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(cfg.Secrets, &m); err != nil {
		return ""
	}
	if v, ok := m[field].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// channelProviderForCheckout resolves the sales channel's provider for a
// checkout session (the authority on WHICH provider).
func (h *Handler) channelProviderForCheckout(ctx context.Context, cs gen.CheckoutSessionRow) (string, error) {
	if h.channelQueries == nil {
		return "", errors.New("channel queries unavailable")
	}
	ch, err := h.channelQueries.GetSalesChannelByIDAnyKind(ctx, cs.ChannelID, cs.OrgID)
	if err != nil {
		return "", err
	}
	return ch.Provider, nil
}

// providerPaymentIDFromEnvelope pulls `data.object.id` out of a provider
// event envelope (Stripe's shape — see stripeEventEnvelope in
// payment_intents.go). Returns "" for anything that is not that shape.
//
// This is the id arena stored as payment_intents.provider_payment_id: the
// pi_… for a direct PaymentIntent flow, the cs_… for a hosted Checkout
// Session. Either way it resolves the owning organization, and therefore
// whose webhook signing secret must verify this request.
func providerPaymentIDFromEnvelope(body []byte) string {
	var env struct {
		Type string `json:"type"`
		Data *struct {
			Object struct {
				ID string `json:"id"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return ""
	}
	if env.Type == "" || env.Data == nil {
		return ""
	}
	return strings.TrimSpace(env.Data.Object.ID)
}

// legacyWebhookKind names the legacy route a body arrived on. Each route
// resolves the organization from the SAME id its processing then uses, so
// the organization whose secret verifies the body is the owner of the row
// that moves.
type legacyWebhookKind int

const (
	// legacyWebhookPayment is POST /v1/payment-intents/webhook: the row is
	// found by the provider payment id of the envelope (data.object.id).
	legacyWebhookPayment legacyWebhookKind = iota
	// legacyWebhookRefund is POST /v1/refunds/webhook: the row is found by
	// arena's refund_id.
	legacyWebhookRefund
)

// webhookSecretsFromOrgConfig locates the organization behind an inbound
// legacy webhook body and returns it with, per provider the legacy route can
// authenticate (legacyWebhookProviders), the webhook secret from its usable
// payment_provider_configs row. The payment route reads ONLY the envelope's
// provider payment id, the refund route ONLY refund_id: the ids the
// processing uses. A missing entry means "no per-org secret": the caller
// falls back to the process-env secrets. Never errors: a lookup problem
// simply yields the fallback, and the signature is still verified.
func (h *Handler) webhookSecretsFromOrgConfig(ctx context.Context, body []byte, kind legacyWebhookKind) legacyOrgSecrets {
	if h.orgQueries == nil {
		return legacyOrgSecrets{}
	}
	var orgID uuid.UUID
	switch kind {
	case legacyWebhookPayment:
		// A genuine provider event envelope carries only the provider's id
		// (data.object.id), which is also the id processPaymentWebhook looks
		// the intent up by. Two organizers on two separate Stripe accounts
		// each verify with their own secret this way.
		id := providerPaymentIDFromEnvelope(body)
		if id == "" || h.paymentIntentQueries == nil {
			return legacyOrgSecrets{}
		}
		pi, err := h.paymentIntentQueries.GetPaymentIntentByProviderID(ctx, id)
		if err != nil {
			return legacyOrgSecrets{}
		}
		orgID = pi.OrgID
	case legacyWebhookRefund:
		var probe struct {
			RefundID string `json:"refund_id"`
		}
		if err := json.Unmarshal(body, &probe); err != nil || probe.RefundID == "" || h.refundQueries == nil {
			return legacyOrgSecrets{}
		}
		id, err := uuid.Parse(probe.RefundID)
		if err != nil {
			return legacyOrgSecrets{}
		}
		ref, err := h.refundQueries.GetRefundByID(ctx, id)
		if err != nil {
			return legacyOrgSecrets{}
		}
		orgID = ref.OrgID
	default:
		return legacyOrgSecrets{}
	}
	out, configs := map[string]string{}, map[string]uuid.UUID{}
	for _, provider := range legacyWebhookProviders() {
		if cfg, cfgErr := ResolveProviderConfig(ctx, h.orgQueries, orgID, provider); cfgErr == nil {
			if secret := WebhookSecretFromConfig(cfg); secret != "" {
				out[provider], configs[provider] = secret, cfg.ID
			}
		}
	}
	return legacyOrgSecrets{OrgID: &orgID, Secrets: out, Configs: configs}
}
