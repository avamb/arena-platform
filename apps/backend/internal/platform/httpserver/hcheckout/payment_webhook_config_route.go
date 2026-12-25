// payment_webhook_config_route.go — POST /v1/payment-intents/webhook/{config_id}
//
// Why a second webhook route exists at all.
//
// Each organizer connects their OWN Stripe account, and that account is
// shared with whatever else they sell online. Their endpoint therefore
// delivers arena events AND events for payments arena has never heard of, all
// down the same URL. On the un-suffixed route that ends badly twice over:
//
//   - A foreign `cs_…` / `pi_…` matches no payment intent, so the org behind
//     the delivery cannot be resolved, so no per-org signing secret can be
//     chosen — the request is answered 401 (or 404 once past the signature).
//   - Stripe treats both as a failing endpoint: it retries for up to three
//     days and mails the account owner that arena is broken.
//
// The config id in the path fixes both. It names the
// payment_provider_configs row up front, so the signature is checked against
// exactly one known secret before anything else happens, and a VERIFIED event
// that turns out not to be arena's is acknowledged with 200 instead of 404.
//
// What this route does NOT relax:
//
//   - The signature must verify against THAT config's secret. There is no
//     env-secret fallback here, ever — the whole point is a known account.
//   - A payment intent found under a foreign organization is treated as "not
//     ours", identically to one that does not exist. Signing an event with
//     your own account's secret proves the delivery is yours; it does not
//     make someone else's order yours.
//
// The state machine itself is NOT duplicated: both routes run
// processPaymentWebhook.
package hcheckout

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/observability"
)

// HandlePaymentIntentWebhookForConfig serves
// POST /v1/payment-intents/webhook/{config_id}.
//
// Unauthenticated until the signature check, like every provider webhook.
// The only work done before that check is ONE primary-key read of
// payment_provider_configs, so an unauthenticated caller cannot make this
// route expensive.
//
// Answers, in order:
//
//	400 — unreadable / empty body, or a config_id that is not a UUID
//	404 — unknown config, or a retired one (switched off, incomplete,
//	      deleted) whose delivery does not verify (no detail: the response
//	      must not let a caller enumerate which config ids exist)
//	401 — an active config has no signing secret, or the signature does not
//	      verify
//	200 — everything else, including a verified event that is not arena's
//
// A retired config still receives: a buyer may pay on a page that was opened
// before the config was switched off, replaced or deleted, and refunds and
// disputes of its payments arrive for months. Its own secret proves the
// delivery exactly like an active config's does.
func (h *Handler) HandlePaymentIntentWebhookForConfig(w http.ResponseWriter, r *http.Request) {
	// Read the body first: the HMAC is computed over the raw bytes, and a
	// forged request must be rejected without revealing anything about
	// service state.
	body, err := io.ReadAll(io.LimitReader(r.Body, 512*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"webhook.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"webhook.empty_body", "request body is required", r))
		return
	}

	configID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "config_id")))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"webhook.invalid_config_id", "config_id must be a valid UUID", r))
		return
	}

	cfg, ok := h.webhookConfig(r, configID)
	if !ok {
		writeWebhookConfigNotFound(w, r)
		return
	}
	retired := retiredConfigReason(cfg)

	secret := WebhookSecretFromConfig(cfg)
	if secret == "" && retired != "" {
		h.refuseRetiredConfig(w, r, cfg, retired, "no webhook secret")
		return
	}
	if secret == "" {
		// The organizer saved a config but never pasted their signing secret.
		// Refusing is the only safe answer — accepting unsigned events on a
		// route whose entire purpose is "this account is known" would make
		// the config id a bearer token anyone could guess.
		h.logger.Warn("webhook: payment config has no webhook secret; rejecting",
			slog.String("config_id", configID.String()),
			slog.String("provider", cfg.Provider),
		)
		h.recordSignatureFailure(observability.RouteKindConfig)
		h.recordWebhookEvent(observability.PaymentWebhookEventOther, webhookOutcomeRejected)
		httputil.WriteJSON(w, http.StatusUnauthorized, httputil.ErrorEnvelope(
			"webhook.invalid_signature", "webhook signature verification failed", r))
		return
	}

	event, entryDesc, sigErr := h.verifyConfigWebhookSignature(r, body, cfg)
	if sigErr != nil && errors.Is(sigErr, payments.ErrProviderUnreachable) {
		// The signature verified, but the module must confirm the event with
		// the provider first (AllPay reads a paid order back) and could not.
		// 503 makes the provider deliver it again later; nothing was written.
		h.logger.Warn("webhook: the provider could not confirm a signed event; asking for a redelivery",
			slog.String("config_id", configID.String()),
			slog.String("provider", cfg.Provider),
			slog.String("error", sigErr.Error()),
		)
		h.recordWebhookEvent(observability.PaymentWebhookEventOther, webhookOutcomeError)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"webhook.provider_unconfirmed", "the payment provider could not confirm the event; deliver it again later", r))
		return
	}
	if sigErr != nil && retired != "" {
		h.refuseRetiredConfig(w, r, cfg, retired, sigErr.Error())
		return
	}
	if sigErr != nil {
		h.logger.Warn("webhook: invalid signature on the per-config route; rejecting request",
			slog.String("config_id", configID.String()),
			slog.String("provider", cfg.Provider),
			slog.String("error", sigErr.Error()),
			slog.String("remote_addr", r.RemoteAddr),
		)
		h.recordSignatureFailure(observability.RouteKindConfig)
		h.recordWebhookEvent(observability.PaymentWebhookEventOther, webhookOutcomeRejected)
		httputil.WriteJSON(w, http.StatusUnauthorized, httputil.ErrorEnvelope(
			"webhook.invalid_signature", "webhook signature verification failed", r))
		return
	}

	if retired != "" {
		h.logger.Info("webhook: a verified event arrived on a retired payment config; processing it",
			slog.String("config_id", configID.String()),
			slog.String("org_id", cfg.OrgID.String()),
			slog.String("provider", cfg.Provider),
			slog.String("config_state", retired),
		)
	}

	orgID := cfg.OrgID
	route := webhookRoute{
		Kind:          observability.RouteKindConfig,
		ExpectedOrgID: &orgID,
		Provider:      entryDesc.Name,
		ConfigID:      &configID,
		// A deleted configuration settles only what was started on it.
		ConfigDeletedAt: cfg.DeletedAt,
		// The whole reason this route exists.
		ForeignEventIsOK: true,
	}
	if entryDesc.Capabilities.WebhookConfigRouteOnly {
		// A callback signed with a config-route-only provider's key (Flitt)
		// may only move a payment of THAT provider of this org.
		route.ExpectedProvider = entryDesc.Name
	}
	if entryDesc.Capabilities.WebhookConfigRouteOnly || event.Type != "" {
		// The module's own normalization is what the state machine runs on.
		// A body the module did not recognise as its event (no type) still
		// takes the legacy parser.
		route.Event = &event
	}
	h.processPaymentWebhook(w, r, body, route)
}

// webhookConfig loads the config named in the URL, whatever its state: an
// active one, one switched off, incomplete or deleted. Whether a delivery on
// it is accepted is decided by the config's own secret. false: no such config
// (or it could not be read).
func (h *Handler) webhookConfig(r *http.Request, configID uuid.UUID) (gen.PaymentProviderConfigRow, bool) {
	if h.orgQueries == nil {
		return gen.PaymentProviderConfigRow{}, false
	}
	cfg, err := h.orgQueries.GetPaymentProviderConfigByIDUnscoped(r.Context(), configID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			h.logger.Error("webhook: payment config lookup failed",
				slog.String("config_id", configID.String()),
				slog.String("error", err.Error()),
			)
		}
		return gen.PaymentProviderConfigRow{}, false
	}
	return cfg, true
}

// retiredConfigReason names why a config takes no new payments ("" for an
// active, fully configured one).
func retiredConfigReason(cfg gen.PaymentProviderConfigRow) string {
	switch {
	case cfg.DeletedAt != nil:
		return "deleted"
	case !cfg.IsActive:
		return "switched_off"
	case cfg.Status != providerConfigStatusConfigured:
		return "incomplete"
	}
	return ""
}

// refuseRetiredConfig answers a delivery that a retired config cannot verify
// exactly like an unknown config id, and leaves a trace of it: the provider
// may still be sending events of real payments to this address.
func (h *Handler) refuseRetiredConfig(w http.ResponseWriter, r *http.Request, cfg gen.PaymentProviderConfigRow, state, reason string) {
	h.logger.Warn("webhook: a delivery on a retired payment config could not be verified; rejecting",
		slog.String("config_id", cfg.ID.String()),
		slog.String("org_id", cfg.OrgID.String()),
		slog.String("provider", cfg.Provider),
		slog.String("config_state", state),
		slog.String("reason", reason),
	)
	h.recordSignatureFailure(observability.RouteKindConfig)
	h.recordWebhookEvent(observability.PaymentWebhookEventOther, webhookOutcomeRejected)
	writeWebhookConfigNotFound(w, r)
}

// writeWebhookConfigNotFound is the one answer for "no such config" and for a
// retired config that verifies nothing. Deliberately detail-free and
// identical: this endpoint is public, and a caller must not be able to
// enumerate our organizers' config ids.
func writeWebhookConfigNotFound(w http.ResponseWriter, r *http.Request) {
	httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
		"webhook.config_not_found", "webhook endpoint not found", r))
}

// verifyConfigWebhookSignature checks the request against ONE config — the
// one in the URL — through that provider's module (payments.WebhookParser),
// built from the config's own secrets: Stripe's Stripe-Signature t=,v1= HMAC
// with the replay tolerance, AllPay's X-AllPay-Signature, Flitt's in-body
// signature under the payment key with merchant_id compared first. On
// success it returns the module's normalization and the descriptor.
//
// It deliberately does not reuse verifyWebhookSignature: that helper falls
// back to the process-env secrets and resolves the org from the body, both of
// which would defeat the point of this route. Here the provider comes from
// the config row, so the expected scheme is known too.
func (h *Handler) verifyConfigWebhookSignature(r *http.Request, body []byte, cfg gen.PaymentProviderConfigRow) (payments.NormalizedEvent, payments.Descriptor, error) {
	opts := h.moduleOptions
	opts.Mode = cfg.Mode
	parser, d, ok := webhookParserFor(cfg.Provider, payments.SecretsFromJSON(cfg.Secrets), opts)
	if !ok {
		return payments.NormalizedEvent{}, payments.Descriptor{}, errNoWebhookModule
	}
	ev, err := parser.VerifyAndParse(r.Context(), payments.WebhookInput{Body: body, Header: r.Header})
	if err != nil {
		return payments.NormalizedEvent{}, payments.Descriptor{}, err
	}
	return ev, d, nil
}

// errNoWebhookModule is returned when the config's provider has no module
// that can verify a delivery: nothing it receives can be trusted.
var errNoWebhookModule = errors.New(
	"hcheckout: the config's provider has no webhook-verifying module")
