package httpserver

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/email"
	httpadapter "github.com/abhteam/arena_new/apps/backend/internal/adapters/http"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/apikeys"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/clock"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hbil24"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/idempotency"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mediastore"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/observability"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/outbox"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/permissions"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/redissession"
)

// Options bundles the dependencies that New requires. Using a struct rather
// than positional parameters keeps the constructor stable as more boundaries
// are bolted on by later features (PermissionBoundary, OutboxDispatcher, …).
//
// Most *Queries fields are optional: when nil and PgxPool is non-nil, the
// constructor calls gen.New(PgxPool). Tests may inject gen.New(nil) to mount
// routes without a real database (the route mounts guard against pool-less
// writes).
type Options struct {
	Config *config.Config
	Logger *slog.Logger

	// DB is the legacy Pinger contract used by /readyz. When non-nil it
	// is wrapped as a "database" ReadinessProbe and prepended to Probes.
	DB     Pinger
	Probes []ReadinessProbe

	Pool PoolDB
	Auth *auth.StubProvider
	// Verifier is the production JWT verifier. When non-nil it is used by the
	// auth middleware on all protected routes instead of (or in addition to)
	// the StubProvider. In production main.go passes auth.NewJWTVerifier here;
	// tests that only supply Auth will fall back to the stub as verifier.
	Verifier auth.Provider
	Audit    audit.Writer
	Idem     idempotency.Store
	PgxPool  *pgxpool.Pool

	// APIKeyStore backs organization API-key authentication (spec §13.1,
	// feature #513). When nil and PgxPool is non-nil the constructor builds a
	// gen.Queries-backed store; when both are nil every `Bearer ak_…` request
	// is rejected with 401.
	APIKeyStore apikeys.Store

	MetricsHandler http.Handler
	Metrics        *observability.Metrics

	FaultInjectOutboxAfterAudit bool
	SlowDelay                   time.Duration
	DebugRoutesEnabled          bool
	DebugSlowDelay              time.Duration
	// Bil24CompatEnabled mounts /compat/bil24/* when true. Corresponds to env
	// var BIL24_COMPAT_ENABLED=true (feature #157). MUST remain false in
	// production deployments unless explicitly required for a migration window.
	Bil24CompatEnabled bool
	// Bil24RequireToken enforces fid/token credential validation (bcrypt check
	// against gateway_token_hash in sales_channel settings JSONB) for all
	// state-mutating Bil24 commands (RESERVATION, UN_RESERVE). Corresponds to
	// env var BIL24_REQUIRE_TOKEN (config default: true). Feature #381, PR2-25.
	// NEVER set this to false in production — an uncredentialled gateway allows
	// unauthenticated inventory mutation.
	Bil24RequireToken bool
	// Bil24TokenCacheTTL is how long a successful gateway token verification is
	// cached (hbil24/token_cache.go, env BIL24_TOKEN_CACHE_TTL; zero = 5 minutes).
	Bil24TokenCacheTTL time.Duration

	// StripeAPIBaseURL overrides the Stripe REST endpoint of a widget purchase's
	// hosted Checkout Session (empty = api.stripe.com). Tests point it at a stub:
	// the adapter is built per request from each organizer's OWN secret key.
	StripeAPIBaseURL string
	// PosterReader reads a poster for POST .../media/{id}/poster-facts. Nil =
	// built from POSTER_LLM_API_KEY (none: the route answers 503). Tests inject a stub.
	PosterReader PosterReader

	// Per-domain sqlc *Queries. See struct docs above.
	SuperadminQueries     *gen.Queries
	AllocationQueries     *gen.Queries
	ComplimentaryQueries  *gen.Queries
	BarcodeBatchQueries   *gen.Queries
	WebhookSubQueries     *gen.Queries
	ReconciliationQueries *gen.Queries
	NetworkQueries        *gen.Queries
	// SeatingQueries backs the /v1/venues/{venue_id}/seating-plans and
	// /v1/seating-plans/{id}[/versions[/{n}]|/fork] CRUD surface (feature
	// #304, Wave SEAT-A3). When nil and PgxPool is non-nil the constructor
	// falls back to gen.New(PgxPool).
	SeatingQueries *gen.Queries
	// MeQueries overrides the meQuerier used by the GET /v1/me handler
	// (feature #211). When nil and PgxPool is non-nil, the constructor
	// builds a default backed by gen.New(PgxPool). Tests inject a fake to
	// exercise role-specific response shaping without a live database.
	MeQueries      meQuerier
	GeoQueries     *gen.Queries
	OrgQueries     *gen.Queries
	ChannelQueries *gen.Queries
	// CustomerQueries backs the /v1/organizations/{org_id}/customers read
	// surface (feature #482, spec §12.3). When nil and PgxPool is non-nil the
	// constructor falls back to gen.New(PgxPool).
	CustomerQueries *gen.Queries
	// PaymentConfigQueries backs the /v1/organizations/{org_id}/payment-configs
	// CRUD surface (feature #237). When nil and PgxPool is non-nil, the
	// constructor falls back to gen.New(PgxPool).
	PaymentConfigQueries *gen.Queries
	// BankAccountQueries backs the /v1/organizations/{org_id}/bank-accounts
	// CRUD surface (feature #255). When nil and PgxPool is non-nil, the
	// constructor falls back to gen.New(PgxPool).
	BankAccountQueries *gen.Queries
	// APIKeyQueries backs the /v1/organizations/{org_id}/api-keys CRUD
	// surface (feature #514, spec §13.1). Distinct from APIKeyStore above:
	// that field is the narrow 3-method Store used only for authentication.
	// When nil and PgxPool is non-nil, the constructor falls back to
	// gen.New(PgxPool).
	APIKeyQueries        *gen.Queries
	MembershipQueries    *gen.Queries
	VenueQueries         *gen.Queries
	FeedTokenQueries     *gen.Queries
	EventQueries         *gen.Queries
	PublicationQueries   *gen.Queries
	PublicFeedQueries    *gen.Queries
	SessionQueries       *gen.Queries
	GDPRQueries          *gen.Queries
	TierQueries          *gen.Queries
	InventoryQueries     *gen.Queries
	ReservationQueries   *gen.Queries
	PromoQueries         *gen.Queries
	PricingRules         PricingRules
	CheckoutQueries      *gen.Queries
	PaymentIntentQueries *gen.Queries
	TicketQueries        *gen.Queries
	CredentialQueries    *gen.Queries
	FunnelQueries        *gen.Queries
	RefundQueries        *gen.Queries
	BarcodeQueries       *gen.Queries
	ReportQueries        *gen.Queries
	BillingQueries       *gen.Queries
	DeliveryJobQueries   *gen.Queries
	WorkerPool           *pgxpool.Pool
	EmailSender          email.Sender

	Bundle, GatewayBundle *i18n.Bundle // GatewayBundle: gateway only, see gateway_bundle.go
	Outbox                outbox.Writer
	Permissions           permissions.Checker
	Clock                 clock.Clock

	StripeConnect                stripeConnectHelper
	StripeBilling                stripeBillingHelper
	SessionStore                 redissession.Store
	MaxConcurrentSessionsPerUser int

	// Media is the optional mediastore.Repo backing the /v1/media endpoints
	// (feature #286). When nil the routes return 503 storage_unavailable;
	// production deployments configure MEDIA_BACKEND so this is non-nil.
	Media *mediastore.Repo

	// CustomerImportQueries backs the /v1/admin/customer-imports surface
	// (feature #520, W1-C7b, spec §12.4). When nil and PgxPool is non-nil,
	// the constructor falls back to gen.New(PgxPool).
	CustomerImportQueries *gen.Queries
}

// pickQueries returns the explicitly-injected *gen.Queries, or one constructed
// from pool when the inject value is nil and pool is non-nil. Returns nil when
// both are absent — the corresponding route mount must guard against that.
func pickQueries(inject *gen.Queries, pool *pgxpool.Pool) *gen.Queries {
	if inject != nil {
		return inject
	}
	if pool != nil {
		return gen.New(pool)
	}
	return nil
}

// New constructs (but does not start) the HTTP server.
func New(opts Options) *Server {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	// The adapter router applies the canonical middleware chain to every listener.
	r := httpadapter.NewRouter(httpadapter.Deps{
		Logger:             logger,
		RequestTimeout:     opts.Config.RequestTimeout,
		BodyLimitBytes:     opts.Config.BodyLimitBytes,
		BodyLimitOverride:  uploadBodyLimit(opts.Config.MediaUploadMaxBytes),
		Metrics:            opts.Metrics,
		AppEnv:             string(opts.Config.AppEnv),
		CORSAllowedOrigins: opts.Config.CORSAllowedOrigins,
		TrustedProxyCount:  opts.Config.TrustedProxyCount,
	})

	// Wire locale middleware when a Bundle is provided.
	if opts.Bundle != nil {
		defaultLocale := ""
		var supported []string
		if opts.Config != nil {
			defaultLocale = opts.Config.DefaultLocale
			supported = opts.Config.ActiveLocales
		}
		r.Use(i18n.LocaleMiddleware(opts.Bundle, defaultLocale, supported))
	}

	r.Use(clientChannelMiddleware)            // X-Client-Channel -> audit metadata.via
	r.Use(refuseDeviceTokenOutsideScannerApp) // a device token is a 404 outside /v1/scanner-app/
	// Lazily construct PG-backed audit + idempotency + outbox stores when
	// the caller didn't supply concrete implementations.
	auditWriter := opts.Audit
	if auditWriter == nil && opts.PgxPool != nil {
		auditWriter = audit.NewPGWriter(opts.PgxPool)
	}
	auditWriter = decorateAuditWriter(auditWriter)
	idemStore := opts.Idem
	if idemStore == nil && opts.PgxPool != nil {
		idemStore = idempotency.NewPGStore(opts.PgxPool)
	}
	outboxWriter := opts.Outbox
	if outboxWriter == nil && opts.PgxPool != nil {
		// outbox_events, not the legacy `outbox` table: every dispatcher
		// (PGOutboxEventStore, macs, bil24wire, arena-worker) polls
		// outbox_events, so events appended to `outbox` are never delivered.
		outboxWriter = outbox.NewPGEventsWriter(opts.PgxPool)
	}

	// Permissions: DB-backed when a pool is available, AllowAll otherwise.
	permsChecker := opts.Permissions
	if permsChecker == nil && opts.PgxPool != nil {
		permsChecker = permissions.NewDBChecker(gen.New(opts.PgxPool))
	} else if permsChecker == nil {
		permsChecker = permissions.AllowAll()
	}

	clk := opts.Clock
	if clk == nil {
		clk = clock.New()
	}

	// Organization API keys (spec §13.1, feature #513): the store is DB-backed
	// whenever a pool is available; the limiter is always present so the
	// 600/min budget cannot be silently lost by a wiring omission.
	apiKeyStore := opts.APIKeyStore
	if apiKeyStore == nil && opts.PgxPool != nil {
		apiKeyStore = apikeys.NewStoreFromQueries(gen.New(opts.PgxPool))
	}
	apiKeyRL := newAPIKeyRateLimiter()

	// sqlc Queries for /v1/server-info.
	var siQueries *gen.Queries
	if opts.PgxPool != nil {
		siQueries = gen.New(opts.PgxPool)
	}

	// Extend the permission checker with membership-derived role resolution
	// (feature #120 step 3) when a pool is available.
	if dbChecker, ok := permsChecker.(*permissions.DBChecker); ok && opts.PgxPool != nil {
		permsChecker = dbChecker.WithMembershipQuerier(gen.New(opts.PgxPool))
	}

	// Assemble the readiness probe list.
	probes := make([]ReadinessProbe, 0, 1+len(opts.Probes))
	if opts.DB != nil {
		probes = append(probes, &pingerProbe{name: "database", p: opts.DB})
	}
	probes = append(probes, opts.Probes...)

	s := &Server{
		cfg:          opts.Config,
		logger:       logger,
		router:       r,
		probes:       probes,
		pool:         opts.Pool,
		stub:         opts.Auth,
		verifier:     opts.Verifier,
		audit:        auditWriter,
		idem:         idemStore,
		metrics:      opts.MetricsHandler,
		typedMetrics: opts.Metrics,
		outboxWriter: outboxWriter,
		perms:        permsChecker,
		clk:          clk,
		apiKeyStore:  apiKeyStore,
		apiKeyRL:     apiKeyRL,
		siQueries:    siQueries,

		faultInjectOutboxAfterAudit: opts.FaultInjectOutboxAfterAudit,
		slowDelay:                   opts.SlowDelay,
		debugRoutesEnabled:          opts.DebugRoutesEnabled,
		debugSlowDelay:              opts.DebugSlowDelay,
		bil24Enabled:                opts.Bil24CompatEnabled,
		bil24RequireToken:           opts.Bil24RequireToken,
		stripeAPIBaseURL:            opts.StripeAPIBaseURL,
		posterReader:                resolvePosterReader(opts),
		bil24TokenCache:             hbil24.NewTokenCache(opts.Bil24TokenCacheTTL),

		geoQueries:            pickQueries(opts.GeoQueries, opts.PgxPool),
		orgQueries:            pickQueries(opts.OrgQueries, opts.PgxPool),
		channelQueries:        pickQueries(opts.ChannelQueries, opts.PgxPool),
		customerQueries:       pickQueries(opts.CustomerQueries, opts.PgxPool),
		paymentConfigQueries:  pickQueries(opts.PaymentConfigQueries, opts.PgxPool),
		bankAccountQueries:    pickQueries(opts.BankAccountQueries, opts.PgxPool),
		apiKeyQueries:         pickQueries(opts.APIKeyQueries, opts.PgxPool),
		membershipQueries:     pickQueries(opts.MembershipQueries, opts.PgxPool),
		venueQueries:          pickQueries(opts.VenueQueries, opts.PgxPool),
		feedTokenQueries:      pickQueries(opts.FeedTokenQueries, opts.PgxPool),
		eventQueries:          pickQueries(opts.EventQueries, opts.PgxPool),
		publicationQueries:    pickQueries(opts.PublicationQueries, opts.PgxPool),
		publicFeedQueries:     pickQueries(opts.PublicFeedQueries, opts.PgxPool),
		publicFeedRL:          newPublicFeedRateLimiterFromConfig(opts.Config),
		sessionQueries:        pickQueries(opts.SessionQueries, opts.PgxPool),
		gdprQueries:           pickQueries(opts.GDPRQueries, opts.PgxPool),
		tierQueries:           pickQueries(opts.TierQueries, opts.PgxPool),
		inventoryQueries:      pickQueries(opts.InventoryQueries, opts.PgxPool),
		reservationQueries:    pickQueries(opts.ReservationQueries, opts.PgxPool),
		promoQueries:          pickQueries(opts.PromoQueries, opts.PgxPool),
		pricingRules:          opts.PricingRules,
		checkoutQueries:       pickQueries(opts.CheckoutQueries, opts.PgxPool),
		paymentIntentQueries:  pickQueries(opts.PaymentIntentQueries, opts.PgxPool),
		ticketQueries:         pickQueries(opts.TicketQueries, opts.PgxPool),
		credentialQueries:     pickQueries(opts.CredentialQueries, opts.PgxPool),
		funnelQueries:         pickQueries(opts.FunnelQueries, opts.PgxPool),
		refundQueries:         pickQueries(opts.RefundQueries, opts.PgxPool),
		barcodeQueries:        pickQueries(opts.BarcodeQueries, opts.PgxPool),
		deliveryJobQueries:    pickQueries(opts.DeliveryJobQueries, opts.PgxPool),
		reportQueries:         pickQueries(opts.ReportQueries, opts.PgxPool),
		billingQueries:        pickQueries(opts.BillingQueries, opts.PgxPool),
		workerPool:            pickWorkerPool(opts.WorkerPool, opts.PgxPool),
		emailSender:           opts.EmailSender,
		stripeConnect:         opts.StripeConnect,
		stripeBilling:         opts.StripeBilling,
		sessionStore:          opts.SessionStore,
		maxConcurrentSessions: opts.MaxConcurrentSessionsPerUser,
		superadminQueries:     pickQueries(opts.SuperadminQueries, opts.PgxPool),
		allocationQueries:     pickQueries(opts.AllocationQueries, opts.PgxPool),
		complimentaryQueries:  pickQueries(opts.ComplimentaryQueries, opts.PgxPool),
		barcodeBatchQueries:   pickQueries(opts.BarcodeBatchQueries, opts.PgxPool),
		webhookSubQueries:     pickQueries(opts.WebhookSubQueries, opts.PgxPool),
		reconciliationQueries: pickQueries(opts.ReconciliationQueries, opts.PgxPool),
		networkQueries:        pickQueries(opts.NetworkQueries, opts.PgxPool),
		seatingQueries:        pickQueries(opts.SeatingQueries, opts.PgxPool),
		customerImportQueries: pickQueries(opts.CustomerImportQueries, opts.PgxPool),
		meQueries:             pickMeQueries(opts.MeQueries, opts.PgxPool),
		media:                 opts.Media,
		pgxPool:               opts.PgxPool,
		bundle:                gatewayBundle(opts),
	}

	// Production verifier fallback: when no explicit Verifier is supplied,
	// use the stub (if enabled) so tests that only set Auth continue to work.
	if s.verifier == nil && s.stub != nil {
		s.verifier = s.stub
	}

	s.mountOperationalRoutes()
	s.mountV1Routes()
	s.mountCompatRoutes()

	s.srv = &http.Server{
		Addr:              opts.Config.HTTPListenAddr,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       opts.Config.RequestTimeout + 5*time.Second,
		WriteTimeout:      opts.Config.RequestTimeout + 5*time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    maxRequestHeaderBytes,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	return s
}

// maxRequestHeaderBytes bounds the request line and headers of one request
// (net/http adds 4 KB of its own on top and answers 431 above that). The
// largest headers arena reads are a JWT and the site cookies, a few KB; long
// values (launch data, refresh tokens, signed requests) travel in bodies.
const maxRequestHeaderBytes = 64 << 10

// pickWorkerPool returns the pool used to enqueue worker_jobs rows from the
// API process: the explicit override, else the main pool.
//
// cmd/arena-api never set Options.WorkerPool, so s.workerPool was nil in
// production: POST /v1/admin/tickets/{id}/delivery/resend answered 503
// "delivery store is not available" and htickets.EnqueueDeliveryJobs silently
// returned without enqueueing anything for tickets issued inside the API
// process (found on the first production test purchase, 2026-09-20). Only the
// worker, which builds its own handler, could ever enqueue a ticket e-mail.
func pickWorkerPool(explicit, fallback *pgxpool.Pool) *pgxpool.Pool {
	if explicit != nil {
		return explicit
	}
	return fallback
}
