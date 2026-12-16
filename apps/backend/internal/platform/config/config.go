// Package config loads, validates, and exposes runtime configuration for all
// arena_new binaries (arena-api, arena-worker, arena-bot, arena-migrate). Each
// binary loads it with LoadFor and its own Role, and production validation
// then checks only the settings that binary reads (roles.go).
//
// Configuration is read from environment variables. Missing or malformed
// required values cause a fail-fast error so the process never starts in an
// inconsistent state.
//
// Validate aggregates every validation issue into a single joined error so the
// operator sees the full picture in one boot attempt instead of fixing one
// variable at a time.
//
// Production safety contract (PR-00):
//
//   - APP_ENV=production rejects every unsafe fallback (weak JWT secret, dev
//     auth, wildcard CORS, query logging, unsafe DB TLS, unsigned local media,
//     log-only email, implicit/noop outbox mode, text log format).
//   - Secrets are never written to logs. Use [Config.LogValue] or
//     [Config.LogAttrs] when logging configuration at startup.
//   - Every variable in .env.example has a corresponding typed field here.
package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/mail"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/secretbox"
)

// AppEnv enumerates supported deployment profiles.
type AppEnv string

const (
	EnvDevelopment AppEnv = "development"
	EnvStaging     AppEnv = "staging"
	EnvProduction  AppEnv = "production"
)

// OutboxMode enumerates how outbox_events are dispatched.
type OutboxMode string

const (
	// OutboxModeNoop logs events but does not deliver them. Dev/test only;
	// forbidden in production.
	OutboxModeNoop OutboxMode = "noop"
	// OutboxModeWebhook delivers events via HTTP POST to OUTBOX_WEBHOOK_URL.
	// Requires OUTBOX_WEBHOOK_URL and a strong OUTBOX_SIGNING_SECRET.
	OutboxModeWebhook OutboxMode = "webhook"
	// OutboxModeDisabled switches off the generic OUTBOX_WEBHOOK_URL leg only.
	// arena-worker drops that leg from its fan-out, so the Telegram, MACS and
	// selling-site webhooks keep delivering. Safe for production when nobody
	// subscribes to the generic webhook.
	OutboxModeDisabled OutboxMode = "disabled"
)

// EmailMode enumerates how transactional emails are delivered.
type EmailMode string

const (
	// EmailModeLog writes email content to the structured logger instead of
	// delivering it. Dev/test only; forbidden in production.
	EmailModeLog EmailMode = "log"
	// EmailModeSMTP delivers emails via SMTP. Required for production.
	EmailModeSMTP EmailMode = "smtp"
)

// minJWTSecretLen is the minimum byte length of JWT_SIGNING_SECRET accepted in
// production. 32 bytes (256 bits) provides adequate HS256 entropy.
const minJWTSecretLen = 32

// Config is the validated runtime configuration consumed by every binary.
//
// Field tags document the environment variable name, whether the field is
// required, and (where applicable) the default value applied when the
// variable is absent. Tags follow the convention:
//
//	env:"VAR_NAME"         — environment variable that populates this field
//	required:"true"        — Load() returns an error when the variable is absent/empty
//	default:"<value>"      — value used when the environment variable is unset
//
// These tags are also read by the .env.example generator and documentation
// tooling. Required fields with no default must be supplied in every
// deployment environment; see .env.example at the repository root for the
// authoritative list and per-variable comments.
type Config struct {
	// -------------------------------------------------------------------------
	// Application
	// -------------------------------------------------------------------------
	AppEnv     AppEnv `env:"APP_ENV"      required:"false" default:"development"`
	AppName    string `env:"APP_NAME"     required:"false" default:"arena-api"`
	AppVersion string `env:"APP_VERSION"  required:"false" default:"0.0.0-dev"`
	AppCommit  string `env:"APP_COMMIT"   required:"false" default:"local"`
	// Role is the binary that loaded the configuration (see roles.go). It is
	// set by LoadFor from code, never from the environment; empty means
	// RoleAll and validates the rules of every binary.
	Role Role `required:"false"`
	// appEnvUnset records that APP_ENV was absent, so the binary can warn
	// loudly that it runs as development (see Warnings).
	appEnvUnset bool `required:"false"`
	// AppPublicURL is the canonical public base URL of the application
	// (e.g. https://app.example.com). Used to construct absolute links in
	// emails and webhooks so they are never derived from r.Host or forwarded
	// headers. Required for production when EMAIL_MODE=smtp.
	AppPublicURL string `env:"APP_PUBLIC_URL" required:"false" default:""`
	// APIPublicURL is the canonical public origin of the HTTP API itself
	// (e.g. https://api.example.com). On a split deployment the SPA
	// (APP_PUBLIC_URL) and the API live on different hosts, and everything a
	// third-party site must be able to FETCH — Bil24 gateway base_url /
	// image_url, ticket PDF links, signed poster URLs — has to be built from
	// the API origin, not the SPA origin. Empty falls back to AppPublicURL so
	// single-host deployments keep working unchanged (feature #535, spec
	// 22_site_facing_gaps_w1s1_ru.md §2.1). Read through APIPublicBaseURL().
	APIPublicURL string `env:"API_PUBLIC_URL" required:"false" default:""`
	// WebSessionIdleHours is how long a web event center session lives
	// WITHOUT activity (owner decision 2026-10-14: 72 hours, like the Stripe
	// dashboard). Every refresh pushes the end forward, never past 30 days
	// from the sign-in. 0 gives the web the fixed 30-day token.
	WebSessionIdleHours int `env:"WEB_SESSION_IDLE_HOURS" required:"false" default:"72"`
	// EventCenterPublicURL is the origin of the organizers' web event center
	// (apps/event-center, e.g. https://events.arenasoldout.com). Password
	// reset and password setup links of an organizer (a member of an
	// organization without any platform role) land there instead of on
	// APP_PUBLIC_URL, the superadmin console. Empty keeps every link on
	// APP_PUBLIC_URL.
	EventCenterPublicURL string `env:"EVENT_CENTER_PUBLIC_URL" required:"false" default:""`

	// -------------------------------------------------------------------------
	// HTTP
	// -------------------------------------------------------------------------
	HTTPListenAddr    string `env:"HTTP_LISTEN_ADDR"         required:"true"  default:":8080"`
	WorkerMetricsAddr string `env:"WORKER_METRICS_ADDR"      required:"false" default:":9091"`
	BodyLimitBytes    int64  `env:"BODY_LIMIT_BYTES"         required:"false" default:"1048576"`
	// MediaUploadMaxBytes caps the body of POST /v1/media (multipart upload,
	// the bot's posters among them) instead of BODY_LIMIT_BYTES.
	MediaUploadMaxBytes int64         `env:"MEDIA_UPLOAD_MAX_BYTES"   required:"false" default:"33554432"`
	RequestTimeout      time.Duration `env:"REQUEST_TIMEOUT_SECONDS"  required:"false" default:"30s"`
	CORSAllowedOrigins  []string      `env:"CORS_ALLOWED_ORIGINS"     required:"false" default:"*"`
	ShutdownTimeout     time.Duration `env:"SHUTDOWN_TIMEOUT"         required:"false" default:"20s"`
	// HealthAddr is the address queried by healthcheck probes and the
	// arena-healthcheck binary. When empty it defaults to the process-specific
	// address (HTTPListenAddr for arena-api, WorkerMetricsAddr for arena-worker).
	HealthAddr string `env:"HEALTH_ADDR" required:"false" default:""`
	// TrustedProxyCount is the number of trusted reverse-proxy hops that sit
	// between this process and the public internet. When 0 (the default),
	// X-Forwarded-For is completely ignored and RemoteAddr is used as the
	// client IP for rate-limiting — this is the safe default for deployments
	// without a load balancer. When N > 0, the Nth-from-right entry in XFF
	// is treated as the real client IP: each trusted proxy appends the address
	// of its peer, so the rightmost N entries were written by trusted proxies
	// and the first of them is the client. Entries further left are
	// client-supplied and ignored.
	//
	// Example: behind one Traefik/nginx reverse proxy set TRUSTED_PROXY_COUNT=1.
	// WARNING: setting this value higher than your actual proxy depth allows
	// clients to spoof their IP by prepending entries to X-Forwarded-For.
	TrustedProxyCount int `env:"TRUSTED_PROXY_COUNT" required:"false" default:"0"`

	// -------------------------------------------------------------------------
	// Public widget API rate limits (feed/checkout endpoints, hfeed package)
	// -------------------------------------------------------------------------
	// A feed token belongs to a sales channel, NOT a single visitor — it is
	// shared by EVERY buyer of that site's widget. Throttling it at a
	// per-visitor-sized limit collapses under real concurrent traffic (seen
	// live: 200 visitors / 50 orders-per-minute produced 15884/16543 429s).
	// PublicFeedTokenRateLimit is therefore a site-wide ceiling and defaults
	// high; PublicCheckoutTokenRateLimit is the per-buyer limit (one
	// checkout's status polling / recover / ticket-pdf calls) and
	// PublicAPIIPRateLimit is the per-client-IP backstop, keyed by
	// TrustedClientIP(r, TrustedProxyCount) — never raw X-Forwarded-For. A
	// value of 0 disables that particular check.
	PublicFeedTokenRateLimit     int `env:"PUBLIC_FEED_TOKEN_RATE_LIMIT" required:"false" default:"20000"`
	PublicCheckoutTokenRateLimit int `env:"PUBLIC_CHECKOUT_TOKEN_RATE_LIMIT" required:"false" default:"120"`
	PublicAPIIPRateLimit         int `env:"PUBLIC_API_IP_RATE_LIMIT" required:"false" default:"600"`

	// Promo-code attempts that FAIL are limited on their own, in addition to
	// the limits above, so that the difference between an accepted and a
	// refused code cannot be used to try codes at the speed of the general
	// limits. Only a refused code (any promo.* refusal of checkout/quote or
	// checkout/start) is counted; a request without a code, and a code that
	// works, never is. Once either bucket is full, every request that names a
	// code is answered 429 promo.rate_limited until the minute is over.
	// PublicPromoFailTokenLimit is per feed token, i.e. site-wide like
	// PublicFeedTokenRateLimit (every buyer of one site shares it), so it is
	// generous; PublicPromoFailIPLimit is per client IP (TrustedClientIP) and
	// is what stops one visitor. A value of 0 disables that particular check.
	PublicPromoFailTokenLimit int `env:"PUBLIC_PROMO_FAIL_TOKEN_RATE_LIMIT" required:"false" default:"300"`
	PublicPromoFailIPLimit    int `env:"PUBLIC_PROMO_FAIL_IP_RATE_LIMIT" required:"false" default:"10"`

	// Page statistics beacon (HP-2a, POST /v1/public/pages/{slug}/{event_slug}/track).
	// The route has no feed token, so its second bucket is the page itself:
	// PublicPageTrackEventLimit is requests per minute for ONE event page
	// (every visitor of that page shares it, so it is generous), and
	// PublicPageTrackIPLimit is per client IP (TrustedClientIP). Both are
	// checked in addition to PublicAPIIPRateLimit. A request over a limit is
	// answered 429 track.rate_limited and is not counted. 0 disables a check.
	PublicPageTrackEventLimit int `env:"PUBLIC_PAGE_TRACK_EVENT_RATE_LIMIT" required:"false" default:"6000"`
	PublicPageTrackIPLimit    int `env:"PUBLIC_PAGE_TRACK_IP_RATE_LIMIT" required:"false" default:"120"`

	// -------------------------------------------------------------------------
	// Widget hosted payment (Stripe Checkout Session redirect flow)
	// -------------------------------------------------------------------------
	// PublicTicketsBaseURL is the canonical origin of the page that embeds the
	// ticket widget (e.g. https://tickets.example.com). It is BOTH the
	// fallback return URL after payment and — together with
	// CORSAllowedOrigins — the allow-list the buyer-supplied return_url's
	// origin is validated against. Empty means a checkout/start that does not
	// carry a valid return_url is refused with checkout.invalid_return_url.
	PublicTicketsBaseURL string `env:"PUBLIC_TICKETS_BASE_URL" required:"false" default:""`

	// StripeWalletDomains are the platform hosts registered as Payment method
	// domains in every organization's Stripe account, so Apple Pay and Google
	// Pay show on them (spec 65 section 5). STRIPE_WALLET_DOMAINS, comma
	// separated hosts. Empty falls back to the host of PUBLIC_TICKETS_BASE_URL
	// (see WalletPlatformDomains). Each subdomain is its own entry.
	StripeWalletDomains []string `env:"STRIPE_WALLET_DOMAINS" required:"false" default:""`

	// ShopPublicBaseURL is the platform's storefront origin for the
	// merchandise shop (e.g. https://shop.arenasoldout.com). A shop order's
	// e-mail links its status page as <this>/<organization slug>/checkout/<token>
	// when the organization has no shop_domain of its own. Empty: such an
	// order's e-mail carries no status link.
	ShopPublicBaseURL string `env:"SHOP_PUBLIC_BASE_URL" required:"false" default:""`

	// ShortLinkBaseURL is the host printed under a QR code of a sales link and
	// encoded in it (spec 43). The redirect itself is host-independent: any host
	// that reaches arena-api resolves a code.
	ShortLinkBaseURL string `env:"SHORT_LINK_BASE_URL" required:"false" default:"https://go.arenasoldout.com"`

	// ShortLinkFallbackURL is where GET /go/{code} sends an unknown or malformed
	// code. Empty falls back to PUBLIC_TICKETS_BASE_URL, then APP_PUBLIC_URL
	// (see ShortLinkFallback).
	ShortLinkFallbackURL string `env:"SHORT_LINK_FALLBACK_URL" required:"false" default:""`

	// WidgetPaymentWindowSeconds is how long a buyer has to pay on the
	// provider-hosted page, and is the hosted session's own expires_at.
	// Stripe refuses a Checkout Session expiry closer than 30 minutes, so the
	// default is 1860s (31 min) — do not lower it below 1800 for Stripe.
	//
	// WidgetPaymentGraceSeconds is added ON TOP for the hold / order /
	// checkout expiry, so the hosted session always dies BEFORE arena
	// releases the seats. Shipping the grace the other way round would let a
	// buyer pay for seats that had already been resold.
	WidgetPaymentWindowSeconds int `env:"WIDGET_PAYMENT_WINDOW_SECONDS" required:"false" default:"1860"`
	WidgetPaymentGraceSeconds  int `env:"WIDGET_PAYMENT_GRACE_SECONDS" required:"false" default:"120"`

	// StripeAPIBaseURL redirects every hosted Checkout Session call away from
	// api.stripe.com. It exists for ONE reason: an end-to-end test needs a
	// real arena-api process to take a real payment path without a real
	// Stripe account, and the adapter is built per request from each
	// organizer's own secret key, so there is no object to inject.
	//
	// TEST AND DEVELOPMENT ONLY. Validate() refuses a non-empty value under
	// APP_ENV=production: a deployment that silently posted live checkouts to
	// somebody else's endpoint would hand that endpoint the organizer's
	// Stripe key and every buyer who followed the returned URL.
	StripeAPIBaseURL string `env:"STRIPE_API_BASE_URL" required:"false" default:""`

	// StripeElementsEnabled is the deployment switch of the embedded Stripe
	// checkout (spec 65 §3.5). On (the default), a widget that announces
	// capabilities ["stripe_elements"] on a channel whose
	// settings.checkout.stripe_ui is not "hosted" and whose Stripe config
	// holds a publishable_key pays inside the widget. Off returns every NEW
	// payment of every channel to the hosted page without a deploy; existing
	// embedded sessions keep working.
	StripeElementsEnabled bool `env:"STRIPE_ELEMENTS_ENABLED" required:"false" default:"true"`

	// HoldOnClickEnabled switches on the public seat hold at the click (spec
	// 08_architecture/67, section 4): POST /v1/public/feeds/{feed_token}/holds
	// and the /v1/public/holds/{hold_token} routes. Off (the default) every
	// one of them answers 404 hold.disabled.
	HoldOnClickEnabled bool `env:"HOLD_ON_CLICK_ENABLED" required:"false" default:"false"`
	// HoldIPLimitEnabled switches on the per-address limits of the hold at
	// the click (spec 67 section 6.1): the open holds per address and the
	// address pause of a request without a device id. Off until the client
	// address behind Cloudflare and Traefik is verified.
	HoldIPLimitEnabled bool `env:"HOLD_IP_LIMIT_ENABLED" required:"false" default:"false"`
	// HoldVisitorKey keys the HMAC-SHA256 of the visitor's device id and
	// address and derives the hold tokens (spec 67 section 6.1). Required when
	// HOLD_ON_CLICK_ENABLED is on; at least 32 characters in production.
	HoldVisitorKey string `env:"HOLD_VISITOR_KEY" required:"false" default:""`

	// FlittAPIBaseURL is the same seam for Flitt (default
	// https://pay.flitt.com/api). TEST AND DEVELOPMENT ONLY: Validate()
	// refuses a non-empty value under APP_ENV=production, for the reason
	// STRIPE_API_BASE_URL is refused — the organizer's payment key signs every
	// request, and a redirected endpoint could replay a signed order.
	FlittAPIBaseURL string `env:"FLITT_API_BASE_URL" required:"false" default:""`

	// AllPayAPIBaseURL is the same seam for AllPay (default
	// https://allpay.to/app). TEST AND DEVELOPMENT ONLY: Validate() refuses a
	// non-empty value under APP_ENV=production, for the reason Flitt's is
	// refused — the organizer's API key signs every request, and a
	// redirected endpoint could replay a signed order.
	AllPayAPIBaseURL string `env:"ALLPAY_API_BASE_URL" required:"false" default:""`

	// PayPlusAPIBaseURL is the same seam for PayPlus. It replaces BOTH real
	// hosts (restapi.payplus.co.il for a live configuration,
	// restapidev.payplus.co.il for a test one) and must carry the /api/v1.0
	// root, e.g. http://localhost:12114/api/v1.0. TEST AND DEVELOPMENT ONLY:
	// Validate() refuses a non-empty value under APP_ENV=production — every
	// request carries the organizer's api-key and secret-key headers, and the
	// secret key also signs the callbacks arena trusts.
	PayPlusAPIBaseURL string `env:"PAYPLUS_API_BASE_URL" required:"false" default:""`

	// -------------------------------------------------------------------------
	// Database (PostgreSQL 17)
	// -------------------------------------------------------------------------
	DatabaseURL       string        `env:"DATABASE_URL"               required:"true"`
	DBPoolMinConns    int32         `env:"DB_POOL_MIN_CONNS"          required:"false" default:"2"`
	DBPoolMaxConns    int32         `env:"DB_POOL_MAX_CONNS"          required:"false" default:"20"`
	DBPoolMaxConnLife time.Duration `env:"DB_POOL_MAX_CONN_LIFETIME"  required:"false" default:"1h"`
	DBPoolMaxConnIdle time.Duration `env:"DB_POOL_MAX_CONN_IDLE_TIME" required:"false" default:"30m"`
	// ScannerListenDatabaseURL is a DIRECT connection for the LISTEN of the
	// scanner app's hint socket (spec 69 MA-16). LISTEN does not work through
	// a transaction-mode pooler; empty uses DATABASE_URL.
	ScannerListenDatabaseURL string `env:"SCANNER_LISTEN_DATABASE_URL" required:"false" default:""`
	// DBLogQueries enables per-statement SQL logging. Forbidden in production
	// because it leaks PII and degrades performance.
	DBLogQueries bool `env:"DB_LOG_QUERIES" required:"false" default:"false"`
	// AllowPrivateDBPlaintext is an explicit, limited exception for a PostgreSQL
	// service on the same private Docker network that does not have TLS enabled.
	AllowPrivateDBPlaintext bool `env:"ALLOW_PRIVATE_DB_PLAINTEXT" required:"false" default:"false"`
	// EgressAllowPrivateTargets lets outbound requests to user-supplied URLs
	// (webhook callbacks, poster downloads) reach loopback and private
	// addresses, over plain http too. TEST AND DEVELOPMENT ONLY: the local stand's receivers run on
	// the docker network. Validate() refuses it in production.
	EgressAllowPrivateTargets bool `env:"EGRESS_ALLOW_PRIVATE_TARGETS" required:"false" default:"false"`

	// -------------------------------------------------------------------------
	// Redis
	// -------------------------------------------------------------------------
	RedisURL string `env:"REDIS_URL" required:"false" default:""`

	// -------------------------------------------------------------------------
	// Auth — JWT signing
	// -------------------------------------------------------------------------
	// JWTSecretStub is the HMAC-SHA256 key used to issue and verify JWTs by
	// the development stub identity provider, and (for now) by the production
	// JWT verifier wired in PR-01. Production requires >= 32 bytes and must
	// not equal a known dev placeholder.
	//
	// Field name kept as JWTSecretStub for backwards compatibility with callers;
	// the canonical env var name is JWT_SIGNING_SECRET.
	JWTSecretStub string `env:"JWT_SIGNING_SECRET" required:"false" default:""`
	// EnableStubAuth activates the development-only stub identity provider.
	// Must be false in production.
	EnableStubAuth bool          `env:"ENABLE_DEV_AUTH" required:"false" default:"false"`
	JWTIssuer      string        `env:"JWT_ISSUER"      required:"false" default:"arena-dev"`
	JWTAudience    string        `env:"JWT_AUDIENCE"    required:"false" default:"arena-api"`
	JWTDefaultTTL  time.Duration `env:"JWT_DEFAULT_TTL" required:"false" default:"1h"`

	// -------------------------------------------------------------------------
	// Idempotency
	// -------------------------------------------------------------------------
	IdempotencyTTL          time.Duration `env:"IDEMPOTENCY_TTL"            required:"false" default:"24h"`
	IdempotencyKeyMaxLength int           `env:"IDEMPOTENCY_KEY_MAX_LENGTH" required:"false" default:"255"`

	// -------------------------------------------------------------------------
	// Internationalization
	// -------------------------------------------------------------------------
	DefaultLocale string   `env:"DEFAULT_LOCALE" required:"true"  default:"en"`
	ActiveLocales []string `env:"ACTIVE_LOCALES" required:"true"  default:"en"`

	// -------------------------------------------------------------------------
	// Observability
	// -------------------------------------------------------------------------
	LogLevel string `env:"LOG_LEVEL"                   required:"false" default:"info"`
	// LogFormat must be "json" in production for log aggregator compatibility.
	LogFormat         string  `env:"LOG_FORMAT"                  required:"false" default:"json"`
	OTLPEndpoint      string  `env:"OTEL_EXPORTER_OTLP_ENDPOINT" required:"false" default:""`
	OTELServiceName   string  `env:"OTEL_SERVICE_NAME"           required:"false" default:""`
	OTELTracesSampler float64 `env:"OTEL_TRACES_SAMPLER_ARG"     required:"false" default:"1.0"`
	OTELInsecure      bool    `env:"OTEL_EXPORTER_OTLP_INSECURE" required:"false" default:"true"`

	// -------------------------------------------------------------------------
	// Worker
	// -------------------------------------------------------------------------
	WorkerConcurrency      int           `env:"WORKER_CONCURRENCY"        required:"false" default:"4"`
	WorkerPollInterval     time.Duration `env:"WORKER_POLL_INTERVAL"      required:"false" default:"1s"`
	WorkerJobTimeout       time.Duration `env:"WORKER_JOB_TIMEOUT"        required:"false" default:"5m"`
	WorkerRetryBackoffBase time.Duration `env:"WORKER_RETRY_BACKOFF_BASE" required:"false" default:"10s"`
	WorkerRetryBackoffMax  time.Duration `env:"WORKER_RETRY_BACKOFF_MAX"  required:"false" default:"10m"`
	// BillingCollectSince is the date X of billing collection
	// (internal/platform/billing/collect, BILLING_COLLECT_SINCE, RFC 3339):
	// the billing.collect job reads sales whose business time is at or after
	// it and never earlier. Empty (the zero value) switches collection off, so
	// a deployment that has not named the date writes no billing facts.
	// Read only by arena-worker.
	BillingCollectSince time.Time `env:"BILLING_COLLECT_SINCE" required:"false" default:""`
	// BillingStripeSecretKey is the secret key of the PLATFORM's own Stripe
	// account (the Estonian issuer, owner decision B-14), which collects card
	// payments of organizer invoices and credit packs. Never an organizer's
	// key. Empty: card payment of platform invoices is off (503). arena-api.
	BillingStripeSecretKey string `env:"BILLING_STRIPE_SECRET_KEY" required:"false" default:""`
	// BillingStripeWebhookSecret signs the platform Stripe account's webhook
	// (POST /v1/billing/stripe/webhook). Empty: the route answers 503.
	BillingStripeWebhookSecret string `env:"BILLING_STRIPE_WEBHOOK_SECRET" required:"false" default:""`
	// BillingBankWebhookSecret is the HMAC-SHA256 key of incoming bank
	// payment notifications (POST /v1/billing/bank/webhook/{provider}).
	// Empty: the route answers 503 and bank payments are matched only from
	// operator imports.
	BillingBankWebhookSecret string `env:"BILLING_BANK_WEBHOOK_SECRET" required:"false" default:""`
	// BillingOrganizerEnabled opens the organizer's credit packs and platform
	// invoices (balance, packs, pack order, invoices, card payment, payer,
	// service-fee quote, ledger). Off by default: until the owner confirms the
	// pack prices, the issuer details and the card fee, those routes answer
	// 404 billing.organizer_disabled and the event center hides the screens.
	// The operator's /v1/admin/billing routes and both webhooks are not
	// affected. Read only by arena-api.
	BillingOrganizerEnabled bool `env:"BILLING_ORGANIZER_ENABLED" required:"false" default:"false"`

	// -------------------------------------------------------------------------
	// Outbox dispatcher
	// -------------------------------------------------------------------------
	// OutboxMode selects the dispatch strategy. Production must be "webhook" or
	// "disabled"; "noop" and the implicit empty value are dev/test only.
	OutboxMode          OutboxMode    `env:"OUTBOX_MODE"         required:"false" default:"noop"`
	OutboxWebhookURL    string        `env:"OUTBOX_WEBHOOK_URL"  required:"false" default:""`
	OutboxSigningSecret string        `env:"OUTBOX_SIGNING_SECRET" required:"false" default:""`
	OutboxPollInterval  time.Duration `env:"OUTBOX_POLL_INTERVAL" required:"false" default:"2s"`
	OutboxBatchSize     int           `env:"OUTBOX_BATCH_SIZE"   required:"false" default:"50"`

	// -------------------------------------------------------------------------
	// Email delivery
	// -------------------------------------------------------------------------
	// EmailMode selects the email delivery backend. Production must be "smtp".
	// "log" mode writes email content to the structured logger (dev/test only).
	EmailMode    EmailMode `env:"EMAIL_MODE"    required:"false" default:"log"`
	SMTPHost     string    `env:"SMTP_HOST"     required:"false" default:""`
	SMTPPort     string    `env:"SMTP_PORT"     required:"false" default:"587"`
	SMTPUsername string    `env:"SMTP_USERNAME" required:"false" default:""`
	SMTPPassword string    `env:"SMTP_PASSWORD" required:"false" default:""`
	SMTPFrom     string    `env:"SMTP_FROM"     required:"false" default:""`
	SMTPUseTLS   bool      `env:"SMTP_USE_TLS"  required:"false" default:"true"`
	// TicketEmailFrom is the optional dedicated bare address ticket and
	// invitation letters go out from. Empty keeps SMTP_FROM.
	TicketEmailFrom string `env:"TICKET_EMAIL_FROM" required:"false" default:""`
	// EmailFromName is the display name of a letter sent from a platform
	// address (SMTP_FROM or TICKET_EMAIL_FROM) that names no sender itself.
	EmailFromName string `env:"EMAIL_FROM_NAME" required:"false" default:"ArenaSoldOut"`
	// BrevoAPIKey is used only to query domain verification state; it is never
	// an organizer credential and must be stored as a platform secret.
	BrevoAPIKey     string `env:"BREVO_API_KEY" required:"false" default:""`
	BrevoAPIBaseURL string `env:"BREVO_API_BASE_URL" required:"false" default:"https://api.brevo.com"`
	// BrevoWebhookToken authenticates Brevo's transactional webhook
	// (POST /v1/webhooks/brevo/{token}, the delivery status of buyer
	// letters). Empty = the route is not mounted at all. In production it
	// must be a random value of at least 32 characters.
	BrevoWebhookToken string `env:"BREVO_WEBHOOK_TOKEN" required:"false" default:""`
	// BrevoWebhookTokenPrevious is accepted alongside BrevoWebhookToken
	// while a token is being rotated; leave it empty otherwise.
	BrevoWebhookTokenPrevious      string        `env:"BREVO_WEBHOOK_TOKEN_PREVIOUS" required:"false" default:""`
	SenderVerificationPollInterval time.Duration `env:"SENDER_VERIFICATION_POLL_INTERVAL" required:"false" default:"15m"`

	// -------------------------------------------------------------------------
	// Debug / fault-injection flags
	// -------------------------------------------------------------------------
	// DebugRoutesEnabled mounts the /v1/debug/* routes (e.g. /v1/debug/panic)
	// for integration tests and developer tooling. MUST NOT be true in
	// production — hard-refused by validateProduction.
	DebugRoutesEnabled bool `env:"DEBUG_ROUTES_ENABLED" required:"false" default:"false"`
	// FaultInjectOutboxAfterAudit forces a transaction rollback between the
	// audit_events and outbox_events writes in /v1/echo to test atomicity.
	// MUST NOT be true in production — hard-refused by validateProduction.
	FaultInjectOutboxAfterAudit bool `env:"FAULT_INJECT_OUTBOX_AFTER_AUDIT" required:"false" default:"false"`

	// -------------------------------------------------------------------------
	// Bil24 compatibility gateway (feature #157)
	// -------------------------------------------------------------------------
	// Bil24CompatEnabled mounts the /compat/bil24/* API gateway when true.
	Bil24CompatEnabled bool `env:"BIL24_COMPAT_ENABLED" required:"false" default:"false"`
	// Bil24RequireToken enables fid/token credential enforcement (bcrypt check
	// against gateway_token_hash in the sales_channel settings JSONB) for all
	// state-mutating Bil24 commands (RESERVATION, UN_RESERVE). Defaults to true
	// — NEVER set this to false unless you fully understand the security
	// implication (unauthenticated inventory mutation). Feature #381, PR2-25.
	Bil24RequireToken bool `env:"BIL24_REQUIRE_TOKEN" required:"false" default:"true"`
	// Bil24TokenCacheTTL is how long a successful gateway token verification
	// (the bcrypt check above) is cached in-process before the next request
	// pays the ~50-190ms bcrypt cost again. Perf fix: uncached, every
	// /compat/bil24/json command ran a fresh bcrypt compare regardless of how
	// recently the same credential had already verified successfully. Only
	// successful verifications are ever cached (see hbil24/token_cache.go);
	// a wrong guess always re-runs bcrypt.
	Bil24TokenCacheTTL time.Duration `env:"BIL24_TOKEN_CACHE_TTL" required:"false" default:"5m"`

	// -------------------------------------------------------------------------
	// Payment webhook authentication (feature #362, PR2-06)
	// -------------------------------------------------------------------------
	// StripeWebhookSecret is the Stripe webhook endpoint signing secret
	// (begins with "whsec_"). When set, POST /v1/payment-intents/webhook and
	// POST /v1/refunds/webhook verify the "Stripe-Signature" HMAC-SHA256 before
	// processing the request body. Required in production to prevent unsigned
	// forgery.
	StripeWebhookSecret string `env:"STRIPE_WEBHOOK_SECRET" required:"false" default:""`
	// AllPayWebhookSecret is DEPRECATED and verifies nothing. It was the
	// secret of an "X-AllPay-Signature" header that AllPay never sends. A real
	// AllPay webhook is signed in its body with the organizer's own API key
	// and is only accepted on POST /v1/payment-intents/webhook/{config_id}
	// (spec 08_architecture/39). The variable is still read so an old
	// deployment that sets it keeps starting.
	AllPayWebhookSecret string `env:"ALLPAY_WEBHOOK_SECRET" required:"false" default:""`

	// -------------------------------------------------------------------------
	// Media storage backend (feature #285 / G-1, Wave G)
	// -------------------------------------------------------------------------
	// MediaBackend selects which adapter the storage package constructs:
	//   "s3"    — any S3-compatible object store (AWS S3, Cloudflare R2, MinIO).
	//   "local" — filesystem under MediaLocalRoot (development & tests).
	// Empty value disables the media subsystem.
	MediaBackend   string `env:"MEDIA_BACKEND"    required:"false" default:""`
	MediaLocalRoot string `env:"MEDIA_LOCAL_ROOT" required:"false" default:""`
	// MediaSigningSecret is the HMAC key used to sign local-backend download
	// URLs. Required when MEDIA_BACKEND=local in production. In development the
	// JWT signing secret is used as a fallback if this is empty.
	MediaSigningSecret     string `env:"MEDIA_SIGNING_SECRET"       required:"false" default:""`
	MediaS3Endpoint        string `env:"MEDIA_S3_ENDPOINT"          required:"false" default:""`
	MediaS3Region          string `env:"MEDIA_S3_REGION"            required:"false" default:""`
	MediaS3Bucket          string `env:"MEDIA_S3_BUCKET"            required:"false" default:""`
	MediaS3AccessKeyID     string `env:"MEDIA_S3_ACCESS_KEY_ID"     required:"false" default:""`
	MediaS3SecretAccessKey string `env:"MEDIA_S3_SECRET_ACCESS_KEY" required:"false" default:""`
	MediaS3UsePathStyle    bool   `env:"MEDIA_S3_USE_PATH_STYLE"    required:"false" default:"true"`

	// MediaVariantWorkers caps how many resized copies of a picture
	// (GET /v1/media-files/{id}?w=) one process renders at the same time
	// (1..8, default 1). A render of a 20 MP photo peaks at ~230 MB, so the
	// default keeps arena-api inside its memory limit however many shop cards
	// ask for a new width at once.
	MediaVariantWorkers int `env:"MEDIA_VARIANT_WORKERS" required:"false" default:"1"`

	// -------------------------------------------------------------------------
	// Ops watchdog / Telegram alerting (internal/platform/opsalert,
	// internal/platform/opswatchdog) — sale notifications and early-warning
	// alerts for the first real ticket sales, with no ops staff on call.
	// -------------------------------------------------------------------------
	// OpsTelegramBotToken is the Telegram Bot API token used to send
	// alert/sale messages. When empty (together with OpsTelegramChatID),
	// opsalert.NewTelegramNotifier degrades to a logging no-op — this is a
	// safe default for dev/test/CI, never a startup error.
	OpsTelegramBotToken string `env:"OPS_TELEGRAM_BOT_TOKEN" required:"false" default:""`
	// OpsTelegramChatID is the destination chat (owner DM or group) the bot
	// posts to.
	OpsTelegramChatID string `env:"OPS_TELEGRAM_CHAT_ID" required:"false" default:""`
	// OpsAlertEnvLabel is prefixed onto every Telegram message (e.g. "prod",
	// "staging") so the owner can tell which deployment is talking when more
	// than one environment shares the same chat.
	OpsAlertEnvLabel string `env:"OPS_ALERT_ENV_LABEL" required:"false" default:"dev"`

	// SalesTelegramBotToken is the bot that posts sales and refunds to the
	// organizers' own Telegram groups (internal/platform/salesnotify,
	// sales_notification_subscriptions). A separate bot from the ops one, so
	// organizers never see operator alerts. Empty disables the deliveries.
	SalesTelegramBotToken string `env:"SALES_TELEGRAM_BOT_TOKEN" required:"false" default:""`

	// EventsTelegramBotToken is the token of the organizer-facing event-center
	// bot (cmd/arena-bot, 08_architecture/28_telegram_event_center_bot_ru.md).
	// Read by the bot process only; empty means the bot does not start.
	EventsTelegramBotToken string `env:"EVENTS_TELEGRAM_BOT_TOKEN" required:"false" default:""`
	// EventsTelegramBotUsername is that bot's public username (with or
	// without "@"). arena-worker builds the invitation deep link
	// https://t.me/<username>?start=inv_<code> from it.
	EventsTelegramBotUsername string `env:"EVENTS_TELEGRAM_BOT_USERNAME" required:"false" default:""`
	// BotServiceToken authenticates the bot process on the ONE route it calls
	// outside a linked user's identity: POST /v1/bot/invitations/accept.
	// Empty leaves that route answering 503, never open.
	BotServiceToken string `env:"BOT_SERVICE_TOKEN" required:"false" default:""`
	// AnalyticsSyncToken authenticates the n8n CRM sync on the two
	// /v1/service/analytics routes (spec 50 section 9): issuing contact codes
	// and reading changed profiles. Empty leaves them answering 503, never
	// open. In production it must be at least 32 characters and differ from
	// BOT_SERVICE_TOKEN (Validate). Read by arena-api only.
	AnalyticsSyncToken string `env:"ANALYTICS_SYNC_TOKEN" required:"false" default:""`
	// TelegramMiniappSecretKey verifies the signed launch data (initData) of
	// the Telegram Mini App on POST /v1/auth/telegram-miniapp. It is the
	// DERIVED key Telegram signs with, HMAC-SHA256("WebAppData", bot token),
	// as 64 hex characters, never the bot token itself: arena-api must not
	// be able to speak as the bot. Empty leaves the route answering 503. How
	// to derive it: deploy/DOKPLOY.md section 2.6.
	TelegramMiniappSecretKey string `env:"TELEGRAM_MINIAPP_SECRET_KEY" required:"false" default:""`
	// AnalyticsTGHashSecret is the key of analytics.TGHasher, the keyed hash
	// that stands for a Telegram id in product analytics (spec 50 section 3).
	// arena-bot and arena-worker MUST hold the same value; empty disables the
	// "tg" identifier (the bot writes no tg events, the rollup skips the
	// Telegram join) and each binary warns once at start. Deliberately not
	// JWT_SIGNING_SECRET: the worker never receives that one, and a key shared
	// with token signing should not also be an analytics hashing key.
	AnalyticsTGHashSecret string `env:"ANALYTICS_TG_HASH_SECRET" required:"false" default:""`
	// BotSelfOnboardingEnabled (read by arena-bot) lets a stranger who opens
	// the event-center bot apply for an organization instead of being told
	// to ask for an invitation. It needs ONBOARDING_ENABLED and
	// BOT_SERVICE_TOKEN on arena-api.
	BotSelfOnboardingEnabled bool `env:"BOT_SELF_ONBOARDING_ENABLED" required:"false" default:"false"`
	// BotOnboardingSiteButton (read by arena-bot) shows the "Open on the
	// website" button in the application dialog. Off until the site's
	// /start/confirm page exists.
	BotOnboardingSiteButton bool `env:"BOT_ONBOARDING_SITE_BUTTON" required:"false" default:"false"`
	// ShopDeliveryButtonsEnabled (read by arena-worker) sends the delivery
	// group's order card with the step buttons (spec 61 section 7b). Turn it
	// on only once arena-bot runs with SALES_TELEGRAM_BOT_TOKEN and
	// BOT_SERVICE_TOKEN, which are what receive the presses; off, the card is
	// the plain text message it was before the buttons existed.
	ShopDeliveryButtonsEnabled bool `env:"SHOP_DELIVERY_BUTTONS_ENABLED" required:"false" default:"false"`
	// BotMiniappEditorEnabled (read by arena-bot) shows the Telegram web_app
	// button "Edit in the editor" next to the description preview and on the
	// email-note screen (spec 44, RT-12a). Off until the editor page of RT-12b
	// is live: today /tg/edit is a placeholder. It needs EVENT_CENTER_PUBLIC_URL
	// (https) on arena-api and the /tg/ nginx location of apps/event-center.
	BotMiniappEditorEnabled bool `env:"BOT_MINIAPP_EDITOR_ENABLED" required:"false" default:"false"`
	// BotMiniappInvitesEnabled (read by arena-bot) makes the "Invitations"
	// entry of a SEATED date a Telegram web_app button that opens the Mini App
	// page /tg/invitations (spec 46, INV-05), with the same sign-in code as the
	// editor. Off (default): the entry is a short text with a link to the same
	// screen of the web event center. Needs EVENT_CENTER_PUBLIC_URL (https) on
	// arena-api and on the bot, and the /tg/invitations page of apps/event-center.
	BotMiniappInvitesEnabled bool `env:"BOT_MINIAPP_INVITES_ENABLED" required:"false" default:"false"`
	// BotSchemeButton (read by arena-bot) is the "Seat map" button on the card of
	// a seated date: "off" (default) shows none, "url" an ordinary link button,
	// "web_app" the Telegram Mini App button. It needs EVENT_CENTER_PUBLIC_URL on
	// the bot. Keep it "off" until the /tg screen of the event center is live,
	// then "url", and "web_app" once POST /v1/auth/telegram-miniapp is live.
	BotSchemeButton string `env:"BOT_SCHEME_BUTTON" required:"false" default:"off"`
	// OnboardingEnabled mounts the public organizer-application routes
	// (/v1/onboarding/*, 08_architecture/34_onboarding_applications_ru.md).
	// Off by default: the website's form is the only intended client.
	OnboardingEnabled bool `env:"ONBOARDING_ENABLED" required:"false" default:"false"`
	// OnboardingSiteURL is the origin of the website that hosts the form; the
	// e-mailed confirm/continue links point at <origin>/start/confirm.
	OnboardingSiteURL string `env:"ONBOARDING_SITE_URL" required:"false" default:"https://arenasoldout.com"`
	// OnboardingTermsURL / OnboardingPrivacyURL are the exact pages the consent
	// screen links to. Empty means <OnboardingSiteURL>/legal/terms and
	// /legal/privacy; set them while the new site is still on a sub-domain.
	OnboardingTermsURL   string `env:"ONBOARDING_TERMS_URL" required:"false" default:""`
	OnboardingPrivacyURL string `env:"ONBOARDING_PRIVACY_URL" required:"false" default:""`
	// PlatformTermsURL is the platform's terms page a buyer accepts at
	// checkout when the sales channel asks for consent (P2). Empty means
	// <OnboardingSiteURL>/legal/terms.
	PlatformTermsURL string `env:"PLATFORM_TERMS_URL" required:"false" default:""`
	// OnboardingTurnstileSecret is the Cloudflare Turnstile secret key that
	// verifies the first step and the "send me the link" request. Empty is
	// accepted outside production only; in production the routes answer 503.
	OnboardingTurnstileSecret string `env:"ONBOARDING_TURNSTILE_SECRET" required:"false" default:""`
	// ContactFormTurnstileSecret / ContactFormTurnstileSiteKey protect the
	// "Write to the organizer" form of the hosted sales page. The secret falls
	// back to ONBOARDING_TURNSTILE_SECRET when empty (one Turnstile widget may
	// list both hostnames); the site key is public and handed to the page in
	// the hosted-page response. In production a page offers the form only when
	// both are set, and the send route answers 503 without a secret.
	ContactFormTurnstileSecret  string `env:"CONTACT_FORM_TURNSTILE_SECRET" required:"false" default:""`
	ContactFormTurnstileSiteKey string `env:"CONTACT_FORM_TURNSTILE_SITE_KEY" required:"false" default:""`
	// ShopTurnstileSecret / ShopTurnstileSiteKey protect the merchandise
	// shop's checkout (audit SA-05): with a secret set, POST
	// /v1/public/shop/{org_slug}/checkout needs a valid captcha_token (422
	// shop.captcha_required / shop.captcha_failed) and the catalog settings
	// publish the site key as captcha_site_key. Empty secret = no captcha, as
	// before. The Turnstile widget must list every storefront host.
	ShopTurnstileSecret  string `env:"SHOP_TURNSTILE_SECRET" required:"false" default:""`
	ShopTurnstileSiteKey string `env:"SHOP_TURNSTILE_SITE_KEY" required:"false" default:""`
	// ShopCardTokenEncKey seals the saved cards of shop subscriptions (spec
	// 73 §3.3): a secretbox key spec ("v2:<base64 32 bytes>,v1:<base64 32
	// bytes>", first = current); the sealing key and the fingerprint key are
	// both derived from it. Empty switches the token mode off: no card is
	// saved and every subscription is paid by link. Same value on api and
	// worker.
	ShopCardTokenEncKey string `env:"SHOP_CARD_TOKEN_ENC_KEY" required:"false" default:""`
	// ShopSubscriptionLinkKey signs the "my subscription" links of the
	// letters (spec 73 §8.2), at least 32 characters. Same value on api and
	// worker.
	ShopSubscriptionLinkKey string `env:"SHOP_SUBSCRIPTION_LINK_KEY" required:"false" default:""`
	// BotArenaAPIURL is where the bot process reaches arena-api
	// (http://api:8080 inside compose).
	BotArenaAPIURL string `env:"BOT_ARENA_API_URL" required:"false" default:"http://localhost:8080"`
	// BotMetricsAddr is the bot's sidecar /healthz + /metrics listener.
	BotMetricsAddr string `env:"BOT_METRICS_ADDR" required:"false" default:":9092"`
	// PosterLLMAPIKey is the Anthropic API key arena-api reads posters with
	// (internal/platform/posterread, POST .../media/{id}/poster-facts): the
	// event wizards (Telegram bot, web) then offer the name, the date, the
	// venue and the prices printed on a poster as one-tap answers. Only
	// arena-api holds it since 2026-10-14 (the bot calls the API). Empty
	// switches the reading off: the route answers 503
	// media.poster_reader_not_configured and the wizards ask as before. Only
	// the poster image ever travels to the model.
	PosterLLMAPIKey string `env:"POSTER_LLM_API_KEY" required:"false" default:""`
	// PosterLLMModel is the vision model used for that reading.
	PosterLLMModel string `env:"POSTER_LLM_MODEL" required:"false" default:"claude-sonnet-5"`
	// PosterLLMBaseURL is the Messages API origin (a stub in tests).
	PosterLLMBaseURL string `env:"POSTER_LLM_BASE_URL" required:"false" default:"https://api.anthropic.com"`
	// PosterLLMProvider picks the vision provider that reads a poster:
	// "anthropic" (default, key POSTER_LLM_API_KEY) or "gemini" (key
	// GEMINI_API_KEY). PosterLLMFallbackProvider, when set to the other one,
	// is tried once when the first fails or times out and enough time is left.
	PosterLLMProvider         string `env:"POSTER_LLM_PROVIDER" required:"false" default:"anthropic"`
	PosterLLMFallbackProvider string `env:"POSTER_LLM_FALLBACK_PROVIDER" required:"false" default:""`
	// GeminiAPIKey is the Google AI Studio / Gemini API key (secret). Empty
	// leaves the Gemini reader unconfigured.
	GeminiAPIKey string `env:"GEMINI_API_KEY" required:"false" default:""`
	// PosterGeminiModel is the Gemini model that reads posters.
	PosterGeminiModel string `env:"POSTER_GEMINI_MODEL" required:"false" default:"gemini-3.8-flash"`
	// PosterGeminiBaseURL is the Generative Language API origin: a test seam
	// (a stub server), refused in production unless it is the default.
	PosterGeminiBaseURL string `env:"POSTER_GEMINI_BASE_URL" required:"false" default:"https://generativelanguage.googleapis.com"`
	// PosterReadsPerOrgPerDay caps the model calls of ONE organization in a
	// sliding 24 hours (each call costs money). 0 switches the cap off. The
	// counter lives in the memory of one arena-api process, so with several
	// replicas the ceiling is this value times the replica count.
	PosterReadsPerOrgPerDay int `env:"POSTER_READS_PER_ORG_PER_DAY" required:"false" default:"50"`
	// EventPageReadsPerOrgPerDay caps the MODEL readings of an organizer's
	// event page (POST .../event-page-facts, spec 59): a model is asked only
	// when the page's JSON-LD and Open Graph leave the dates or the prices
	// missing, and only those calls count. 0 switches the cap off. The model
	// and its key are the text-formatting ones (TEXT_FORMAT_LLM_MODEL,
	// POSTER_LLM_API_KEY).
	EventPageReadsPerOrgPerDay int `env:"EVENT_PAGE_READS_PER_ORG_PER_DAY" required:"false" default:"30"`
	// TextFormatLLMModel is the model that adds markup to an organizer's text
	// (internal/platform/textformat, POST .../texts/format, spec 44 RT-04). It
	// uses the same key and base URL as the poster reading (POSTER_LLM_API_KEY,
	// POSTER_LLM_BASE_URL); without the key the route answers 200 with the
	// plain conversion of the text and ai_applied=false.
	TextFormatLLMModel string `env:"TEXT_FORMAT_LLM_MODEL" required:"false" default:"claude-haiku-5-5"`
	// TextFormatsPerUserPerDay and TextFormatsPerOrgPerDay cap the model calls
	// of that route per person and per organization in a sliding 24 hours (each
	// call costs money). 0 switches that cap off. Like the poster cap the
	// counters live in the memory of one arena-api process.
	TextFormatsPerUserPerDay int `env:"TEXT_FORMATS_PER_USER_PER_DAY" required:"false" default:"100"`
	TextFormatsPerOrgPerDay  int `env:"TEXT_FORMATS_PER_ORG_PER_DAY" required:"false" default:"500"`
	// TranslateLLMAPIKey is the Anthropic key of the machine translation of an
	// event's texts (internal/platform/contenttranslate, spec 63 section 16.4,
	// secret). arena-api reads it to answer 503 translation.not_configured and
	// arena-worker translates with it. Empty switches machine translation off.
	TranslateLLMAPIKey string `env:"TRANSLATE_LLM_API_KEY" required:"false" default:""`
	// TranslateLLMModel is the model that translates.
	TranslateLLMModel string `env:"TRANSLATE_LLM_MODEL" required:"false" default:"claude-sonnet-5-5"`
	// TranslateLLMBaseURL is the Messages API origin (a stub in tests).
	TranslateLLMBaseURL string `env:"TRANSLATE_LLM_BASE_URL" required:"false" default:"https://api.anthropic.com"`
	// OpsWatchdogHeartbeatHourUTC is the UTC hour (0-23) at which the
	// ops.watchdog job sends its once-daily "still alive" digest.
	OpsWatchdogHeartbeatHourUTC int `env:"OPS_WATCHDOG_HEARTBEAT_HOUR_UTC" required:"false" default:"7"`
	// VenueGenURL is the origin of the venue SVG generator
	// (apps/venue-svg-generator, HALL_MODEL.md section 7), e.g.
	// http://venue-gen:8090 on the internal network. Only arena-worker reads it:
	// the job venue_plan.generate sends an intake's files there (spec 64 wave
	// 2). Empty, or VENUE_GEN_TOKEN empty, switches the generator off: every
	// intake without a clean source SVG goes to an administrator with the
	// reason no_generator.
	VenueGenURL string `env:"VENUE_GEN_URL" required:"false" default:""`
	// VenueGenToken is the generator's bearer token (secret, arena-worker only).
	VenueGenToken string `env:"VENUE_GEN_TOKEN" required:"false" default:""`

	// -------------------------------------------------------------------------
	// Meta (Facebook) business login and ads (spec 08_architecture/66, api and
	// worker). MetaEnabled reports whether the connection is switched on.
	// -------------------------------------------------------------------------
	// MetaAppID is the Meta app id. Empty switches the Meta connection off.
	MetaAppID string `env:"META_APP_ID" required:"false" default:""`
	// MetaAppSecret is the Meta app secret (secret, api and worker only).
	MetaAppSecret string `env:"META_APP_SECRET" required:"false" default:""`
	// MetaLoginConfigID is the configuration id of "Facebook Login for
	// Business".
	MetaLoginConfigID string `env:"META_LOGIN_CONFIG_ID" required:"false" default:""`
	// MetaGraphVersion is the Graph API version, such as v25.0.
	MetaGraphVersion string `env:"META_GRAPH_VERSION" required:"false" default:"v25.0"`
	// MetaOAuthRedirectURL is the OAuth redirect address registered in the
	// Meta app (https in production).
	MetaOAuthRedirectURL string `env:"META_OAUTH_REDIRECT_URL" required:"false" default:""`
	// MetaGraphBaseURL redirects Graph calls to a stub. Test seam: refused in
	// production, like STRIPE_API_BASE_URL.
	MetaGraphBaseURL string `env:"META_GRAPH_BASE_URL" required:"false" default:""`
	// MetaTokenEncKey is the secretbox key spec that seals Meta tokens at rest
	// ("v2:<base64 32 bytes>,v1:<base64 32 bytes>", first = current). Empty
	// switches the Meta connection off.
	MetaTokenEncKey string `env:"META_TOKEN_ENC_KEY" required:"false" default:""`
	// MetaAssetEdges optionally overrides the list of Graph asset edges read
	// after a connection. Empty = the built-in list.
	MetaAssetEdges string `env:"META_ASSET_EDGES" required:"false" default:""`
	// MetaDataDeletionStatusURL is the page the Meta data-deletion callback
	// names in its answer; the confirmation code is added as ?code=.
	MetaDataDeletionStatusURL string `env:"META_DATA_DELETION_STATUS_URL" required:"false" default:"https://arenasoldout.com/legal/data-deletion"`
	// MetaWebhookVerifyToken is the verify token entered in the Meta app's
	// Webhooks panel (secret, api only). Empty: GET verification of
	// /v1/integrations/meta/webhook is refused; POST is still checked by the
	// X-Hub-Signature-256 of META_APP_SECRET.
	MetaWebhookVerifyToken string `env:"META_WEBHOOK_VERIFY_TOKEN" required:"false" default:""`

	// -------------------------------------------------------------------------
	// Metrics endpoint authentication
	// -------------------------------------------------------------------------
	// MetricsBearerToken, when set, requires "Authorization: Bearer <token>"
	// on GET /metrics (arena-api and the arena-worker metrics sidecar) and
	// rejects any other request with 401. Empty preserves the previous
	// unauthenticated behaviour, which stays the default for local compose /
	// same-network Prometheus scraping.
	MetricsBearerToken string `env:"METRICS_BEARER_TOKEN" required:"false" default:""`

	// ScannerIOSTeamID is the Apple developer team id of the ticket-scanner
	// app (spec 69 A.1). With it GET /.well-known/apple-app-site-association
	// answers; empty means that route is a 404. Ten letters or digits.
	ScannerIOSTeamID string `env:"SCANNER_IOS_TEAM_ID" required:"false" default:""`
	// ScannerAndroidCertSHA256 holds the SHA-256 fingerprints (AA:BB:...) of
	// the scanner app's signing certificates, for GET
	// /.well-known/assetlinks.json. Empty means that route is a 404.
	ScannerAndroidCertSHA256 []string `env:"SCANNER_ANDROID_CERT_SHA256" required:"false" default:""`
}

var (
	scannerIOSTeamIDRe = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	scannerCertSHARe   = regexp.MustCompile(`^[0-9A-F]{2}(:[0-9A-F]{2}){31}$`)
)

// parseScannerCertList splits the comma-separated SCANNER_ANDROID_CERT_SHA256
// value, upper-cases each fingerprint and drops blanks.
func parseScannerCertList(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.ToUpper(strings.TrimSpace(p)); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// DBDSN is an alias for DatabaseURL that matches the terminology used in the
// architecture specification (see app_spec.txt and feature #83).
func (c *Config) DBDSN() string { return c.DatabaseURL }

// IsProduction reports whether the runtime is the production profile.
func (c *Config) IsProduction() bool { return c.AppEnv == EnvProduction }

// IsDevelopment reports whether the runtime is the development profile.
func (c *Config) IsDevelopment() bool { return c.AppEnv == EnvDevelopment }

// EffectiveHealthAddr returns the address that healthcheck probes should
// target. When HEALTH_ADDR is explicitly configured it takes precedence; for
// arena-api the HTTP listen address is the natural fallback; for arena-worker
// the worker metrics address is used.
func (c *Config) EffectiveHealthAddr(role string) string {
	if c.HealthAddr != "" {
		return c.HealthAddr
	}
	switch role {
	case "worker":
		return c.WorkerMetricsAddr
	default:
		return c.HTTPListenAddr
	}
}

// MediaSigningKey returns the HMAC key to use for signing media download URLs.
// In staging and production it is MEDIA_SIGNING_SECRET only (validation
// demands it for any MEDIA_BACKEND): the api verifies what the worker signs,
// and the worker no longer receives JWT_SIGNING_SECRET, so a JWT fallback
// would make the two keys differ. Only in development is the JWT signing
// secret used as a fallback, so developers do not need a second secret.
func (c *Config) MediaSigningKey() []byte {
	if c.MediaSigningSecret != "" || c.AppEnv == EnvStaging || c.AppEnv == EnvProduction {
		return []byte(c.MediaSigningSecret)
	}
	return []byte(c.JWTSecretStub)
}

// LogValue implements slog.LogValuer. Returns a Group of configuration
// attributes with all secret values replaced by "[REDACTED]". Use this when
// logging cfg at startup:
//
//	logger.Info("configuration loaded", "config", cfg)
func (c *Config) LogValue() slog.Value {
	return slog.GroupValue(c.LogAttrs()...)
}

// LogAttrs returns the full slice of structured log attributes for this
// configuration. Sensitive fields (JWT secret, SMTP password, signing secrets,
// S3 credentials) are replaced with the literal string "[REDACTED]".
func (c *Config) LogAttrs() []slog.Attr {
	redact := func(s string) string {
		if s == "" {
			return ""
		}
		return "[REDACTED]"
	}
	return []slog.Attr{
		slog.String("app_env", string(c.AppEnv)),
		slog.String("app_name", c.AppName),
		slog.String("app_version", c.AppVersion),
		slog.String("app_commit", c.AppCommit),
		slog.String("app_public_url", c.AppPublicURL),
		slog.String("api_public_url", c.APIPublicURL),
		slog.String("event_center_public_url", c.EventCenterPublicURL),
		slog.String("http_listen_addr", c.HTTPListenAddr),
		slog.String("worker_metrics_addr", c.WorkerMetricsAddr),
		slog.String("database_url", redactDSN(c.DatabaseURL)),
		slog.String("redis_url", redactURL(c.RedisURL)),
		slog.String("log_level", c.LogLevel),
		slog.String("log_format", c.LogFormat),
		slog.String("jwt_signing_secret", redact(c.JWTSecretStub)),
		slog.Bool("enable_dev_auth", c.EnableStubAuth),
		slog.String("jwt_issuer", c.JWTIssuer),
		slog.String("jwt_audience", c.JWTAudience),
		slog.Duration("jwt_default_ttl", c.JWTDefaultTTL),
		slog.String("outbox_mode", string(c.OutboxMode)),
		slog.String("outbox_webhook_url", c.OutboxWebhookURL),
		slog.String("outbox_signing_secret", redact(c.OutboxSigningSecret)),
		slog.String("email_mode", string(c.EmailMode)),
		slog.String("smtp_host", c.SMTPHost),
		slog.String("smtp_port", c.SMTPPort),
		slog.String("smtp_from", c.SMTPFrom),
		slog.String("smtp_password", redact(c.SMTPPassword)),
		slog.String("stripe_webhook_secret", redact(c.StripeWebhookSecret)),
		slog.String("allpay_webhook_secret", redact(c.AllPayWebhookSecret)),
		slog.String("media_backend", c.MediaBackend),
		slog.String("media_signing_secret", redact(c.MediaSigningSecret)),
		slog.String("media_s3_access_key_id", redact(c.MediaS3AccessKeyID)),
		slog.String("media_s3_secret_access_key", redact(c.MediaS3SecretAccessKey)),
		slog.Bool("ops_telegram_configured", c.OpsTelegramBotToken != "" && c.OpsTelegramChatID != ""),
		slog.String("ops_alert_env_label", c.OpsAlertEnvLabel),
		slog.Bool("sales_telegram_configured", c.SalesTelegramBotToken != ""),
		slog.Bool("events_bot_configured", c.EventsTelegramBotToken != "" && c.EventsTelegramBotUsername != ""),
		slog.Int("ops_watchdog_heartbeat_hour_utc", c.OpsWatchdogHeartbeatHourUTC),
		slog.Bool("metrics_bearer_token_configured", c.MetricsBearerToken != ""),
	}
}

// ShortLinkFallback returns where GET /go/{code} sends a code that is unknown or
// malformed, with any trailing slash removed: SHORT_LINK_FALLBACK_URL when set,
// otherwise PUBLIC_TICKETS_BASE_URL, otherwise APP_PUBLIC_URL, otherwise "".
func (c *Config) ShortLinkFallback() string {
	for _, v := range []string{c.ShortLinkFallbackURL, c.PublicTicketsBaseURL, c.AppPublicURL} {
		if v = strings.TrimRight(strings.TrimSpace(v), "/"); v != "" {
			return v
		}
	}
	return ""
}

// parseHostList splits a comma-separated list of hosts: lower-cased, trimmed,
// a scheme or path tolerated and dropped, duplicates removed, order kept.
func parseHostList(raw string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		h := hostOf(part)
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	return out
}

// hostOf returns the lower-case host (no port) of a URL or a bare host, or "".
func hostOf(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// WalletPlatformDomains returns the platform hosts to register for wallets in
// each organization's Stripe account: STRIPE_WALLET_DOMAINS when set,
// otherwise the host of PUBLIC_TICKETS_BASE_URL, otherwise none.
func (c *Config) WalletPlatformDomains() []string {
	if len(c.StripeWalletDomains) > 0 {
		return append([]string(nil), c.StripeWalletDomains...)
	}
	if h := hostOf(c.PublicTicketsBaseURL); h != "" {
		return []string{h}
	}
	return nil
}

// APIPublicBaseURL returns the canonical public origin of the HTTP API with
// any trailing slash removed: API_PUBLIC_URL when set, otherwise the
// APP_PUBLIC_URL fallback for single-host deployments, otherwise "".
//
// Every link a third party has to FETCH from this deployment — the Bil24
// gateway base_url/image_url, ticket PDF links, signed poster URLs — is built
// on this value, never on request headers (feature #535, spec 22 §2.1).
func (c *Config) APIPublicBaseURL() string {
	if v := strings.TrimRight(strings.TrimSpace(c.APIPublicURL), "/"); v != "" {
		return v
	}
	return strings.TrimRight(strings.TrimSpace(c.AppPublicURL), "/")
}

// Load reads configuration from environment variables, parses typed values,
// runs Validate against the rules of EVERY binary (RoleAll), and returns
// either a populated *Config or an aggregated validation error. Deployed
// binaries call LoadFor with their own role instead.
func Load() (*Config, error) { return LoadFor(RoleAll) }

// LoadFor is Load for one binary: production validation checks only what
// that role reads (see roles.go), so each container can be given only its own
// secrets.
func LoadFor(role Role) (*Config, error) {
	if !role.valid() {
		return nil, fmt.Errorf("config: unknown role %q", role)
	}
	cfg := &Config{
		Role:         role,
		AppEnv:       AppEnv(getenv("APP_ENV", "development")),
		appEnvUnset:  strings.TrimSpace(os.Getenv("APP_ENV")) == "",
		AppName:      getenv("APP_NAME", role.Binary()),
		AppVersion:   getenv("APP_VERSION", "0.0.0-dev"),
		AppCommit:    getenv("APP_COMMIT", "local"),
		AppPublicURL: getenv("APP_PUBLIC_URL", ""),
		APIPublicURL: getenv("API_PUBLIC_URL", ""),

		EventCenterPublicURL: strings.TrimRight(strings.TrimSpace(getenv("EVENT_CENTER_PUBLIC_URL", "")), "/"),

		HTTPListenAddr:     getenv("HTTP_LISTEN_ADDR", ":8080"),
		WorkerMetricsAddr:  getenv("WORKER_METRICS_ADDR", ":9091"),
		CORSAllowedOrigins: splitCSV(getenv("CORS_ALLOWED_ORIGINS", "*")),
		HealthAddr:         getenv("HEALTH_ADDR", ""),

		DatabaseURL:              getenv("DATABASE_URL", ""),
		ScannerListenDatabaseURL: getenv("SCANNER_LISTEN_DATABASE_URL", ""),
		RedisURL:                 getenv("REDIS_URL", ""),

		JWTSecretStub: getenv("JWT_SIGNING_SECRET", ""),
		JWTIssuer:     getenv("JWT_ISSUER", "arena-dev"),
		JWTAudience:   getenv("JWT_AUDIENCE", "arena-api"),

		DefaultLocale: getenv("DEFAULT_LOCALE", "en"),
		ActiveLocales: splitCSV(getenv("ACTIVE_LOCALES", "en")),

		LogLevel:        getenv("LOG_LEVEL", "info"),
		LogFormat:       getenv("LOG_FORMAT", "json"),
		OTLPEndpoint:    getenv("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		OTELServiceName: getenv("OTEL_SERVICE_NAME", ""),

		OutboxWebhookURL:    getenv("OUTBOX_WEBHOOK_URL", ""),
		OutboxSigningSecret: getenv("OUTBOX_SIGNING_SECRET", ""),
		OutboxMode:          OutboxMode(getenv("OUTBOX_MODE", "")),

		EmailMode:    EmailMode(getenv("EMAIL_MODE", "")),
		SMTPHost:     getenv("SMTP_HOST", ""),
		SMTPPort:     getenv("SMTP_PORT", "587"),
		SMTPUsername: getenv("SMTP_USERNAME", ""),
		SMTPPassword: getenv("SMTP_PASSWORD", ""),
		SMTPFrom:     getenv("SMTP_FROM", ""),

		TicketEmailFrom: strings.TrimSpace(getenv("TICKET_EMAIL_FROM", "")),
		EmailFromName:   strings.TrimSpace(getenv("EMAIL_FROM_NAME", "ArenaSoldOut")),
		BrevoAPIKey:     getenv("BREVO_API_KEY", ""),
		BrevoAPIBaseURL: getenv("BREVO_API_BASE_URL", DefaultBrevoAPIBaseURL),

		BrevoWebhookToken:         strings.TrimSpace(getenv("BREVO_WEBHOOK_TOKEN", "")),
		BrevoWebhookTokenPrevious: strings.TrimSpace(getenv("BREVO_WEBHOOK_TOKEN_PREVIOUS", "")),

		StripeWebhookSecret: getenv("STRIPE_WEBHOOK_SECRET", ""),
		AllPayWebhookSecret: getenv("ALLPAY_WEBHOOK_SECRET", ""),

		MediaBackend:           getenv("MEDIA_BACKEND", ""),
		MediaLocalRoot:         getenv("MEDIA_LOCAL_ROOT", ""),
		MediaSigningSecret:     getenv("MEDIA_SIGNING_SECRET", ""),
		MediaS3Endpoint:        getenv("MEDIA_S3_ENDPOINT", ""),
		MediaS3Region:          getenv("MEDIA_S3_REGION", ""),
		MediaS3Bucket:          getenv("MEDIA_S3_BUCKET", ""),
		MediaS3AccessKeyID:     getenv("MEDIA_S3_ACCESS_KEY_ID", ""),
		MediaS3SecretAccessKey: getenv("MEDIA_S3_SECRET_ACCESS_KEY", ""),

		OpsTelegramBotToken: getenv("OPS_TELEGRAM_BOT_TOKEN", ""),
		OpsTelegramChatID:   getenv("OPS_TELEGRAM_CHAT_ID", ""),
		OpsAlertEnvLabel:    getenv("OPS_ALERT_ENV_LABEL", "dev"),

		SalesTelegramBotToken: getenv("SALES_TELEGRAM_BOT_TOKEN", ""),

		EventsTelegramBotToken:      getenv("EVENTS_TELEGRAM_BOT_TOKEN", ""),
		EventsTelegramBotUsername:   getenv("EVENTS_TELEGRAM_BOT_USERNAME", ""),
		BotServiceToken:             getenv("BOT_SERVICE_TOKEN", ""),
		AnalyticsSyncToken:          strings.TrimSpace(getenv("ANALYTICS_SYNC_TOKEN", "")),
		AnalyticsTGHashSecret:       getenv("ANALYTICS_TG_HASH_SECRET", ""),
		TelegramMiniappSecretKey:    strings.TrimSpace(getenv("TELEGRAM_MINIAPP_SECRET_KEY", "")),
		BillingStripeSecretKey:      getenv("BILLING_STRIPE_SECRET_KEY", ""),
		BillingStripeWebhookSecret:  getenv("BILLING_STRIPE_WEBHOOK_SECRET", ""),
		BillingBankWebhookSecret:    getenv("BILLING_BANK_WEBHOOK_SECRET", ""),
		BotArenaAPIURL:              getenv("BOT_ARENA_API_URL", "http://localhost:8080"),
		OnboardingSiteURL:           strings.TrimRight(getenv("ONBOARDING_SITE_URL", "https://arenasoldout.com"), "/"),
		OnboardingTermsURL:          strings.TrimSpace(getenv("ONBOARDING_TERMS_URL", "")),
		OnboardingPrivacyURL:        strings.TrimSpace(getenv("ONBOARDING_PRIVACY_URL", "")),
		PlatformTermsURL:            strings.TrimSpace(getenv("PLATFORM_TERMS_URL", "")),
		OnboardingTurnstileSecret:   getenv("ONBOARDING_TURNSTILE_SECRET", ""),
		ContactFormTurnstileSecret:  getenv("CONTACT_FORM_TURNSTILE_SECRET", ""),
		ContactFormTurnstileSiteKey: strings.TrimSpace(getenv("CONTACT_FORM_TURNSTILE_SITE_KEY", "")),
		ShopTurnstileSecret:         strings.TrimSpace(getenv("SHOP_TURNSTILE_SECRET", "")),
		ShopTurnstileSiteKey:        strings.TrimSpace(getenv("SHOP_TURNSTILE_SITE_KEY", "")),
		ShopCardTokenEncKey:         strings.TrimSpace(getenv("SHOP_CARD_TOKEN_ENC_KEY", "")),
		ShopSubscriptionLinkKey:     strings.TrimSpace(getenv("SHOP_SUBSCRIPTION_LINK_KEY", "")),
		BotMetricsAddr:              getenv("BOT_METRICS_ADDR", ":9092"),
		PosterLLMAPIKey:             getenv("POSTER_LLM_API_KEY", ""),
		PosterLLMModel:              getenv("POSTER_LLM_MODEL", "claude-sonnet-5"),
		PosterLLMBaseURL:            getenv("POSTER_LLM_BASE_URL", DefaultPosterLLMBaseURL),
		PosterLLMProvider:           strings.ToLower(strings.TrimSpace(getenv("POSTER_LLM_PROVIDER", PosterProviderAnthropic))),
		PosterLLMFallbackProvider:   strings.ToLower(strings.TrimSpace(getenv("POSTER_LLM_FALLBACK_PROVIDER", ""))),
		TranslateLLMAPIKey:          getenv("TRANSLATE_LLM_API_KEY", ""),
		TranslateLLMModel:           strings.TrimSpace(getenv("TRANSLATE_LLM_MODEL", "claude-sonnet-5-5")),
		TranslateLLMBaseURL:         getenv("TRANSLATE_LLM_BASE_URL", DefaultPosterLLMBaseURL),
		GeminiAPIKey:                getenv("GEMINI_API_KEY", ""),
		PosterGeminiModel:           strings.TrimSpace(getenv("POSTER_GEMINI_MODEL", DefaultPosterGeminiModel)),
		PosterGeminiBaseURL:         getenv("POSTER_GEMINI_BASE_URL", DefaultPosterGeminiBaseURL),
		TextFormatLLMModel:          strings.TrimSpace(getenv("TEXT_FORMAT_LLM_MODEL", "claude-haiku-5-5")),
		VenueGenURL:                 strings.TrimRight(strings.TrimSpace(getenv("VENUE_GEN_URL", "")), "/"),
		VenueGenToken:               strings.TrimSpace(getenv("VENUE_GEN_TOKEN", "")),
		MetaAppID:                   strings.TrimSpace(getenv("META_APP_ID", "")),
		MetaAppSecret:               strings.TrimSpace(getenv("META_APP_SECRET", "")),
		MetaLoginConfigID:           strings.TrimSpace(getenv("META_LOGIN_CONFIG_ID", "")),
		MetaGraphVersion:            strings.TrimSpace(getenv("META_GRAPH_VERSION", DefaultMetaGraphVersion)),
		MetaOAuthRedirectURL:        strings.TrimSpace(getenv("META_OAUTH_REDIRECT_URL", "")),
		MetaTokenEncKey:             strings.TrimSpace(getenv("META_TOKEN_ENC_KEY", "")),
		MetaAssetEdges:              strings.TrimSpace(getenv("META_ASSET_EDGES", "")),
		MetaDataDeletionStatusURL:   strings.TrimSpace(getenv("META_DATA_DELETION_STATUS_URL", DefaultMetaDataDeletionStatusURL)),
		MetaWebhookVerifyToken:      strings.TrimSpace(getenv("META_WEBHOOK_VERIFY_TOKEN", "")),

		MetricsBearerToken: getenv("METRICS_BEARER_TOKEN", ""),

		ScannerIOSTeamID:         strings.ToUpper(strings.TrimSpace(getenv("SCANNER_IOS_TEAM_ID", ""))),
		ScannerAndroidCertSHA256: parseScannerCertList(getenv("SCANNER_ANDROID_CERT_SHA256", "")),
	}

	// Parse errors are collected together with Validate() errors so a single
	// boot attempt surfaces every problem at once.
	var parseErrs []error

	// OTEL sampling ratio (0.0 - 1.0).
	if sampleStr := getenv("OTEL_TRACES_SAMPLER_ARG", ""); sampleStr != "" {
		ratio, perr := strconv.ParseFloat(strings.TrimSpace(sampleStr), 64)
		if perr != nil {
			parseErrs = append(parseErrs, fmt.Errorf(
				"config: OTEL_TRACES_SAMPLER_ARG must be a float in [0.0, 1.0] (got %q): %w",
				sampleStr, perr,
			))
		} else {
			cfg.OTELTracesSampler = ratio
		}
	} else {
		cfg.OTELTracesSampler = 1.0
	}

	// OTEL gRPC insecure flag.
	insecureBool, err := getenvBool("OTEL_EXPORTER_OTLP_INSECURE", true)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.OTELInsecure = insecureBool

	v, err := getenvInt64("BODY_LIMIT_BYTES", 1048576)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.BodyLimitBytes = v

	vMedia, err := getenvInt64("MEDIA_UPLOAD_MAX_BYTES", 33554432)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.MediaUploadMaxBytes = vMedia

	// TRUSTED_PROXY_COUNT — number of trusted reverse-proxy hops. Defaults to
	// 0 (ignore XFF, use RemoteAddr for rate limiting). See TrustedClientIP.
	iTPC, err := getenvInt("TRUSTED_PROXY_COUNT", 0)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.TrustedProxyCount = iTPC

	// WEB_SESSION_IDLE_HOURS — idle window of a web event center session.
	iIdle, err := getenvInt("WEB_SESSION_IDLE_HOURS", 72)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	if iIdle < 0 || iIdle > 720 {
		parseErrs = append(parseErrs, fmt.Errorf("WEB_SESSION_IDLE_HOURS must be 0..720 (got %d)", iIdle))
	}
	cfg.WebSessionIdleHours = iIdle

	// PUBLIC_FEED_TOKEN_RATE_LIMIT / PUBLIC_CHECKOUT_TOKEN_RATE_LIMIT /
	// PUBLIC_API_IP_RATE_LIMIT — public widget API limits. See the field
	// docs above: the feed-token limit is site-wide, not per-visitor.
	iFeedTokRL, err := getenvInt("PUBLIC_FEED_TOKEN_RATE_LIMIT", 20000)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.PublicFeedTokenRateLimit = iFeedTokRL

	iCheckoutTokRL, err := getenvInt("PUBLIC_CHECKOUT_TOKEN_RATE_LIMIT", 120)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.PublicCheckoutTokenRateLimit = iCheckoutTokRL

	iAPIIPRL, err := getenvInt("PUBLIC_API_IP_RATE_LIMIT", 600)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.PublicAPIIPRateLimit = iAPIIPRL

	// PUBLIC_PROMO_FAIL_TOKEN_RATE_LIMIT / PUBLIC_PROMO_FAIL_IP_RATE_LIMIT —
	// refused promo-code attempts per minute. See the field docs above.
	iPromoFailTok, err := getenvInt("PUBLIC_PROMO_FAIL_TOKEN_RATE_LIMIT", 300)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.PublicPromoFailTokenLimit = iPromoFailTok

	iPromoFailIP, err := getenvInt("PUBLIC_PROMO_FAIL_IP_RATE_LIMIT", 10)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.PublicPromoFailIPLimit = iPromoFailIP

	// PUBLIC_PAGE_TRACK_EVENT_RATE_LIMIT / PUBLIC_PAGE_TRACK_IP_RATE_LIMIT —
	// page statistics beacon, see the field docs above.
	iTrackEvent, err := getenvInt("PUBLIC_PAGE_TRACK_EVENT_RATE_LIMIT", 6000)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.PublicPageTrackEventLimit = iTrackEvent

	iTrackIP, err := getenvInt("PUBLIC_PAGE_TRACK_IP_RATE_LIMIT", 120)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.PublicPageTrackIPLimit = iTrackIP

	// POSTER_READS_PER_ORG_PER_DAY: model calls per organization per day.
	posterReads, err := getenvInt("POSTER_READS_PER_ORG_PER_DAY", 50)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	if posterReads < 0 {
		parseErrs = append(parseErrs, fmt.Errorf("POSTER_READS_PER_ORG_PER_DAY must not be negative (0 switches the cap off), got %d", posterReads))
	}
	cfg.PosterReadsPerOrgPerDay = posterReads

	// POSTER_LLM_PROVIDER / POSTER_LLM_FALLBACK_PROVIDER: which vision provider
	// reads posters. A typo must stop the boot, not silently read with the
	// wrong provider.
	if !validPosterProvider(cfg.PosterLLMProvider, false) {
		parseErrs = append(parseErrs, fmt.Errorf("POSTER_LLM_PROVIDER must be %q or %q, got %q", PosterProviderAnthropic, PosterProviderGemini, cfg.PosterLLMProvider))
	}
	if !validPosterProvider(cfg.PosterLLMFallbackProvider, true) {
		parseErrs = append(parseErrs, fmt.Errorf("POSTER_LLM_FALLBACK_PROVIDER must be empty, %q or %q, got %q", PosterProviderAnthropic, PosterProviderGemini, cfg.PosterLLMFallbackProvider))
	} else if cfg.PosterLLMFallbackProvider != "" && cfg.PosterLLMFallbackProvider == cfg.PosterLLMProvider {
		parseErrs = append(parseErrs, fmt.Errorf("POSTER_LLM_FALLBACK_PROVIDER must differ from POSTER_LLM_PROVIDER (both %q)", cfg.PosterLLMProvider))
	}

	// TEXT_FORMATS_PER_USER_PER_DAY / TEXT_FORMATS_PER_ORG_PER_DAY: model calls of
	// the text-formatting route per person and per organization per day.
	// EVENT_PAGE_READS_PER_ORG_PER_DAY: model readings of event pages.
	for _, capEnv := range []struct {
		name string
		def  int
		dst  *int
	}{
		{"TEXT_FORMATS_PER_USER_PER_DAY", 100, &cfg.TextFormatsPerUserPerDay},
		{"TEXT_FORMATS_PER_ORG_PER_DAY", 500, &cfg.TextFormatsPerOrgPerDay},
		{"EVENT_PAGE_READS_PER_ORG_PER_DAY", 30, &cfg.EventPageReadsPerOrgPerDay},
	} {
		v, err := getenvInt(capEnv.name, capEnv.def)
		if err != nil {
			parseErrs = append(parseErrs, err)
		}
		if v < 0 {
			parseErrs = append(parseErrs, fmt.Errorf("%s must not be negative (0 switches the cap off), got %d", capEnv.name, v))
		}
		*capEnv.dst = v
	}

	// PUBLIC_TICKETS_BASE_URL / WIDGET_PAYMENT_WINDOW_SECONDS /
	// WIDGET_PAYMENT_GRACE_SECONDS — widget hosted-payment redirect flow.
	cfg.PublicTicketsBaseURL = strings.TrimRight(strings.TrimSpace(getenv("PUBLIC_TICKETS_BASE_URL", "")), "/")
	cfg.StripeWalletDomains = parseHostList(getenv("STRIPE_WALLET_DOMAINS", ""))
	cfg.ShopPublicBaseURL = strings.TrimRight(strings.TrimSpace(getenv("SHOP_PUBLIC_BASE_URL", "")), "/")
	cfg.ShortLinkBaseURL = strings.TrimRight(strings.TrimSpace(getenv("SHORT_LINK_BASE_URL", "https://go.arenasoldout.com")), "/")
	cfg.ShortLinkFallbackURL = strings.TrimRight(strings.TrimSpace(getenv("SHORT_LINK_FALLBACK_URL", "")), "/")

	iPayWindow, err := getenvInt("WIDGET_PAYMENT_WINDOW_SECONDS", 1860)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.WidgetPaymentWindowSeconds = iPayWindow

	iPayGrace, err := getenvInt("WIDGET_PAYMENT_GRACE_SECONDS", 120)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.WidgetPaymentGraceSeconds = iPayGrace

	// STRIPE_API_BASE_URL — test/dev only, rejected in production by Validate.
	cfg.StripeAPIBaseURL = strings.TrimRight(strings.TrimSpace(getenv("STRIPE_API_BASE_URL", "")), "/")
	// STRIPE_ELEMENTS_ENABLED — the embedded checkout's switch, on by default.
	if elements, err := getenvBool("STRIPE_ELEMENTS_ENABLED", true); err != nil {
		parseErrs = append(parseErrs, err)
	} else {
		cfg.StripeElementsEnabled = elements
	}
	// HOLD_ON_CLICK_ENABLED / HOLD_IP_LIMIT_ENABLED / HOLD_VISITOR_KEY — the
	// seat hold at the click (spec 67), off by default.
	if v, err := getenvBool("HOLD_ON_CLICK_ENABLED", false); err != nil {
		parseErrs = append(parseErrs, err)
	} else {
		cfg.HoldOnClickEnabled = v
	}
	if v, err := getenvBool("HOLD_IP_LIMIT_ENABLED", false); err != nil {
		parseErrs = append(parseErrs, err)
	} else {
		cfg.HoldIPLimitEnabled = v
	}
	cfg.HoldVisitorKey = strings.TrimSpace(getenv("HOLD_VISITOR_KEY", ""))
	// FLITT_API_BASE_URL — test/dev only, rejected in production by Validate.
	cfg.FlittAPIBaseURL = strings.TrimRight(strings.TrimSpace(getenv("FLITT_API_BASE_URL", "")), "/")
	// ALLPAY_API_BASE_URL — test/dev only, rejected in production by Validate.
	cfg.AllPayAPIBaseURL = strings.TrimRight(strings.TrimSpace(getenv("ALLPAY_API_BASE_URL", "")), "/")
	// PAYPLUS_API_BASE_URL — test/dev only, rejected in production by Validate.
	cfg.PayPlusAPIBaseURL = strings.TrimRight(strings.TrimSpace(getenv("PAYPLUS_API_BASE_URL", "")), "/")
	// META_GRAPH_BASE_URL — test/dev only, rejected in production by Validate.
	cfg.MetaGraphBaseURL = strings.TrimRight(strings.TrimSpace(getenv("META_GRAPH_BASE_URL", "")), "/")

	d, err := getenvDuration("REQUEST_TIMEOUT_SECONDS", 30*time.Second, true)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.RequestTimeout = d

	d, err = getenvDuration("SHUTDOWN_TIMEOUT", 20*time.Second, false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.ShutdownTimeout = d

	i32, err := getenvInt32("DB_POOL_MIN_CONNS", 2)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.DBPoolMinConns = i32

	i32, err = getenvInt32("DB_POOL_MAX_CONNS", 20)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.DBPoolMaxConns = i32

	d, err = getenvDuration("DB_POOL_MAX_CONN_LIFETIME", time.Hour, false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.DBPoolMaxConnLife = d

	d, err = getenvDuration("DB_POOL_MAX_CONN_IDLE_TIME", 30*time.Minute, false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.DBPoolMaxConnIdle = d

	b, err := getenvBool("DB_LOG_QUERIES", false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.DBLogQueries = b

	// This remains off by default and is constrained again by validateProduction.
	b, err = getenvBool("ALLOW_PRIVATE_DB_PLAINTEXT", false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.AllowPrivateDBPlaintext = b

	// Test/dev only, rejected in production by Validate.
	b, err = getenvBool("EGRESS_ALLOW_PRIVATE_TARGETS", false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.EgressAllowPrivateTargets = b

	// Stub auth defaults to on in development so /v1/echo is testable without
	// wiring a real IdP, and off otherwise so a forgotten variable in
	// staging/production cannot silently accept dev tokens.
	stubDefault := cfg.AppEnv == EnvDevelopment
	b, err = getenvBool("ENABLE_DEV_AUTH", stubDefault)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.EnableStubAuth = b

	b, err = getenvBool("ONBOARDING_ENABLED", false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.OnboardingEnabled = b

	b, err = getenvBool("BILLING_ORGANIZER_ENABLED", false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.BillingOrganizerEnabled = b

	b, err = getenvBool("BOT_SELF_ONBOARDING_ENABLED", false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.BotSelfOnboardingEnabled = b

	b, err = getenvBool("BOT_ONBOARDING_SITE_BUTTON", false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.BotOnboardingSiteButton = b

	b, err = getenvBool("SHOP_DELIVERY_BUTTONS_ENABLED", false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.ShopDeliveryButtonsEnabled = b

	b, err = getenvBool("BOT_MINIAPP_EDITOR_ENABLED", false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.BotMiniappEditorEnabled = b

	b, err = getenvBool("BOT_MINIAPP_INVITES_ENABLED", false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.BotMiniappInvitesEnabled = b

	cfg.BotSchemeButton = strings.ToLower(strings.TrimSpace(getenv("BOT_SCHEME_BUTTON", "off")))
	switch cfg.BotSchemeButton {
	case "", "off":
		cfg.BotSchemeButton = "off"
	case "url", "web_app":
	default:
		parseErrs = append(parseErrs, fmt.Errorf("BOT_SCHEME_BUTTON must be off, url or web_app (got %q)", cfg.BotSchemeButton))
	}

	// JWT default TTL.
	d, err = getenvDuration("JWT_DEFAULT_TTL", time.Hour, false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.JWTDefaultTTL = d

	// Idempotency settings.
	d, err = getenvDuration("IDEMPOTENCY_TTL", 24*time.Hour, false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.IdempotencyTTL = d

	iKeyMax, err := getenvInt("IDEMPOTENCY_KEY_MAX_LENGTH", 255)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.IdempotencyKeyMaxLength = iKeyMax

	// Worker settings.
	iConc, err := getenvInt("WORKER_CONCURRENCY", 4)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.WorkerConcurrency = iConc

	d, err = getenvDuration("WORKER_POLL_INTERVAL", time.Second, false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.WorkerPollInterval = d
	d, err = getenvDuration("SENDER_VERIFICATION_POLL_INTERVAL", 15*time.Minute, false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.SenderVerificationPollInterval = d

	d, err = getenvDuration("WORKER_JOB_TIMEOUT", 5*time.Minute, false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.WorkerJobTimeout = d

	d, err = getenvDuration("WORKER_RETRY_BACKOFF_BASE", 10*time.Second, false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.WorkerRetryBackoffBase = d

	d, err = getenvDuration("WORKER_RETRY_BACKOFF_MAX", 10*time.Minute, false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.WorkerRetryBackoffMax = d

	if raw := strings.TrimSpace(getenv("BILLING_COLLECT_SINCE", "")); raw != "" {
		since, perr := time.Parse(time.RFC3339, raw)
		if perr != nil {
			parseErrs = append(parseErrs, fmt.Errorf("BILLING_COLLECT_SINCE must be an RFC 3339 timestamp (got %q): %w", raw, perr))
		}
		cfg.BillingCollectSince = since.UTC()
	}

	// Outbox settings.
	d, err = getenvDuration("OUTBOX_POLL_INTERVAL", 2*time.Second, false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.OutboxPollInterval = d

	iBatch, err := getenvInt("OUTBOX_BATCH_SIZE", 50)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.OutboxBatchSize = iBatch

	// Debug routes flag.
	b, err = getenvBool("DEBUG_ROUTES_ENABLED", false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.DebugRoutesEnabled = b

	// Fault-injection flag.
	b, err = getenvBool("FAULT_INJECT_OUTBOX_AFTER_AUDIT", false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.FaultInjectOutboxAfterAudit = b

	// Bil24 compatibility gateway.
	b, err = getenvBool("BIL24_COMPAT_ENABLED", false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.Bil24CompatEnabled = b

	// Bil24 gateway credential enforcement. Defaults to TRUE — the gateway
	// must never mount without fid/token validation unless an operator
	// explicitly opts out (and production rejects that opt-out entirely,
	// see validateProduction). Before feature #390 this variable was
	// documented but never parsed, silently leaving requireToken=false.
	b, err = getenvBool("BIL24_REQUIRE_TOKEN", true)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.Bil24RequireToken = b

	// Bil24 gateway token verification cache TTL (perf fix).
	d, err = getenvDuration("BIL24_TOKEN_CACHE_TTL", 5*time.Minute, false)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.Bil24TokenCacheTTL = d

	// MEDIA_VARIANT_WORKERS - concurrent picture renders per process.
	iMVW, err := getenvInt("MEDIA_VARIANT_WORKERS", 1)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	if iMVW < 1 || iMVW > 8 {
		parseErrs = append(parseErrs, fmt.Errorf("MEDIA_VARIANT_WORKERS %d is out of range (allowed: 1..8)", iMVW))
	}
	cfg.MediaVariantWorkers = iMVW

	// Media S3 path-style flag.
	b, err = getenvBool("MEDIA_S3_USE_PATH_STYLE", true)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.MediaS3UsePathStyle = b

	// SMTP TLS flag.
	b, err = getenvBool("SMTP_USE_TLS", true)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.SMTPUseTLS = b

	// Ops watchdog daily heartbeat hour (UTC, 0-23).
	iHeartbeatHour, err := getenvInt("OPS_WATCHDOG_HEARTBEAT_HOUR_UTC", 7)
	if err != nil {
		parseErrs = append(parseErrs, err)
	}
	cfg.OpsWatchdogHeartbeatHourUTC = iHeartbeatHour

	if validateErr := cfg.Validate(); validateErr != nil {
		parseErrs = append(parseErrs, validateErr)
	}

	if len(parseErrs) > 0 {
		return nil, fmt.Errorf("config: invalid configuration: %w", errors.Join(parseErrs...))
	}
	return cfg, nil
}

// Validate inspects every field on the receiver and returns an aggregated
// error (errors.Join) enumerating every missing or invalid value. Returns nil
// when the configuration is acceptable.
//
// Production-only checks enforce the PR-00 safety contract: no dev auth,
// no weak secrets, no wildcard CORS, no query logging, safe DB TLS mode,
// signed media, SMTP email delivery, explicit non-noop outbox mode, and JSON
// log format.
// isHTTPSOrigin reports whether raw parses as a bare https origin: scheme
// https, a non-empty host, no user info, no query or fragment and no path
// beyond a single "/". A prefix check alone accepted "https://" and
// "https:///path", which build links without a host.
func isHTTPSOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" || u.Opaque != "" {
		return false
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	return u.Path == "" || u.Path == "/"
}

func (c *Config) Validate() error {
	var errs []error

	// --- AppEnv ---------------------------------------------------------------
	switch c.AppEnv {
	case EnvDevelopment, EnvStaging, EnvProduction:
	default:
		errs = append(errs, fmt.Errorf(
			"APP_ENV %q is invalid (allowed: development|staging|production)", c.AppEnv,
		))
	}
	if !c.Role.valid() {
		errs = append(errs, fmt.Errorf("config role %q is unknown", c.Role))
	}

	// 0 is the unset value of a hand-built Config (mediastore then uses its
	// default); LoadFor rejects an explicit 0.
	if c.MediaVariantWorkers < 0 || c.MediaVariantWorkers > 8 {
		errs = append(errs, fmt.Errorf(
			"MEDIA_VARIANT_WORKERS %d is out of range (allowed: 1..8)", c.MediaVariantWorkers,
		))
	}

	// --- Scanner app links (spec 69 A.1) ----------------------------------------
	if c.ScannerIOSTeamID != "" && !scannerIOSTeamIDRe.MatchString(c.ScannerIOSTeamID) {
		errs = append(errs, errors.New(
			"SCANNER_IOS_TEAM_ID is invalid (allowed: 10 letters or digits)"))
	}
	for _, fp := range c.ScannerAndroidCertSHA256 {
		if !scannerCertSHARe.MatchString(fp) {
			errs = append(errs, fmt.Errorf(
				"SCANNER_ANDROID_CERT_SHA256 entry %q is invalid (allowed: 32 hex pairs AA:BB:..., comma-separated)", fp))
		}
	}

	// --- HTTP -----------------------------------------------------------------
	if strings.TrimSpace(c.HTTPListenAddr) == "" {
		errs = append(errs, errors.New("HTTP_LISTEN_ADDR is required"))
	}

	// The Mini App key has one shape in every environment: a wrong one would
	// make every sign-in fail with a signature error nobody can trace to it.
	if c.uses(capEdge) && c.TelegramMiniappSecretKey != "" && !ValidTelegramMiniappSecretKey(c.TelegramMiniappSecretKey) {
		errs = append(errs, errors.New(
			"TELEGRAM_MINIAPP_SECRET_KEY must be 64 hexadecimal characters:"+
				" the derived key HMAC-SHA256(\"WebAppData\", bot token), not the bot token itself"))
	}

	if c.IsProduction() && c.AnalyticsSyncToken != "" {
		if len(c.AnalyticsSyncToken) < 32 {
			errs = append(errs, fmt.Errorf(
				"ANALYTICS_SYNC_TOKEN must be at least 32 characters in production (got %d)", len(c.AnalyticsSyncToken)))
		}
		if c.BotServiceToken != "" && c.AnalyticsSyncToken == c.BotServiceToken {
			errs = append(errs, errors.New("ANALYTICS_SYNC_TOKEN must differ from BOT_SERVICE_TOKEN"))
		}
	}

	// --- Database -------------------------------------------------------------
	if strings.TrimSpace(c.DatabaseURL) == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	} else if !looksLikePostgresDSN(c.DatabaseURL) {
		errs = append(errs, fmt.Errorf(
			"DATABASE_URL must be a postgres:// or postgresql:// DSN (got %q)", redactDSN(c.DatabaseURL),
		))
	}

	if c.DBPoolMinConns < 0 {
		errs = append(errs, fmt.Errorf(
			"DB_POOL_MIN_CONNS must be >= 0 (got %d)", c.DBPoolMinConns,
		))
	}
	if c.DBPoolMaxConns <= 0 {
		errs = append(errs, fmt.Errorf(
			"DB_POOL_MAX_CONNS must be > 0 (got %d)", c.DBPoolMaxConns,
		))
	}
	if c.DBPoolMinConns > c.DBPoolMaxConns {
		errs = append(errs, fmt.Errorf(
			"DB_POOL_MIN_CONNS (%d) must be <= DB_POOL_MAX_CONNS (%d)",
			c.DBPoolMinConns, c.DBPoolMaxConns,
		))
	}
	if c.BodyLimitBytes <= 0 {
		errs = append(errs, fmt.Errorf(
			"BODY_LIMIT_BYTES must be > 0 (got %d)", c.BodyLimitBytes,
		))
	}
	if c.MediaUploadMaxBytes <= 0 {
		errs = append(errs, fmt.Errorf(
			"MEDIA_UPLOAD_MAX_BYTES must be > 0 (got %d)", c.MediaUploadMaxBytes,
		))
	}
	if c.RequestTimeout <= 0 {
		errs = append(errs, errors.New("REQUEST_TIMEOUT_SECONDS must be > 0"))
	}
	if c.ShutdownTimeout <= 0 {
		errs = append(errs, errors.New("SHUTDOWN_TIMEOUT must be > 0"))
	}

	// --- Locale ---------------------------------------------------------------
	if strings.TrimSpace(c.DefaultLocale) == "" {
		errs = append(errs, errors.New("DEFAULT_LOCALE is required"))
	}
	if len(c.ActiveLocales) == 0 {
		errs = append(errs, errors.New("ACTIVE_LOCALES must contain at least one locale"))
	} else if !contains(c.ActiveLocales, c.DefaultLocale) {
		errs = append(errs, fmt.Errorf(
			"DEFAULT_LOCALE %q must appear in ACTIVE_LOCALES %v",
			c.DefaultLocale, c.ActiveLocales,
		))
	}

	// --- Log format / level ---------------------------------------------------
	switch strings.ToLower(c.LogFormat) {
	case "json", "text":
	default:
		errs = append(errs, fmt.Errorf(
			"LOG_FORMAT must be 'json' or 'text' (got %q)", c.LogFormat,
		))
	}
	switch strings.ToLower(c.LogLevel) {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, fmt.Errorf(
			"LOG_LEVEL must be one of debug|info|warn|error (got %q)", c.LogLevel,
		))
	}

	// --- OTEL -----------------------------------------------------------------
	if c.OTELTracesSampler < 0.0 || c.OTELTracesSampler > 1.0 {
		errs = append(errs, fmt.Errorf(
			"OTEL_TRACES_SAMPLER_ARG must be in [0.0, 1.0] (got %v)", c.OTELTracesSampler,
		))
	}

	// --- Auth stub ------------------------------------------------------------
	if c.EnableStubAuth {
		if c.uses(capEdge) && strings.TrimSpace(c.JWTSecretStub) == "" {
			errs = append(errs, errors.New(
				"JWT_SIGNING_SECRET is required when ENABLE_DEV_AUTH=true",
			))
		}
		if c.AppEnv == EnvProduction {
			errs = append(errs, errors.New(
				"ENABLE_DEV_AUTH must be false in production (APP_ENV=production)",
			))
		}
	}

	// --- Outbox dispatcher (worker) ------------------------------------------
	if c.uses(capOutbox) {
		errs = append(errs, c.validateOutbox()...)
	}

	// --- Email delivery (worker) ----------------------------------------------
	if c.uses(capMail) {
		errs = append(errs, c.validateEmail()...)
	}

	// --- Media storage backend (api, worker) ----------------------------------
	if c.uses(capMedia) {
		errs = append(errs, c.validateMedia()...)
		errs = append(errs, c.validateMediaSigning()...)
	}

	// --- Venue SVG generator (worker) ---------------------------------------
	if c.uses(capVenueGen) && c.VenueGenURL != "" {
		u, err := url.Parse(c.VenueGenURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf(
				"VENUE_GEN_URL must be an http or https origin such as http://venue-gen:8090 (got %q)", c.VenueGenURL,
			))
		}
	}

	// --- Seat hold at the click (api, spec 67) -------------------------------
	errs = append(errs, c.validateHoldOnClick()...)

	// --- Meta connection (api, worker) ------------------------------------
	if c.uses(capMeta) && c.MetaGraphVersion != "" && !metaGraphVersionPattern.MatchString(c.MetaGraphVersion) {
		errs = append(errs, fmt.Errorf(
			"META_GRAPH_VERSION must look like v25.0 (got %q)", c.MetaGraphVersion,
		))
	}

	// --- Ops watchdog -----------------------------------------------------
	if c.OpsWatchdogHeartbeatHourUTC < 0 || c.OpsWatchdogHeartbeatHourUTC > 23 {
		errs = append(errs, fmt.Errorf(
			"OPS_WATCHDOG_HEARTBEAT_HOUR_UTC must be 0-23 (got %d)", c.OpsWatchdogHeartbeatHourUTC,
		))
	}

	// =========================================================================
	// PRODUCTION-ONLY safety checks (PR-00)
	// =========================================================================
	if c.AppEnv == EnvProduction {
		errs = append(errs, c.validateProduction()...)
	}

	if len(errs) == 0 {
		return nil
	}
	return errors.Join(errs...)
}

// validateHoldOnClick checks the settings of the seat hold at the click
// (spec 67): with HOLD_ON_CLICK_ENABLED on, arena-api needs HOLD_VISITOR_KEY,
// at least 32 characters in production. Only the api role reads them.
func (c *Config) validateHoldOnClick() []error {
	if !c.uses(capEdge) || !c.HoldOnClickEnabled {
		return nil
	}
	key := strings.TrimSpace(c.HoldVisitorKey)
	switch {
	case key == "":
		return []error{errors.New("HOLD_VISITOR_KEY is required when HOLD_ON_CLICK_ENABLED is true")}
	case c.IsProduction() && len(key) < 32:
		return []error{fmt.Errorf(
			"HOLD_VISITOR_KEY must be at least 32 characters in production (got %d)", len(key))}
	}
	return nil
}

// validateOutbox checks OUTBOX_MODE and the settings its webhook mode needs.
func (c *Config) validateOutbox() []error {
	var errs []error
	switch c.OutboxMode {
	case OutboxModeNoop, OutboxModeWebhook, OutboxModeDisabled, "":
		// basic values accepted; further production checks below
	default:
		errs = append(errs, fmt.Errorf(
			"OUTBOX_MODE %q is invalid (allowed: noop|webhook|disabled or empty for dev default)",
			c.OutboxMode,
		))
	}
	if c.OutboxMode == OutboxModeWebhook {
		if strings.TrimSpace(c.OutboxWebhookURL) == "" {
			errs = append(errs, errors.New(
				"OUTBOX_WEBHOOK_URL is required when OUTBOX_MODE=webhook",
			))
		}
		// Webhook mode requires a signing secret to authenticate deliveries.
		// Unsigned webhook calls cannot be verified by subscribers (PR-04).
		if strings.TrimSpace(c.OutboxSigningSecret) == "" {
			errs = append(errs, errors.New(
				"OUTBOX_SIGNING_SECRET is required when OUTBOX_MODE=webhook",
			))
		} else if len(strings.TrimSpace(c.OutboxSigningSecret)) < 32 {
			errs = append(errs, fmt.Errorf(
				"OUTBOX_SIGNING_SECRET must be at least 32 bytes when OUTBOX_MODE=webhook (got %d)",
				len(strings.TrimSpace(c.OutboxSigningSecret)),
			))
		}
	}

	return errs
}

// validateEmail checks EMAIL_MODE and the SMTP settings its smtp mode needs.
func (c *Config) validateEmail() []error {
	var errs []error
	switch c.EmailMode {
	case EmailModeLog, EmailModeSMTP, "":
		// basic values accepted; further production checks below
	default:
		errs = append(errs, fmt.Errorf(
			"EMAIL_MODE %q is invalid (allowed: log|smtp or empty for dev default)",
			c.EmailMode,
		))
	}
	if c.EmailMode == EmailModeSMTP {
		if strings.TrimSpace(c.SMTPHost) == "" {
			errs = append(errs, errors.New(
				"SMTP_HOST is required when EMAIL_MODE=smtp",
			))
		}
		if strings.TrimSpace(c.SMTPFrom) == "" {
			errs = append(errs, errors.New(
				"SMTP_FROM is required when EMAIL_MODE=smtp",
			))
		}
	}
	if v := strings.TrimSpace(c.TicketEmailFrom); v != "" {
		if a, err := mail.ParseAddress(v); err != nil || a.Address != v {
			errs = append(errs, errors.New(
				"TICKET_EMAIL_FROM must be a bare e-mail address (no display name)",
			))
		}
	}

	return errs
}

// validateMediaSigning demands MEDIA_SIGNING_SECRET for any MEDIA_BACKEND
// outside development. The worker signs the links the api verifies and holds
// no JWT secret, so the development fallback to it would make the two keys
// differ: links in letters would fail and logos and posters would vanish.
func (c *Config) validateMediaSigning() []error {
	if c.AppEnv != EnvStaging && c.AppEnv != EnvProduction {
		return nil
	}
	backend := strings.TrimSpace(c.MediaBackend)
	if backend == "" || strings.TrimSpace(c.MediaSigningSecret) != "" {
		return nil
	}
	return []error{fmt.Errorf(
		"MEDIA_SIGNING_SECRET is required when MEDIA_BACKEND=%s in %s"+
			" (the same value on api and worker; the JWT fallback is for development only)",
		backend, c.AppEnv,
	)}
}

// validateMedia checks MEDIA_BACKEND and the settings the chosen backend needs.
func (c *Config) validateMedia() []error {
	var errs []error
	switch strings.ToLower(strings.TrimSpace(c.MediaBackend)) {
	case "":
		// inactive — fine
	case "local":
		if strings.TrimSpace(c.MediaLocalRoot) == "" {
			errs = append(errs, errors.New(
				"MEDIA_LOCAL_ROOT is required when MEDIA_BACKEND=local",
			))
		}
	case "s3":
		var missing []string
		if strings.TrimSpace(c.MediaS3Endpoint) == "" {
			missing = append(missing, "MEDIA_S3_ENDPOINT")
		}
		if strings.TrimSpace(c.MediaS3Region) == "" {
			missing = append(missing, "MEDIA_S3_REGION")
		}
		if strings.TrimSpace(c.MediaS3Bucket) == "" {
			missing = append(missing, "MEDIA_S3_BUCKET")
		}
		if strings.TrimSpace(c.MediaS3AccessKeyID) == "" {
			missing = append(missing, "MEDIA_S3_ACCESS_KEY_ID")
		}
		if strings.TrimSpace(c.MediaS3SecretAccessKey) == "" {
			missing = append(missing, "MEDIA_S3_SECRET_ACCESS_KEY")
		}
		if len(missing) > 0 {
			errs = append(errs, fmt.Errorf(
				"MEDIA_BACKEND=s3 requires: %s", strings.Join(missing, ", "),
			))
		}
	default:
		errs = append(errs, fmt.Errorf(
			"MEDIA_BACKEND %q is invalid (allowed: s3|local or empty for inactive)",
			c.MediaBackend,
		))
	}
	return errs
}

// validateProduction returns validation errors specific to APP_ENV=production.
// It is called from Validate() when AppEnv == EnvProduction.
//
// Production rejects every unsafe silent fallback:
//   - weak/missing JWT secret (< 32 bytes or known dev placeholder)
//   - dev auth enabled
//   - wildcard CORS
//   - query logging enabled
//   - unsafe DB TLS mode (absent, prefer, disable, or allow sslmode — only
//     require, verify-ca, and verify-full are accepted)
//   - unsigned local media (MEDIA_BACKEND=local without MEDIA_SIGNING_SECRET)
//   - log-only email (EMAIL_MODE=log or not configured)
//   - implicit/noop outbox mode (OUTBOX_MODE empty or noop)
//   - text log format
//
// Each rule applies to the roles that read its settings (roles.go): the
// rules on the database, the log format and the debug / test-seam flags apply
// to every role, the rest only where c.uses says so.
func (c *Config) validateProduction() []error {
	var errs []error

	// 1. JWT secret must be present and strong (api, bot).
	if c.uses(capJWT) {
		errs = append(errs, c.validateProductionJWT()...)
	}

	// 2. Dev auth must be disabled (also enforced by EnableStubAuth block, but
	// repeat here so the error appears in production context too).
	// (Already covered by validateProduction guard, but explicit is better.)

	// 3. Wildcard CORS is forbidden (api).
	for _, origin := range c.CORSAllowedOrigins {
		if c.uses(capEdge) && strings.TrimSpace(origin) == "*" {
			errs = append(errs, errors.New(
				"CORS_ALLOWED_ORIGINS must not contain wildcard '*' in production",
			))
			break
		}
	}

	// 4. Query logging exposes PII and degrades performance.
	if c.DBLogQueries {
		errs = append(errs, errors.New(
			"DB_LOG_QUERIES must be false in production",
		))
	}

	// 5. DB TLS mode must be explicitly safe. Absent, prefer, disable, and allow
	// are all rejected because they permit plaintext fallback. Only require,
	// verify-ca, and verify-full enforce an encrypted connection with server
	// certificate validation.
	if !productionDBTLSSafe(c.DatabaseURL) && !c.privateDBPlaintextAllowed() {
		errs = append(errs, fmt.Errorf(
			"DATABASE_URL uses an unsafe TLS mode in production"+
				" (absent, prefer, disable, and allow sslmode are all rejected);"+
				" explicitly set sslmode=require, sslmode=verify-ca, or sslmode=verify-full"+
				" (or set ALLOW_PRIVATE_DB_PLAINTEXT=true only for a private Docker-network host)",
		))
	}

	// 6. Any media backend requires an explicit, strong signing secret in
	// production (api, worker); its presence is already checked for staging
	// and production by validateMediaSigning.
	if c.uses(capMedia) && strings.TrimSpace(c.MediaBackend) != "" {
		if len(strings.TrimSpace(c.MediaSigningSecret)) > 0 && len(strings.TrimSpace(c.MediaSigningSecret)) < minJWTSecretLen {
			errs = append(errs, fmt.Errorf(
				"MEDIA_SIGNING_SECRET must be at least %d bytes in production, got %d",
				minJWTSecretLen, len(strings.TrimSpace(c.MediaSigningSecret)),
			))
		}
	}

	// 7. Log-only email is forbidden. Must be smtp (worker).
	if c.uses(capMail) && (c.EmailMode == EmailModeLog || c.EmailMode == "") {
		errs = append(errs, errors.New(
			"EMAIL_MODE must be 'smtp' in production; log-only delivery is forbidden",
		))
	}

	// 8. Implicit or noop outbox mode is forbidden. Must be webhook or disabled
	// (worker).
	if c.uses(capOutbox) && (c.OutboxMode == OutboxModeNoop || c.OutboxMode == "") {
		errs = append(errs, errors.New(
			"OUTBOX_MODE must be 'webhook' or 'disabled' in production; noop/implicit mode is forbidden",
		))
	}

	// 9. Log format must be JSON in production for log aggregator compatibility.
	if !strings.EqualFold(c.LogFormat, "json") {
		errs = append(errs, errors.New(
			"LOG_FORMAT must be 'json' in production",
		))
	}

	// 10. APP_PUBLIC_URL must be a non-empty absolute https URL in production
	// for arena-api, and wherever EMAIL_MODE=smtp (the worker, which must run
	// smtp anyway). The worker builds every link of a letter on it; the api
	// builds operator links and falls back to it for API_PUBLIC_URL. Without
	// it links would come from spoofable request headers or have no host.
	if c.uses(capPublicURL) && (c.Role == RoleAPI || c.EmailMode == EmailModeSMTP) {
		pub := strings.TrimSpace(c.AppPublicURL)
		if pub == "" {
			errs = append(errs, errors.New(
				"APP_PUBLIC_URL is required in production"+
					" (must be a non-empty absolute https URL, e.g. https://app.example.com)",
			))
		} else if !strings.HasPrefix(strings.ToLower(pub), "https://") {
			errs = append(errs, fmt.Errorf(
				"APP_PUBLIC_URL must start with https:// in production (got %q);"+
					" http:// and relative URLs are forbidden",
				pub,
			))
		}
	}

	// 10c. API_PUBLIC_URL, when set, is the origin of signed media and ticket
	// links (api, worker): https only.
	if api := strings.TrimSpace(c.APIPublicURL); c.uses(capPublicURL) && api != "" &&
		!strings.HasPrefix(strings.ToLower(api), "https://") {
		errs = append(errs, fmt.Errorf(
			"API_PUBLIC_URL must start with https:// in production (got %q)", api,
		))
	}

	// 10a. EVENT_CENTER_PUBLIC_URL, when set, receives organizers' password
	// links, so it obeys the same rule as APP_PUBLIC_URL: https only.
	if ec := strings.TrimSpace(c.EventCenterPublicURL); ec != "" && !isHTTPSOrigin(ec) {
		errs = append(errs, fmt.Errorf(
			"EVENT_CENTER_PUBLIC_URL must be an https:// address with a host and no path, query or fragment in production (got %q)", ec,
		))
	}

	// 10d. The short-link host is printed under QR codes (salelinks.ShortURL
	// appends "/<code>") and the redirect's fallback is where a stranger lands
	// from a printed code: https only, the host alone for the first. Load always
	// fills the base with its default, so only a non-empty value is judged. Read by
	// arena-api only (the public HTTP surface).
	if c.uses(capPublicURL) && c.uses(capEdge) {
		if base := strings.TrimSpace(c.ShortLinkBaseURL); base != "" && !isHTTPSOrigin(base) {
			errs = append(errs, fmt.Errorf(
				"SHORT_LINK_BASE_URL must be an https:// address with a host and no path, query or fragment in production (got %q)", base,
			))
		}
		if fb := strings.TrimSpace(c.ShortLinkFallbackURL); fb != "" && !strings.HasPrefix(strings.ToLower(fb), "https://") {
			errs = append(errs, fmt.Errorf(
				"SHORT_LINK_FALLBACK_URL must start with https:// in production (got %q)", fb,
			))
		}
	}

	// 11. Debug routes expose internal panic/slow endpoints and must never be
	// enabled in production where an operator Dokploy variable could mount them.

	// 10b. The legacy webhook routes' signing secret must be configured in
	// production. Without it those endpoints accept unsigned JSON, which
	// allows anyone who guesses a provider_payment_id to forge
	// payment.succeeded events (mint tickets) or forge refunds (cancel
	// tickets). ALLPAY_WEBHOOK_SECRET no longer counts: it never verified a
	// real AllPay delivery, and with AllPay on the per-config route only it
	// protects nothing.
	if c.uses(capEdge) && strings.TrimSpace(c.StripeWebhookSecret) == "" {
		errs = append(errs, errors.New(
			"STRIPE_WEBHOOK_SECRET must be set in production;"+
				" unsigned payment webhooks allow arbitrary ticket minting"+
				" (ALLPAY_WEBHOOK_SECRET is deprecated and does not count)",
		))
	}

	if c.DebugRoutesEnabled {
		errs = append(errs, errors.New(
			"DEBUG_ROUTES_ENABLED must be false in production;"+
				" debug endpoints (/v1/debug/panic etc.) are forbidden in production",
		))
	}

	// 12. Fault-injection flags simulate internal failures for testing atomicity.
	// They must never be active in production — their presence would cause real
	// transactions to be artificially rolled back.
	if c.FaultInjectOutboxAfterAudit {
		errs = append(errs, errors.New(
			"FAULT_INJECT_OUTBOX_AFTER_AUDIT must be false in production;"+
				" fault injection is forbidden in production",
		))
	}

	// 13. The Bil24 gateway must never mount without credential enforcement
	// in production (feature #390, PR2-32). BIL24_COMPAT_ENABLED=true with
	// BIL24_REQUIRE_TOKEN=false exposes state-mutating commands (RESERVATION,
	// UN_RESERVE, SCAN_TICKET) to unauthenticated callers.
	if c.uses(capEdge) && c.Bil24CompatEnabled && !c.Bil24RequireToken {
		errs = append(errs, errors.New(
			"BIL24_REQUIRE_TOKEN must be true when BIL24_COMPAT_ENABLED=true in production;"+
				" mounting the Bil24 gateway without fid/token enforcement is forbidden",
		))
	}

	// 14. The Bil24 gateway builds absolute ticket-PDF links
	// (PUBLIC_BASE_URL + /v1/public/checkout/<token>/tickets/<uuid>/pdf) for
	// GET_TICKETS_BY_ORDER (feature #495, spec §7.10/§16). PUBLIC_BASE_URL is
	// this deployment's APP_PUBLIC_URL. With it empty the WordPress site
	// receives host-less pdfUrl/downloadUrl values that no buyer can open, so
	// production refuses to mount the gateway without it.
	//
	// Feature #535 (spec 22 §2.1): the value actually used is API_PUBLIC_URL,
	// with APP_PUBLIC_URL as the single-host fallback — so the rule validates
	// the EFFECTIVE base returned by APIPublicBaseURL().
	if c.uses(capEdge) && c.Bil24CompatEnabled {
		pub := c.APIPublicBaseURL()
		if pub == "" {
			errs = append(errs, errors.New(
				"API_PUBLIC_URL (the spec's PUBLIC_BASE_URL; falls back to APP_PUBLIC_URL) is"+
					" required in production when BIL24_COMPAT_ENABLED=true; the gateway cannot"+
					" build absolute ticket PDF links, signed poster URLs or base_url/image_url"+
					" without it",
			))
		} else if !strings.HasPrefix(strings.ToLower(pub), "https://") {
			errs = append(errs, fmt.Errorf(
				"API_PUBLIC_URL (or its APP_PUBLIC_URL fallback) must start with https:// in"+
					" production (got %q); Bil24 ticket PDF and poster links must not be plaintext",
				pub,
			))
		}
	}

	// 15. STRIPE_API_BASE_URL exists only so an end-to-end test can point a
	// real arena-api process at a stub. In production it would send every
	// hosted checkout — with the organizer's own secret key on the request
	// and the buyer following whatever URL came back — to an endpoint that is
	// not Stripe. There is no legitimate production reason to set it.
	if strings.TrimSpace(c.StripeAPIBaseURL) != "" {
		errs = append(errs, errors.New(
			"STRIPE_API_BASE_URL must not be set in production;"+
				" it redirects hosted checkout calls away from api.stripe.com"+
				" and is for tests and local development only",
		))
	}

	// 16. FLITT_API_BASE_URL: same reasoning as STRIPE_API_BASE_URL above.
	if strings.TrimSpace(c.FlittAPIBaseURL) != "" {
		errs = append(errs, errors.New(
			"FLITT_API_BASE_URL must not be set in production;"+
				" it redirects hosted checkout calls away from pay.flitt.com"+
				" and is for tests and local development only",
		))
	}

	// 17. ALLPAY_API_BASE_URL: same reasoning as STRIPE_API_BASE_URL above.
	if strings.TrimSpace(c.AllPayAPIBaseURL) != "" {
		errs = append(errs, errors.New(
			"ALLPAY_API_BASE_URL must not be set in production;"+
				" it redirects hosted checkout calls away from allpay.to"+
				" and is for tests and local development only",
		))
	}

	// 17a. PAYPLUS_API_BASE_URL: same reasoning — it would receive the
	// organizer's api-key and secret-key with every request.
	if strings.TrimSpace(c.PayPlusAPIBaseURL) != "" {
		errs = append(errs, errors.New(
			"PAYPLUS_API_BASE_URL must not be set in production;"+
				" it redirects hosted checkout calls away from restapi.payplus.co.il"+
				" and is for tests and local development only",
		))
	}

	// 17a2. META_GRAPH_BASE_URL: same reasoning — it would receive the Meta
	// app secret and the organizations' access tokens with every request.
	if strings.TrimSpace(c.MetaGraphBaseURL) != "" {
		errs = append(errs, errors.New(
			"META_GRAPH_BASE_URL must not be set in production;"+
				" it redirects Meta Graph API calls away from graph.facebook.com"+
				" and is for tests and local development only",
		))
	}

	// 17b. BREVO_API_BASE_URL, POSTER_LLM_BASE_URL and POSTER_GEMINI_BASE_URL: a changed host would
	// receive the platform's Brevo key or the LLM key with every request. Only
	// the built-in default is accepted in production, on every role.
	for _, seam := range []struct{ name, value, def string }{
		{"BREVO_API_BASE_URL", c.BrevoAPIBaseURL, DefaultBrevoAPIBaseURL},
		{"POSTER_LLM_BASE_URL", c.PosterLLMBaseURL, DefaultPosterLLMBaseURL},
		{"TRANSLATE_LLM_BASE_URL", c.TranslateLLMBaseURL, DefaultPosterLLMBaseURL},
		{"POSTER_GEMINI_BASE_URL", c.PosterGeminiBaseURL, DefaultPosterGeminiBaseURL},
	} {
		if v := strings.TrimRight(strings.TrimSpace(seam.value), "/"); v != "" && v != seam.def {
			errs = append(errs, fmt.Errorf(
				"%s must not be changed in production (got %q, only %s is allowed);"+
					" it would send the API key to another host",
				seam.name, v, seam.def,
			))
		}
	}

	// 17c. EGRESS_ALLOW_PRIVATE_TARGETS would let a webhook callback or a
	// poster URL typed by an organization reach the platform's own network.
	if c.EgressAllowPrivateTargets {
		errs = append(errs, errors.New(
			"EGRESS_ALLOW_PRIVATE_TARGETS must not be set in production;"+
				" it lets user-supplied URLs reach private addresses"+
				" and is for tests and local development only",
		))
	}

	// 18. BREVO_WEBHOOK_TOKEN is the only thing that authenticates the
	// delivery-status webhook: a short or well-known value would let anyone
	// mark buyers' letters delivered or bounced.
	for _, tok := range []struct{ name, value string }{
		{"BREVO_WEBHOOK_TOKEN", c.BrevoWebhookToken},
		{"BREVO_WEBHOOK_TOKEN_PREVIOUS", c.BrevoWebhookTokenPrevious},
	} {
		if c.uses(capEdge) && tok.value != "" && (len(tok.value) < MinBrevoWebhookTokenLen || isKnownDevSecret(tok.value)) {
			errs = append(errs, fmt.Errorf(
				"%s must be a random value of at least %d characters in production",
				tok.name, MinBrevoWebhookTokenLen))
		}
	}

	// 19. The event-center bot cannot run without its Telegram token (bot).
	if c.uses(capEventsBot) && strings.TrimSpace(c.EventsTelegramBotToken) == "" {
		errs = append(errs, errors.New(
			"EVENTS_TELEGRAM_BOT_TOKEN is required in production for arena-bot",
		))
	}

	// 20. A Meta app id switches the Meta connection on (spec 66 section 4.5):
	// then the secret, the login configuration and a parsable token key are
	// required (api, worker), and the OAuth redirect address must be https
	// (api only: the worker never runs the login).
	if c.uses(capMeta) && c.MetaAppID != "" {
		errs = append(errs, c.validateProductionMeta()...)
	}

	// 21. The shop subscription keys (spec 73 §3.3, §8.2): optional, but a
	// value that is set must be usable (api, worker). No error carries it.
	if c.uses(capShopSubscription) {
		errs = append(errs, c.validateProductionShopSubscription()...)
	}

	return errs
}

// MinShopSubscriptionLinkKeyLen is the shortest SHOP_SUBSCRIPTION_LINK_KEY
// production accepts.
const MinShopSubscriptionLinkKeyLen = 32

// validateProductionShopSubscription checks the shop subscription keys that
// are set. No error carries a secret value.
func (c *Config) validateProductionShopSubscription() []error {
	var errs []error
	if c.ShopCardTokenEncKey != "" {
		if _, err := secretbox.ParseKeys(c.ShopCardTokenEncKey); err != nil {
			errs = append(errs, fmt.Errorf("SHOP_CARD_TOKEN_ENC_KEY is invalid: %w", err))
		}
	}
	if k := c.ShopSubscriptionLinkKey; k != "" && (len(k) < MinShopSubscriptionLinkKeyLen || isKnownDevSecret(k)) {
		errs = append(errs, fmt.Errorf("SHOP_SUBSCRIPTION_LINK_KEY must be a random value of at least %d characters in production",
			MinShopSubscriptionLinkKeyLen))
	}
	return errs
}

// validateProductionMeta checks the Meta settings once META_APP_ID is set.
// No error carries a secret value.
func (c *Config) validateProductionMeta() []error {
	var errs []error
	for _, v := range []struct{ name, value string }{
		{"META_APP_SECRET", c.MetaAppSecret},
		{"META_LOGIN_CONFIG_ID", c.MetaLoginConfigID},
		{"META_TOKEN_ENC_KEY", c.MetaTokenEncKey},
	} {
		if v.value == "" {
			errs = append(errs, fmt.Errorf("%s is required in production when META_APP_ID is set", v.name))
		}
	}
	if c.MetaTokenEncKey != "" {
		if _, err := secretbox.ParseKeys(c.MetaTokenEncKey); err != nil {
			errs = append(errs, fmt.Errorf("META_TOKEN_ENC_KEY is invalid: %w", err))
		}
	}
	if u, err := url.Parse(c.MetaOAuthRedirectURL); c.uses(capMetaLogin) && (c.MetaOAuthRedirectURL == "" || err != nil ||
		!strings.EqualFold(u.Scheme, "https") || u.Host == "") {
		errs = append(errs, fmt.Errorf(
			"META_OAUTH_REDIRECT_URL must be an https:// address in production when META_APP_ID is set (got %q)",
			c.MetaOAuthRedirectURL,
		))
	}
	return errs
}

// DefaultMetaGraphVersion is the Graph API version used when
// META_GRAPH_VERSION is unset.
const DefaultMetaGraphVersion = "v25.0"

// DefaultMetaDataDeletionStatusURL is the data-deletion status page used when
// META_DATA_DELETION_STATUS_URL is unset.
const DefaultMetaDataDeletionStatusURL = "https://arenasoldout.com/legal/data-deletion"

var metaGraphVersionPattern = regexp.MustCompile(`^v\d+\.\d+$`)

// MetaEnabled reports whether the Meta connection is switched on: the app id,
// the app secret, the login configuration id and the token key are all set
// and the key parses. Without any of them the feature is off and no token is
// ever stored.
func (c *Config) MetaEnabled() bool {
	if c == nil || c.MetaAppID == "" || c.MetaAppSecret == "" || c.MetaLoginConfigID == "" || c.MetaTokenEncKey == "" {
		return false
	}
	_, err := secretbox.ParseKeys(c.MetaTokenEncKey)
	return err == nil
}

// validateProductionJWT checks that JWT_SIGNING_SECRET is present, long enough
// and not a well-known development placeholder.
func (c *Config) validateProductionJWT() []error {
	secret := strings.TrimSpace(c.JWTSecretStub)
	switch {
	case secret == "":
		return []error{errors.New(
			"JWT_SIGNING_SECRET is required in production (APP_ENV=production)",
		)}
	case len(secret) < minJWTSecretLen:
		return []error{fmt.Errorf(
			"JWT_SIGNING_SECRET is too short for production: must be at least %d bytes, got %d",
			minJWTSecretLen, len(secret),
		)}
	case isKnownDevSecret(secret):
		return []error{errors.New(
			"JWT_SIGNING_SECRET is a known development placeholder and must not be used in production",
		)}
	}
	return nil
}

// DefaultBrevoAPIBaseURL and DefaultPosterLLMBaseURL are the only
// BREVO_API_BASE_URL and POSTER_LLM_BASE_URL production accepts.
const (
	DefaultBrevoAPIBaseURL  = "https://api.brevo.com"
	DefaultPosterLLMBaseURL = "https://api.anthropic.com"
)

// Poster-reading providers (POSTER_LLM_PROVIDER, POSTER_LLM_FALLBACK_PROVIDER)
// and the Gemini defaults. DefaultPosterGeminiBaseURL is the only
// POSTER_GEMINI_BASE_URL production accepts.
const (
	PosterProviderAnthropic    = "anthropic"
	PosterProviderGemini       = "gemini"
	DefaultPosterGeminiModel   = "gemini-3.8-flash"
	DefaultPosterGeminiBaseURL = "https://generativelanguage.googleapis.com"
)

// validPosterProvider reports whether v names a poster provider; an empty
// value is valid only when allowEmpty (the fallback may be unset).
func validPosterProvider(v string, allowEmpty bool) bool {
	switch v {
	case PosterProviderAnthropic, PosterProviderGemini:
		return true
	case "":
		return allowEmpty
	}
	return false
}

// ValidTelegramMiniappSecretKey reports whether v is a derived Mini App key:
// exactly 32 bytes written as 64 hexadecimal characters.
func ValidTelegramMiniappSecretKey(v string) bool {
	if len(v) != 64 {
		return false
	}
	_, err := hex.DecodeString(v)
	return err == nil
}

// MinBrevoWebhookTokenLen is the shortest BREVO_WEBHOOK_TOKEN production
// accepts.
const MinBrevoWebhookTokenLen = 32

// Warnings returns non-fatal configuration warnings. Unlike Validate errors,
// warnings do not prevent the process from starting but indicate suboptimal or
// potentially insecure settings that should be investigated. The caller should
// log each returned warning at warn level on startup.
func (c *Config) Warnings() []string {
	var w []string

	// Warn when OTEL is configured with insecure transport to a non-localhost
	// endpoint. OTEL_EXPORTER_OTLP_INSECURE=true sends traces/metrics over
	// plaintext gRPC, which is acceptable for localhost collectors (e.g. a
	// Jaeger sidecar) but leaks telemetry in transit when the collector is
	// remote.
	if c.OTLPEndpoint != "" && c.OTELInsecure {
		// Extract the host part (strip optional :port suffix).
		host := c.OTLPEndpoint
		if idx := strings.LastIndex(host, ":"); idx >= 0 {
			host = host[:idx]
		}
		// Strip brackets from IPv6 literals (e.g. [::1]).
		host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
		isLocal := host == "localhost" || host == "127.0.0.1" || host == "::1"
		if !isLocal {
			w = append(w, fmt.Sprintf(
				"OTEL_EXPORTER_OTLP_INSECURE=true with non-localhost endpoint %q: "+
					"telemetry is transmitted over plaintext gRPC; set "+
					"OTEL_EXPORTER_OTLP_INSECURE=false or use a localhost/sidecar "+
					"collector to avoid leaking traces in transit",
				c.OTLPEndpoint,
			))
		}
	}

	if c.AppEnv == EnvProduction && c.uses(capEdge) && c.BrevoWebhookToken == "" {
		w = append(w, "BREVO_WEBHOOK_TOKEN is empty: the Brevo delivery-status webhook is not mounted,"+
			" so organizers see buyer letters only as sent (docs/ops/brevo_delivery_status_webhook_ru.md)")
	}

	if c.appEnvUnset && c.Role != "" && c.Role != RoleAll {
		w = append(w, fmt.Sprintf(
			"APP_ENV is not set: %s runs as development, so production checks are OFF"+
				" and ENABLE_DEV_AUTH defaults to true; set APP_ENV on every container",
			c.Role.Binary(),
		))
	}

	if c.uses(capVenueGen) {
		if msg := c.VenueGenHalfConfigured(); msg != "" {
			w = append(w, msg)
		}
	}

	w = append(w, c.unusedSecretWarnings()...)

	return w
}

// VenueGenHalfConfigured returns a warning text when exactly one of
// VENUE_GEN_URL and VENUE_GEN_TOKEN is set (the hall plan generator is then
// silently off), and "" when both or neither is set. It names the missing
// variable and never the token. It is not a start error: an operator may set
// the pair in two steps.
func (c *Config) VenueGenHalfConfigured() string {
	switch {
	case c.VenueGenURL != "" && c.VenueGenToken == "":
		return "VENUE_GEN_TOKEN is not set while VENUE_GEN_URL is: the hall plan generator is OFF, every plan intake goes to an administrator"
	case c.VenueGenURL == "" && c.VenueGenToken != "":
		return "VENUE_GEN_URL is not set while VENUE_GEN_TOKEN is: the hall plan generator is OFF, every plan intake goes to an administrator"
	}
	return ""
}

// isKnownDevSecret returns true when s matches a well-known development
// placeholder that must never be used in production.
func isKnownDevSecret(s string) bool {
	known := []string{
		"dev-only-do-not-use-in-prod",
		"dev-secret",
		"secret",
		"changeme",
		"password",
		"insecure",
	}
	lower := strings.ToLower(strings.TrimSpace(s))
	for _, k := range known {
		if lower == k {
			return true
		}
	}
	return false
}

// extractSSLMode parses the sslmode query parameter from a PostgreSQL DSN.
// Handles both URL form (postgres://…?sslmode=X) and key-value form
// (host=… sslmode=X …). Returns "" when sslmode is not explicitly present.
func extractSSLMode(dsn string) string {
	dsn = strings.TrimSpace(dsn)
	lower := strings.ToLower(dsn)

	// URL form: locate the query string and scan key=value pairs.
	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		qIdx := strings.IndexByte(lower, '?')
		if qIdx < 0 {
			return "" // no query string — sslmode absent
		}
		query := lower[qIdx+1:]
		for query != "" {
			var param string
			if sep := strings.IndexByte(query, '&'); sep >= 0 {
				param, query = query[:sep], query[sep+1:]
			} else {
				param, query = query, ""
			}
			if strings.HasPrefix(param, "sslmode=") {
				return param[len("sslmode="):]
			}
		}
		return "" // sslmode absent from query string
	}

	// Key-value form: space-separated key=value tokens.
	for _, field := range strings.Fields(lower) {
		if strings.HasPrefix(field, "sslmode=") {
			return field[len("sslmode="):]
		}
	}
	return "" // sslmode absent
}

// productionDBTLSSafe reports whether the DATABASE_URL explicitly specifies a
// production-safe TLS mode: require, verify-ca, or verify-full.
//
// Absent sslmode and the modes prefer, disable, and allow are all rejected
// because they allow plaintext fallback (pgx defaults to prefer when sslmode is
// absent, which negotiates encryption but does not require it). Only the three
// modes above mandate an encrypted connection with server certificate
// verification and are therefore accepted in production.
func productionDBTLSSafe(dsn string) bool {
	switch extractSSLMode(dsn) {
	case "require", "verify-ca", "verify-full":
		return true
	default:
		return false
	}
}

// privateDBPlaintextAllowed permits a narrowly-scoped production exception for
// a PostgreSQL instance reachable only within a private container network.
func (c Config) privateDBPlaintextAllowed() bool {
	return c.AllowPrivateDBPlaintext && privateDatabaseHost(c.DatabaseURL)
}

func privateDatabaseHost(dsn string) bool {
	host := databaseHost(dsn)
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	// Docker Compose service names are single labels (for example "postgres").
	// A dotted hostname is rejected because its network location cannot be
	// established safely during config validation.
	return !strings.Contains(host, ".")
}

func databaseHost(dsn string) string {
	dsn = strings.TrimSpace(dsn)
	lower := strings.ToLower(dsn)
	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return ""
		}
		return u.Hostname()
	}
	for _, field := range strings.Fields(dsn) {
		if strings.HasPrefix(strings.ToLower(field), "host=") {
			return strings.Trim(field[len("host="):], "'\"")
		}
	}
	return ""
}

// -----------------------------------------------------------------------------
// helpers
// -----------------------------------------------------------------------------

func getenv(key, def string) string {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func getenvInt64(key string, def int64) (int64, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("config: %s must be an integer (got %q): %w", key, v, err)
	}
	return n, nil
}

func getenvInt32(key string, def int32) (int32, error) {
	n, err := getenvInt64(key, int64(def))
	if err != nil {
		return 0, err
	}
	if n > int64(int32(^uint32(0)>>1)) || n < int64(-int32(^uint32(0)>>1)-1) {
		return 0, fmt.Errorf("config: %s out of int32 range", key)
	}
	return int32(n), nil
}

func getenvInt(key string, def int) (int, error) {
	n, err := getenvInt64(key, int64(def))
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

func getenvBool(key string, def bool) (bool, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return false, fmt.Errorf("config: %s must be bool (got %q): %w", key, v, err)
	}
	return b, nil
}

// getenvDuration parses a duration value. If secondsFallback is true, a bare
// numeric string is interpreted as seconds (used by *_SECONDS variables).
func getenvDuration(key string, def time.Duration, secondsFallback bool) (time.Duration, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def, nil
	}
	v = strings.TrimSpace(v)
	if secondsFallback {
		if n, err := strconv.Atoi(v); err == nil {
			return time.Duration(n) * time.Second, nil
		}
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("config: %s must be a duration (e.g. 30s, 5m) (got %q): %w", key, v, err)
	}
	return d, nil
}

func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func contains(haystack []string, needle string) bool {
	needle = strings.ToLower(strings.TrimSpace(needle))
	for _, s := range haystack {
		if strings.ToLower(strings.TrimSpace(s)) == needle {
			return true
		}
	}
	return false
}

func looksLikePostgresDSN(s string) bool {
	s = strings.TrimSpace(strings.ToLower(s))
	return strings.HasPrefix(s, "postgres://") || strings.HasPrefix(s, "postgresql://")
}

// redactDSN strips credentials from a DSN before placing it in error messages
// or log output. Best-effort: if parsing fails we return a generic placeholder.
func redactDSN(dsn string) string {
	idx := strings.Index(dsn, "://")
	if idx < 0 {
		return "<dsn>"
	}
	scheme := dsn[:idx+3]
	rest := dsn[idx+3:]
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		return scheme + "***@" + rest[at+1:]
	}
	return scheme + rest
}

// redactURL strips credentials from a generic URL (e.g. Redis DSN).
func redactURL(u string) string {
	if u == "" {
		return ""
	}
	return redactDSN(u)
}

// ContactFormSecret is the Turnstile secret of the hosted page's contact
// form: its own, else the onboarding one.
func (c *Config) ContactFormSecret() string {
	if c == nil {
		return ""
	}
	if s := strings.TrimSpace(c.ContactFormTurnstileSecret); s != "" {
		return s
	}
	return strings.TrimSpace(c.OnboardingTurnstileSecret)
}

// ContactFormReady reports whether the hosted page may offer its "Write to
// the organizer" form: outside production always (the captcha is optional
// there), in production only with both a Turnstile secret and a site key.
// arena-api decides the page's form with it and arena-worker decides with it
// whether a letter may link the form, so BOTH services need the two keys: a
// worker without them only drops the link, the reverse prints a link to a
// page with no form.
func (c *Config) ContactFormReady() bool {
	if c == nil || !c.IsProduction() {
		return true
	}
	return c.ContactFormSecret() != "" && strings.TrimSpace(c.ContactFormTurnstileSiteKey) != ""
}
