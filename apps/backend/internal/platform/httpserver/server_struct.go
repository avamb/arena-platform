package httpserver

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/email"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/analytics"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/apikeys"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/clock"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hbil24"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcatalog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hgo"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/idempotency"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mediastore"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/observability"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/outbox"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/permissions"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/promoattempts"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ratelimit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/redissession"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesfunnel"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/textformat"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/venueplan"
)

// Server is the long-lived HTTP listener that hosts the arena-api.
//
// All wired-in dependencies are nilable at construction time so tests can
// build a Server with only the pieces they need (e.g. a fake DB or a
// disabled auth stub). The route mounts guard against missing dependencies
// rather than panicking at startup. See wire.go for the Options/New
// constructor and mount_*.go for the per-domain route registration.
type Server struct {
	// Core lifecycle / cross-cutting wiring.
	cfg          *config.Config
	logger       *slog.Logger
	router       chi.Router
	srv          *http.Server
	probes       []ReadinessProbe
	pool         PoolDB
	stub         *auth.StubProvider
	verifier     auth.Provider
	audit        audit.Writer
	idem         idempotency.Store
	metrics      http.Handler
	typedMetrics *observability.Metrics
	outboxWriter outbox.Writer
	perms        permissions.Checker
	clk          clock.Clock

	// apiKeyStore backs organization API-key authentication (spec §13.1,
	// feature #513). Nil in unit tests that do not exercise service actors;
	// authenticateAPIKey then answers 401 for every `ak_…` bearer.
	apiKeyStore apikeys.Store
	// apiKeyRL enforces APIKeyRateLimit requests per APIKeyRateWindow keyed
	// by api_key.id. Nil disables the limit (tests only).
	apiKeyRL ratelimit.Limiter

	// Per-domain sqlc Queries handles. All are nilable; the corresponding
	// route mounts guard against missing handles. See mount_*.go.
	siQueries      *gen.Queries
	geoQueries     *gen.Queries
	orgQueries     *gen.Queries
	channelQueries *gen.Queries
	// customerQueries backs the customer read surface (feature #482, spec
	// §12.3). It serves customers.sql / orders.sql / reservations.sql methods
	// alike since they are all defined on the same *gen.Queries type.
	customerQueries      *gen.Queries
	paymentConfigQueries *gen.Queries
	bankAccountQueries   *gen.Queries
	// apiKeyQueries backs the /v1/organizations/{org_id}/api-keys CRUD
	// surface (feature #514, spec §13.1). Distinct from apiKeyStore above:
	// that field is the narrow 3-method Store used only for authentication.
	apiKeyQueries         *gen.Queries
	membershipQueries     *gen.Queries
	venueQueries          *gen.Queries
	feedTokenQueries      *gen.Queries
	eventQueries          *gen.Queries
	publicationQueries    *gen.Queries
	publicFeedQueries     *gen.Queries
	publicFeedRL          *publicFeedRateLimiter
	funnelDedupe          salesfunnel.Deduper // duplicate filter of POST /v1/public/funnel, one per process
	shopFunnelDedupe      salesfunnel.Deduper // the same for POST /v1/public/shop/{org_slug}/funnel
	holdPricedHook        func(uuid.UUID)     // tests only: runs between the pricing and the confirmation of a hold checkout
	shortLinks            *hgo.Handler        // GET /go/{code}, one per process (mount_go.go)
	analytics             *analytics.Writer   // product analytics buffer, one per process, built on first use (mount_analytics.go)
	analyticsMu           sync.Mutex          // guards analytics and analyticsClosed
	analyticsClosed       bool
	scannerHub            *scannerapp.Hub        // hint sockets of the scanner app, one per process (mount_scanner_ws.go)
	brevoWebhookRL        *publicFeedRateLimiter // per-IP limit of the Brevo delivery-status webhook
	sessionQueries        *gen.Queries
	gdprQueries           *gen.Queries
	tierQueries           *gen.Queries
	inventoryQueries      *gen.Queries
	reservationQueries    *gen.Queries
	promoQueries          *gen.Queries
	pricingRules          PricingRules
	checkoutQueries       *gen.Queries
	paymentIntentQueries  *gen.Queries
	ticketQueries         *gen.Queries
	credentialQueries     *gen.Queries
	funnelQueries         *gen.Queries
	refundQueries         *gen.Queries
	barcodeQueries        *gen.Queries
	reportQueries         *gen.Queries
	billingQueries        *gen.Queries
	deliveryJobQueries    *gen.Queries
	workerPool            *pgxpool.Pool
	emailSender           email.Sender
	stripeConnect         stripeConnectHelper
	stripeBilling         stripeBillingHelper
	sessionStore          redissession.Store
	maxConcurrentSessions int
	superadminQueries     *gen.Queries
	allocationQueries     *gen.Queries
	complimentaryQueries  *gen.Queries
	barcodeBatchQueries   *gen.Queries
	webhookSubQueries     *gen.Queries
	reconciliationQueries *gen.Queries
	networkQueries        *gen.Queries
	// seatingQueries backs the seating-plan CRUD + versions + fork surface
	// (feature #304, Wave SEAT-A3). Nil when neither PgxPool nor an
	// explicit override is supplied; the mount self-gates on nil.
	seatingQueries *gen.Queries
	meQueries      meQuerier
	media          *mediastore.Repo
	// customerImportQueries backs the /v1/admin/customer-imports CRUD +
	// dry-run/apply surface (feature #520, W1-C7b, spec §12.4). Nil when
	// neither PgxPool nor an explicit override is supplied; the mount
	// self-gates on nil.
	customerImportQueries *gen.Queries
	// pgxPool is the raw *pgxpool.Pool used by features that need direct
	// pool access beyond the PoolDB interface (e.g. macs export, AB-50b).
	// Wired from Options.PgxPool in wire.go.
	pgxPool *pgxpool.Pool
	// promoAttempts journals promo-code checks (promo_code_attempts); built on
	// first use by promoAttemptRecorder.
	promoAttempts     *promoattempts.Recorder
	promoAttemptsOnce sync.Once
	// checkoutStartIdem is the Idempotency-Key middleware of the widget's
	// checkout/start (П-19), built once on first use by
	// checkoutStartIdempotency: its singleflight group must outlive the
	// per-request hfeed.Handler.
	checkoutStartIdem     func(http.Handler) http.Handler
	checkoutStartIdemOnce sync.Once
	// stepUpSessionCheck replaces the database lookup of requireWebStepUp
	// ("is this sign-in still live?") in unit tests; nil in production.
	stepUpSessionCheck func(ctx context.Context, sessionID, userID uuid.UUID) (bool, error)

	// bundle is the platform i18n bundle used by the Bil24 compat gateway
	// (feature #478, W1-A3b) to localize bil24.* description keys per
	// request. Wired from Options.Bundle in wire.go; may be nil in unit
	// tests, in which case the gateway falls back to English descriptions
	// (bil24compat.LocalizeDescription nil-safe).
	bundle *i18n.Bundle

	// Dev / test toggles.
	faultInjectOutboxAfterAudit bool
	slowDelay                   time.Duration
	debugRoutesEnabled          bool
	debugSlowDelay              time.Duration
	bil24Enabled                bool
	// bil24RequireToken mirrors BIL24_REQUIRE_TOKEN (feature #381, PR2-25).
	// When true, bil24Handler() calls WithRequireToken(true) so every
	// state-mutating Bil24 command (RESERVATION, UN_RESERVE) validates the
	// fid/token credential pair against the channel's gateway_token_hash.
	// Defaults to false at the struct level but wired to true in production
	// via Options.Bil24RequireToken (config default: true).
	bil24RequireToken bool
	// bil24TokenCache is the gateway token verification cache (perf fix, see
	// hbil24/token_cache.go), built once from BIL24_TOKEN_CACHE_TTL and shared
	// by every per-request hbil24.Handler. nil in bare test Servers.
	bil24TokenCache *hbil24.TokenCache
	// stripeAPIBaseURL overrides the Stripe REST endpoint used when starting
	// a widget purchase's hosted Checkout Session (Options.StripeAPIBaseURL).
	// Empty means the real api.stripe.com; integration tests point it at a
	// stub server.
	stripeAPIBaseURL string
	// flittAPIBaseURL overrides pay.flitt.com/api. Tests set it directly after New;
	// in a deployed process FLITT_API_BASE_URL (cfg.FlittAPIBaseURL) is the seam.
	flittAPIBaseURL string
	// allpayAPIBaseURL overrides allpay.to/app the same way; in a deployed
	// process ALLPAY_API_BASE_URL (cfg.AllPayAPIBaseURL) is the seam.
	allpayAPIBaseURL string
	// payplusAPIBaseURL overrides both PayPlus hosts the same way; in a
	// deployed process PAYPLUS_API_BASE_URL (cfg.PayPlusAPIBaseURL) is the seam.
	payplusAPIBaseURL string
	// exportMaxRows lowers the CSV exports' row cap (hexport.DefaultMaxRows)
	// when positive. Tests set it directly after New to reach the 413 path.
	exportMaxRows int64
	// posterReader reads posters for POST .../media/{id}/poster-facts: the
	// Options.PosterReader stub, else the Anthropic reader built from
	// POSTER_LLM_API_KEY, else nil (the route answers 503). See poster_facts_shims.go.
	posterReader PosterReader
	// venuePlanNotifier hears of hall plan intakes (nil = nobody); set with
	// SetVenuePlanNotifier, see mount_venue_plan.go.
	venuePlanNotifier venueplan.Notifier
	// textFormatter formats texts for POST .../texts/format: the Anthropic client
	// built from the poster key, else nil (the route answers the plain
	// conversion). Set when the route is mounted, see text_format_shims.go.
	textFormatter textformat.Formatter
	// emailNoteTestQ caps the test letters of an event's own letter text per
	// organization (EC-31). Built on first use: per-process state cannot live
	// on the per-request catalog Handler. See event_email_note_shims.go.
	emailNoteTestOnce sync.Once
	emailNoteTestQ    hcatalog.EmailNoteTestQuota
}
