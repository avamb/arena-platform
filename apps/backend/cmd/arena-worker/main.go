// Package main is the entry point for the arena-worker background worker.
//
// arena-worker polls the worker_jobs table for ready rows, dispatches
// each one to a handler registered against its job_type, and writes the
// outcome (done / retry / failed) back to the row. Jobs survive the
// worker being offline — that is the contract the platform tables
// (feature #20) are designed to fulfil.
//
// Feature #102 additions:
//
//   - Observability stack shared with arena-api (same config schema,
//     same Prometheus registry shape, same OTel init path).
//   - OutboxBacklogPoller: a background ticker (default 5 s) that runs
//     SELECT count(*) FROM outbox WHERE dispatched_at IS NULL and
//     stores the result in the arena_outbox_backlog Prometheus gauge.
//   - Placeholder job handler ("placeholder.log") registered via
//     worker.ShouldRunPlaceholderJob / worker.PlaceholderJobHandler.
//
// Feature #109 additions:
//
//   - /healthz and /metrics HTTP endpoints served by a lightweight sidecar
//     HTTP server bound to WORKER_METRICS_ADDR (default :9091). This
//     lets ops teams scrape the worker's Prometheus metrics and probe its
//     liveness independently of arena-api.
//
// This binary is intentionally lean: it loads configuration, opens a
// pgx pool, builds a handler registry, runs the worker loop, and exits
// cleanly on SIGINT/SIGTERM.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/email"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/storage"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/adminnotify"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/authemail"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/barcodes/backfill"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/bil24wire"
	billingaccel "github.com/abhteam/arena_new/apps/backend/internal/platform/billing/accel"
	billingcollect "github.com/abhteam/arena_new/apps/backend/internal/platform/billing/collect"
	billingcredits "github.com/abhteam/arena_new/apps/backend/internal/platform/billing/credits"
	billingrate "github.com/abhteam/arena_new/apps/backend/internal/platform/billing/rate"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/brevo"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/cartreminder"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/contactform"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/contenttranslate"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/conversions"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/convertjob"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/customerimport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/database"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery/mediaresolver"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/egress"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/eventnote"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/eventwatch"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/guestlist"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/guestlistteam"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hbil24"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/htickets"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/idempotency"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/issuejob"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/macs"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/marketing"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mediastore"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mytickets"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/observability"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/onboarding"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/outbox"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/referral"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/reporting"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/reservationexpiry"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesalert"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesnotify"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesubscribe"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scanreport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/sessionchange"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/tierchain"
	venueplangenerate "github.com/abhteam/arena_new/apps/backend/internal/platform/venueplan/generate"
	venueplangenerator "github.com/abhteam/arena_new/apps/backend/internal/platform/venueplan/generator"
	venueplannotify "github.com/abhteam/arena_new/apps/backend/internal/platform/venueplan/notify"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "arena-worker: fatal: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	// 1. Configuration --------------------------------------------------------
	cfg, err := config.LoadFor(config.RoleWorker)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	egress.SetAllowPrivate(cfg.EgressAllowPrivateTargets)

	// 2. Logger ---------------------------------------------------------------
	logger := logging.NewWithOptions(logging.Options{
		Writer:  os.Stdout,
		Format:  cfg.LogFormat,
		Level:   cfg.LogLevel,
		App:     "arena-worker",
		Env:     string(cfg.AppEnv),
		Version: cfg.AppVersion,
	}).With(slog.String("commit", cfg.AppCommit))
	slog.SetDefault(logger)

	logger.Info("arena-worker starting")
	for _, w := range cfg.Warnings() {
		logger.Warn("config warning", "detail", w)
	}

	// 3. Signal-bound root context --------------------------------------------
	rootCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 4. Observability (shared with arena-api) --------------------------------
	// Worker and API use identical Prometheus metric shapes so dashboards
	// can scrape either process without reconfiguration (feature #102,
	// step 6: "Worker and API share config schema and observability stack").
	metrics := observability.MustNew(nil)

	tracerCtx, cancelTracer := context.WithTimeout(rootCtx, 10*time.Second)
	_, tracerShutdown, err := observability.InitTracer(tracerCtx, observability.TracingOptions{
		Endpoint:       cfg.OTLPEndpoint,
		Insecure:       cfg.OTELInsecure,
		ServiceName:    coalesce(cfg.OTELServiceName, "arena-worker"),
		ServiceVersion: cfg.AppVersion,
		Environment:    string(cfg.AppEnv),
		SamplerRatio:   cfg.OTELTracesSampler,
	})
	cancelTracer()
	if err != nil {
		return fmt.Errorf("init tracer: %w", err)
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tracerShutdown(flushCtx); err != nil {
			logger.Warn("tracer shutdown failed", "error", err.Error())
		}
	}()

	logger.Info("observability initialized",
		"otlp_endpoint", cfg.OTLPEndpoint,
	)

	// 5. Database pool --------------------------------------------------------
	// Use a bounded connect deadline so the container fails fast if
	// Postgres is genuinely unreachable rather than hanging on the
	// docker-compose dependency check.
	connectCtx, cancelConnect := context.WithTimeout(rootCtx, 60*time.Second)
	pool, err := database.Open(connectCtx, cfg, logger)
	cancelConnect()
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer pool.Close()

	// 6. Outbox backlog poller (feature #102, step 2) -------------------------
	// A lightweight background goroutine that refreshes the
	// arena_outbox_backlog Prometheus gauge every 5 s by running a
	// single COUNT query against the outbox table. This gives ops teams
	// a real-time view of undelivered domain events without touching the
	// dispatch path.
	poller := worker.NewOutboxBacklogPoller(worker.OutboxBacklogPollerOptions{
		Querier:      worker.NewPGOutboxBacklogQuerier(pool.Pool),
		Gauge:        metrics.OutboxBacklog,
		Logger:       logger,
		PollInterval: worker.DefaultOutboxBacklogPollInterval, // 5 s
	})
	pollerErrCh := make(chan error, 1)
	go func() { pollerErrCh <- poller.Run(rootCtx) }()

	// Brevo sender verification is separate from transactional mail delivery.
	// It only reads platform-owned API credentials and updates durable org state.
	senderVerificationPoller := brevo.NewPoller(pool.Pool, brevo.New(cfg.BrevoAPIKey, cfg.BrevoAPIBaseURL, nil), logger, cfg.SenderVerificationPollInterval)
	go senderVerificationPoller.Run(rootCtx)

	// 6b. Outbox events dispatcher (feature #110) --------------------------------
	// Polls the outbox_events table (populated transactionally by domain
	// mutations, e.g. POST /v1/echo) and delivers each unprocessed row to the
	// configured Dispatcher implementation.
	//
	// When OUTBOX_WEBHOOK_URL is set the dispatcher POSTs each event to that
	// URL with an HMAC-SHA256 X-Arena-Signature header (using OUTBOX_SIGNING_SECRET).
	// When OUTBOX_WEBHOOK_URL is empty, the NoopDispatcher is used so the worker
	// starts cleanly in environments that have not yet wired a webhook target.
	//
	// AB-50c: MACS dispatcher is added to the fan-out. It delivers MACS-shaped
	// payloads to per-org MACS webhook subscribers for ticket lifecycle events.
	// Delivery failure returns an error so the outbox row retries (at-least-once).
	//
	// W1-B7c (#506): the bil24_wp dispatcher is another member. It delivers
	// order/ticket/catalog events to the migrated WordPress sites in Bil24's
	// own webhook vocabulary, routed by the sales channel each site subscribed
	// to. It shares the same at-least-once contract: non-2xx retries.
	baseOutboxDispatcher := buildOutboxDispatcher(cfg, logger)
	macsDispatcher := macs.NewDispatcher(pool.Pool, macs.WithLogger(logger))
	bil24WPDispatcher := bil24wire.NewDispatcher(pool.Pool)
	// The Telegram sales notifier goes FIRST: it only queues and never
	// fails, so it is reached even while a later leg keeps failing, and it
	// can neither delay nor re-trigger the webhooks (internal/platform/salesnotify).
	salesNotifier := buildSalesNotifier(pool.Pool, cfg, logger)
	go salesNotifier.Run(rootCtx)
	// Billing: the collector and the rater are built once and shared by the two
	// scheduled jobs (registered below) and the outbox accelerator, which only
	// asks for an extra pass and never fails (internal/platform/billing/accel).
	// All three stay off until the owner names the date X.
	billingCollector, billingRater := buildBilling(pool.Pool, cfg, logger)
	var billingAccel *billingaccel.Accelerator
	if billingRater != nil {
		billingAccel = billingaccel.New(func(ctx context.Context) error {
			if _, err := billingCollector.Run(ctx); err != nil {
				return err
			}
			_, err := billingRater.Run(ctx)
			return err
		}, 0, logger)
		go billingAccel.Run(rootCtx)
	}
	// F-FC-01: every leg is called even when another one fails, and a leg
	// that delivered an event is never called again for it (state in
	// outbox_event_legs). The row retries only for the legs still failing.
	outboxDispatcher, fanOutErr := outbox.NewLegFanOut(outbox.NewPGLegStateStore(pool.Pool), logger, outboxLegs(
		outbox.Leg{Name: legSalesNotify, Dispatcher: salesNotifier},
		// Server-side ad conversions (spec 62 8.3): queue only, never fails.
		outbox.Leg{Name: legConversions, Dispatcher: conversions.NewDispatcher(buildConversionsStore(pool.Pool, cfg, logger), logger)},
		outbox.Leg{Name: legWebhook, Dispatcher: baseOutboxDispatcher},
		outbox.Leg{Name: legMACS, Dispatcher: macsDispatcher},
		outbox.Leg{Name: legBil24WP, Dispatcher: bil24WPDispatcher},
		outbox.Leg{Name: legBillingAccel, Dispatcher: billingAccelLeg(billingAccel)},
	)...)
	if fanOutErr != nil {
		return fmt.Errorf("init outbox fan-out: %w", fanOutErr)
	}
	outboxStore := outbox.NewPGOutboxEventStore(pool.Pool)
	outboxEventsDisp, outboxDispErr := outbox.NewOutboxEventsDispatcher(outbox.OutboxEventsDispatcherOptions{
		Store:           outboxStore,
		Dispatcher:      outboxDispatcher,
		Logger:          logger,
		PollInterval:    cfg.OutboxPollInterval,
		ShutdownTimeout: cfg.ShutdownTimeout,
		// AB-50c: MACS contract is "retry over 24 hours". With the default
		// backoff (2^n min, capped at 1h) 30 attempts span ~24h; the
		// previous default of 5 dead-lettered after ~31 minutes.
		MaxAttempts: 30,
	})
	if outboxDispErr != nil {
		return fmt.Errorf("init outbox events dispatcher: %w", outboxDispErr)
	}
	go func() { _ = outboxEventsDisp.Run(rootCtx) }()
	logger.Info("outbox events dispatcher started",
		"webhook_url", cfg.OutboxWebhookURL,
		"signed", cfg.OutboxSigningSecret != "",
		"poll_interval", cfg.OutboxPollInterval.String(),
	)

	// 7. Handler registry -----------------------------------------------------
	// The platform foundation milestone ships two handlers:
	//   noop.test         — used by the worker_jobs persistence test (#20)
	//   placeholder.log   — demonstrates ShouldRunPlaceholderJob (step 3)
	//   idempotency.cleanup — purges expired idempotency_keys (feature #48)
	//
	// opsNotifier degrades to a logging no-op when OPS_TELEGRAM_BOT_TOKEN /
	// OPS_TELEGRAM_CHAT_ID are unset, so this wiring is always safe in
	// dev/test/CI. Built here (before the registry) so both the handler
	// registration below and the startup message at 7e share one instance.
	opsNotifier := opsalert.New(cfg.OpsTelegramBotToken, cfg.OpsTelegramChatID, cfg.OpsAlertEnvLabel, logger)

	// The media store is built ONCE here and shared by every handler that
	// needs it: media-gc and customer.import (which used to build it inside
	// their own registration function) and — since 2026-09-20 — ticket
	// delivery, which needs it to put the organizer logo and the event
	// poster on the e-ticket. nil when MEDIA_BACKEND is unset or storage
	// cannot be opened; every consumer degrades on its own terms.
	mediaRepo := buildMediaRepo(pool.Pool, cfg, logger)

	registry := worker.NewRegistry()
	registerBuiltinHandlers(registry, pool.Pool, cfg, metrics, mediaRepo, logger)
	registerMediaGCHandler(registry, pool.Pool, cfg, mediaRepo, logger)
	registerOpsWatchdogHandler(registry, pool.Pool, cfg, opsNotifier, logger)
	registerEventWatchHandler(registry, pool.Pool, cfg, salesNotifier, logger)
	registry.Register(sessionchange.JobTypePickupCancellation, salesNotifier.PickupCancellationHandler(cfg.EventCenterPublicURL))
	// scanner.session_report: the door report of a date to the organization's
	// own sales chats, two hours after it ended (spec 69 MA-1B).
	registry.Register(scanreport.JobType, scanreport.New(scanreport.Options{
		Pool: pool.Pool, Announcer: salesNotifier, Logger: logger, Interval: scanreport.DefaultInterval,
	}).Handler())
	registerSalesAlertWatch(registry, pool.Pool, salesNotifier, logger)
	registerContactFormHandler(registry, pool.Pool, cfg, salesNotifier, opsNotifier, logger)
	registerOnboardingHandlers(registry, pool.Pool, cfg, opsNotifier, logger)
	registerRefundSweepHandler(registry, pool.Pool, cfg, metrics, opsNotifier, logger)
	registerAllPayRefundSweepHandler(registry, pool.Pool, cfg, metrics, opsNotifier, logger)
	registerAllPayReconcileHandler(registry, pool.Pool, cfg, opsNotifier, logger)
	registerAllPayCancelLinksHandler(registry, pool.Pool, cfg, logger)
	// shop_subscription.capture_card saves the card of a paid first payment of
	// a shop subscription (spec 73 §8.1, stage S2); shop_subscription.cycle_sweep
	// creates the cycles and charges the saved cards of the due ones (§5.2, S4),
	// retries, sends and closes payment links, pauses unpaid months, removes
	// the cards of stopped subscriptions and alerts the operator (§6, S5).
	registerShopSubscriptionHandlers(registry, pool.Pool, cfg, opsNotifier, logger)
	registerReferralHandlers(registry, pool.Pool, cfg, metrics, salesNotifier, logger)
	registerDisputeHandlers(registry, pool.Pool, cfg, salesNotifier, opsNotifier, buildEmailSender(cfg, logger), logger)
	registerPaymentDomainsHandlers(registry, pool.Pool, cfg, logger)
	registerPaymentReceiptHandler(registry, pool.Pool, cfg, mediaRepo, logger)
	registerVenuePlanGenerateHandler(registry, pool.Pool, cfg, mediaRepo, logger)
	registerContentTranslateHandler(registry, pool.Pool, cfg, logger)
	registerTicketReissueHandler(registry, pool.Pool, cfg, logger)
	registerPaymentRecoverHandler(registry, pool.Pool, cfg, logger)
	registerPaymentUnconfirmedHandler(registry, pool.Pool, cfg, logger)
	registerHoldCloseHandlers(registry, pool.Pool, cfg, metrics, logger)
	registerBillingReconcileHandler(registry, pool.Pool, cfg, metrics, opsNotifier, logger)
	registerJobRetentionHandler(registry, pool.Pool, logger)
	registerAnalyticsHandlers(registry, pool.Pool, cfg, metrics, opsNotifier, logger)

	// 7b. Idempotency cleanup startup scheduling (feature #48) ---------------
	// Enqueue an idempotency.cleanup job immediately if none is already
	// pending in the queue. The handler self-schedules the next run after
	// each completion, providing cron-like periodic execution.
	if err := idempotency.ScheduleInitialCleanupJob(rootCtx, pool.Pool); err != nil {
		// Non-fatal: the cleanup job is a maintenance task. Log the failure
		// and continue — data correctness is not compromised if the first
		// cleanup run is delayed.
		logger.Warn("could not schedule initial idempotency cleanup job", "error", err.Error())
	} else {
		logger.Info("idempotency cleanup job scheduled at startup")
	}

	// 7c. Order expire-sweep startup scheduling (feature #487) ---------------
	// Same cron-like pattern as the idempotency cleanup above: seed the queue
	// once, and every subsequent run is enqueued by the handler itself.
	if err := ordering.ScheduleInitialExpireSweepJob(rootCtx, pool.Pool); err != nil {
		// Non-fatal: a delayed first sweep only means an already-dead order
		// lingers in pending_payment a little longer. This job only closes
		// the order aggregate — the held inventory itself is released by
		// reservation.expire_sweep, scheduled separately below.
		logger.Warn("could not schedule initial order expire sweep job", "error", err.Error())
	} else {
		logger.Info("order expire sweep job scheduled at startup")
	}

	if err := conversions.ScheduleInitialJob(rootCtx, pool.Pool); err != nil {
		logger.Warn("could not schedule initial conversions sweep job", "error", err.Error())
	}

	// 7d. Reservation expire-sweep startup scheduling ------------------------
	// Same cron-like pattern: seed the queue once, and every subsequent run
	// is enqueued by the handler itself. This is the job that actually
	// releases TTL-expired reservation holds (session_seats/ga_unit rows and
	// inventory_ledger.capacity_held) — without it a reservation the buyer
	// abandoned stays held forever and the session shows sold out with
	// nothing sold.
	if err := reservationexpiry.ScheduleInitialJob(rootCtx, pool.Pool); err != nil {
		// Non-fatal: a delayed first sweep only means an already-dead hold
		// lingers a little longer before its inventory is released.
		logger.Warn("could not schedule initial reservation expire sweep job", "error", err.Error())
	} else {
		logger.Info("reservation expire sweep job scheduled at startup")
	}
	scheduleRefundSweep(rootCtx, pool.Pool, logger)
	scheduleAllPayRefundSweep(rootCtx, pool.Pool, logger)
	scheduleAllPayReconcile(rootCtx, pool.Pool, logger)
	scheduleAllPayCancelLinks(rootCtx, pool.Pool, logger)
	schedulePaymentRecover(rootCtx, pool.Pool, logger)
	schedulePaymentUnconfirmed(rootCtx, pool.Pool, logger)
	scheduleHoldClose(rootCtx, pool.Pool, logger)
	scheduleAnalyticsJobs(rootCtx, pool.Pool, logger)
	scheduleReferralSweep(rootCtx, pool.Pool, logger)
	if err := cartreminder.ScheduleInitialJob(rootCtx, pool.Pool); err != nil {
		logger.Warn("could not schedule initial cart reminder sweep job", "error", err.Error())
	}
	scheduleDisputeWatch(rootCtx, pool.Pool, logger)
	schedulePaymentDomainsSweep(rootCtx, pool.Pool, cfg, logger)
	scheduleShopSweep(rootCtx, pool.Pool, logger)
	scheduleShopSubscriptionSweep(rootCtx, pool.Pool, logger)

	// billing.collect writes the billable events the rate job turns into
	// charges. It runs only once the owner names the date X
	// (BILLING_COLLECT_SINCE); without it nothing is seeded and the handler
	// does nothing.
	if !cfg.BillingCollectSince.IsZero() {
		if err := billingcollect.ScheduleInitialJob(rootCtx, pool.Pool); err != nil {
			logger.Warn("could not schedule initial billing collect job", "error", err.Error())
		} else {
			logger.Info("billing collect job scheduled at startup", "since", cfg.BillingCollectSince.Format(time.RFC3339))
		}
		if err := billingrate.ScheduleInitialJob(rootCtx, pool.Pool); err != nil {
			logger.Warn("could not schedule initial billing rate job", "error", err.Error())
		}
	}
	scheduleBillingReconcile(rootCtx, pool.Pool, cfg, logger)
	scheduleJobRetention(rootCtx, pool.Pool, logger)
	if err := tierchain.ScheduleInitialJob(rootCtx, pool.Pool); err != nil {
		// Non-fatal: the next category opens a little later than announced.
		logger.Warn("could not schedule initial tier chain sweep job", "error", err.Error())
	}
	if err := onboarding.ScheduleInitialSweep(rootCtx, pool.Pool); err != nil {
		// Non-fatal: reminders and expiry of onboarding drafts run a little later.
		logger.Warn("could not schedule initial onboarding sweep job", "error", err.Error())
	}
	if err := venueplangenerate.ScheduleInitialSweep(rootCtx, pool.Pool); err != nil {
		// Non-fatal: a stalled hall plan intake reaches an administrator later.
		logger.Warn("could not schedule initial venue plan generate sweep job", "error", err.Error())
	}
	if err := contactform.ScheduleInitialPurge(rootCtx, pool.Pool); err != nil {
		// Non-fatal: old contact-form messages are deleted a little later.
		logger.Warn("could not schedule initial contact form purge job", "error", err.Error())
	}
	if err := eventwatch.ScheduleInitialJob(rootCtx, pool.Pool); err != nil {
		// Non-fatal: the operator hears about an event a little later.
		logger.Warn("could not schedule initial event change watch job", "error", err.Error())
	}
	if err := salesalert.ScheduleInitialJob(rootCtx, pool.Pool); err != nil {
		// Non-fatal: the organizer hears about a sell-out a little later.
		logger.Warn("could not schedule initial sales state watch job", "error", err.Error())
	}
	if err := guestlist.ScheduleInitialJob(rootCtx, pool.Pool); err != nil {
		// Non-fatal: the first guest list goes out a minute later.
		logger.Warn("could not schedule initial guest list job", "error", err.Error())
	}
	if err := guestlistteam.ScheduleInitialJob(rootCtx, pool.Pool); err != nil {
		// Non-fatal: the first team guest list goes out five minutes later.
		logger.Warn("could not schedule initial team guest list job", "error", err.Error())
	}
	if err := scanreport.ScheduleInitialJob(rootCtx, pool.Pool); err != nil {
		// Non-fatal: the first door report goes out five minutes later.
		logger.Warn("could not schedule initial scanner session report job", "error", err.Error())
	}

	// 7e. Ops watchdog startup scheduling -------------------------------------
	// ops.watchdog (internal/platform/opswatchdog) is a strictly read-only,
	// self-scheduling job that turns sales and early-warning conditions into
	// Telegram messages (internal/platform/opsalert) — built for the first
	// real ticket sales, which start with no ops staff watching dashboards.
	if err := opswatchdog.EnsureAllInitialCursors(rootCtx, pool.Pool, time.Now().UTC()); err != nil {
		// Non-fatal, but logged loudly: without seeded cursors the first
		// watchdog run would fall back to seeding them itself on first use,
		// which is equally safe (never replays history) — this call just
		// does it eagerly and up front.
		logger.Warn("could not seed initial ops watchdog cursors", "error", err.Error())
	}
	if err := opswatchdog.ScheduleInitialJob(rootCtx, pool.Pool); err != nil {
		logger.Warn("could not schedule initial ops watchdog job", "error", err.Error())
	} else {
		logger.Info("ops watchdog job scheduled at startup")
	}
	opswatchdog.SendStartupMessage(rootCtx, opsNotifier, cfg.AppVersion, cfg.AppCommit)

	// 8. Metrics + healthz HTTP server (feature #109, step 6) ----------------
	// A lightweight sidecar HTTP server exposes:
	//   GET /healthz  — liveness probe (always 200 while the process is up)
	//   GET /metrics  — Prometheus scrape endpoint
	//
	// The server is bound to WORKER_METRICS_ADDR (default :9091) so it does
	// not conflict with arena-api on :8080. /healthz stays unauthenticated
	// (it carries no information). /metrics is guarded by
	// METRICS_BEARER_TOKEN exactly like arena-api's own /metrics
	// (httpserver.RequireMetricsBearerToken) — when the token is unset
	// (local compose / same-network Prometheus) behaviour is unchanged.
	metricsMux := http.NewServeMux()
	metricsMux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})
	metricsMux.Handle("/metrics", httpserver.RequireMetricsBearerToken(cfg.MetricsBearerToken, metrics.Handler()))

	metricsSrv := &http.Server{
		Addr:         cfg.WorkerMetricsAddr,
		Handler:      metricsMux,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  60 * time.Second,
	}
	metricsSrvErrCh := make(chan error, 1)
	go func() {
		logger.Info("arena-worker metrics server listening", "addr", cfg.WorkerMetricsAddr)
		if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			metricsSrvErrCh <- err
		} else {
			metricsSrvErrCh <- nil
		}
	}()

	// 9. Worker loop ----------------------------------------------------------
	w, err := worker.New(buildWorkerOptions(cfg, pool, registry, logger))
	if err != nil {
		return fmt.Errorf("construct worker: %w", err)
	}

	logger.Info("arena-worker ready",
		"instance_id", w.InstanceID(),
		"poll_interval", cfg.WorkerPollInterval.String(),
		"outbox_backlog_interval", worker.DefaultOutboxBacklogPollInterval.String(),
		"metrics_addr", cfg.WorkerMetricsAddr,
	)

	// Run the loop in a goroutine so we can react to the signal-bound
	// rootCtx without blocking the main goroutine on Run.
	runErrCh := make(chan error, 1)
	go func() { runErrCh <- w.Run(rootCtx) }()

	// 10. Wait for shutdown signal or fatal error ------------------------------
	select {
	case <-rootCtx.Done():
		logger.Info("shutdown signal received; stopping worker")
	case err := <-runErrCh:
		// Worker.Run returned on its own — propagate any unexpected error.
		if err != nil {
			return fmt.Errorf("worker run: %w", err)
		}
		logger.Info("worker run exited cleanly without signal")
		// Shut down the metrics server too before returning.
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		_ = metricsSrv.Shutdown(shutCtx)
		return nil
	case err := <-metricsSrvErrCh:
		// Metrics server crashed — surface the error but keep going;
		// the job queue must not stop just because the scrape port is busy.
		logger.Error("metrics server failed", "error", err)
	}

	// 11. Graceful shutdown ---------------------------------------------------
	if err := w.Stop(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		logger.Warn("worker stop returned error", "error", err.Error())
	}

	// Drain runErrCh so the goroutine doesn't leak after Stop returns.
	select {
	case err := <-runErrCh:
		if err != nil {
			logger.Warn("worker exited with error", "error", err.Error())
		}
	case <-time.After(cfg.ShutdownTimeout):
		logger.Warn("worker goroutine did not exit within shutdown timeout")
	}

	// Shut down the metrics/healthz HTTP server gracefully.
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	if err := metricsSrv.Shutdown(shutCtx); err != nil {
		logger.Warn("metrics server shutdown error", "error", err.Error())
	}

	// The poller goroutine exits when rootCtx is cancelled (already done).
	// Drain its channel to avoid a goroutine leak.
	select {
	case err := <-pollerErrCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			logger.Warn("outbox backlog poller exited with error", "error", err.Error())
		}
	case <-time.After(2 * time.Second):
		logger.Warn("outbox backlog poller did not stop within 2s")
	}

	// Gracefully stop the outbox events dispatcher (feature #110).
	if err := outboxEventsDisp.Stop(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		logger.Warn("outbox events dispatcher stop returned error", "error", err.Error())
	}

	logger.Info("arena-worker stopped cleanly")
	return nil
}

// buildWorkerOptions maps the config onto the worker loop. The retry pause
// for checkout.issue_tickets grows up to WORKER_RETRY_BACKOFF_MAX.
func buildWorkerOptions(cfg *config.Config, pool *database.Pool, registry *worker.Registry, logger *slog.Logger) worker.Options {
	return worker.Options{
		Pool:                pool,
		Registry:            registry,
		Logger:              logger,
		PollInterval:        cfg.WorkerPollInterval,
		RetryBackoffJobType: issuejob.JobType,
		RetryBackoffBase:    cfg.WorkerRetryBackoffBase,
		RetryBackoffMax:     cfg.WorkerRetryBackoffMax,
		ShutdownTimeout:     cfg.ShutdownTimeout,
	}
}

// registerBuiltinHandlers attaches every job type the foundation
// milestone ships with.
//
// mediaRepo may be nil (MEDIA_BACKEND unset): ticket delivery then renders
// exactly as it did before media storage existed — platform logo, no poster.
func registerBuiltinHandlers(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, metrics *observability.Metrics, mediaRepo *mediastore.Repo, logger *slog.Logger) {
	// noop.test exists for feature #20 (worker job persistence) and for
	// any future smoke test that wants to prove the queue plumbing
	// without exercising business code. It always succeeds.
	reg.Register("noop.test", func(_ context.Context, payload []byte) error {
		logger.Info("noop.test handler invoked", "payload_bytes", len(payload))
		return nil
	})

	// placeholder.log is registered for feature #102 (step 3). It
	// demonstrates that ShouldRunPlaceholderJob() can gate dispatch
	// decisions and that the handler stub logs and returns nil (success).
	if worker.ShouldRunPlaceholderJob() {
		reg.Register("placeholder.log", worker.PlaceholderJobHandler(logger))
	}

	// idempotency.cleanup purges expired idempotency_keys rows and
	// self-schedules the next run (cron-like, default interval 1 hour).
	// Feature #48.
	reg.Register(idempotency.CleanupJobType, idempotency.NewCleanupHandler(idempotency.CleanupOptions{
		Cleaner:        idempotency.NewPGCleaner(pool),
		DeletedCounter: metrics.IdempotencyCleanupDeletedTotal,
		Scheduler:      idempotency.NewPGCleanupScheduler(pool),
	}))

	// order.expire_sweep flips pending_payment orders whose hold deadline
	// passed (and whose checkout never produced a succeeded payment intent)
	// to 'expired', then self-schedules the next run a minute later.
	// W1-A6b, feature #487, spec §14.1.
	reg.Register(ordering.ExpireSweepJobType, ordering.NewExpireSweepHandler(ordering.ExpireSweepOptions{
		Store:     gen.New(pool),
		Logger:    logger,
		Scheduler: ordering.NewPGSweepScheduler(pool),
		Grace:     httpserver.WidgetPaymentGrace(cfg),
	}))
	// shop.order.expire_sweep is the same sweep for the merchandise shop: an
	// unpaid shop order whose hold passed expires and its goods go back on
	// sale (spec 47, migration 0172).
	registerShopSweepHandler(reg, pool, logger)
	// shop_subscription.* is registered in run(): it needs the ops notifier.

	// reservation.expire_sweep releases the inventory (held session_seats /
	// ga_unit rows plus the inventory_ledger.capacity_held counter) behind a
	// reservation whose TTL passed, then self-schedules the next run 30s
	// later. This is the job that was missing entirely before this fix:
	// hcheckout.ReservationProcessor existed since feature #131 but nothing
	// in arena-api or arena-worker ever called it, so an abandoned hold
	// stayed 'held' forever.
	reservationQueries := gen.New(pool)
	reg.Register(reservationexpiry.JobType, reservationexpiry.NewHandler(reservationexpiry.Options{
		Processor: hcheckout.NewReservationProcessor(pool, reservationQueries, logger).
			WithCheckoutQueries(reservationQueries).
			WithPaymentGrace(httpserver.WidgetPaymentGrace(cfg)).
			WithPageClosingProviders(pageClosingProviders()),
		Logger:    logger,
		Scheduler: reservationexpiry.NewPGScheduler(pool),
	}))

	// conversions.sweep sends the queued Meta CAPI / GA4 MP purchases with
	// backoff and self-schedules (spec 62 section 8.3).
	reg.Register(conversions.JobType, conversions.NewHandler(conversions.HandlerOptions{
		Store:     buildConversionsStore(pool, cfg, logger),
		Senders:   conversionsSenders(cfg),
		Scheduler: conversions.NewPGScheduler(pool),
		Logger:    logger,
	}))

	// billing.rate turns the collected events into charges; like collect it is
	// off (no Rater, nothing seeded) until the date X is named.
	billingCollector, billingRater := buildBilling(pool, cfg, logger)
	reg.Register(billingrate.JobType, billingrate.NewHandler(billingrate.HandlerOptions{
		Rater:     billingRater,
		Scheduler: billingrate.NewPGScheduler(pool),
		Logger:    logger,
	}))
	reg.Register(billingcollect.JobType, billingcollect.NewHandler(billingcollect.HandlerOptions{
		Collector: billingCollector,
		Scheduler: billingcollect.NewPGScheduler(pool),
		Logger:    logger,
	}))

	// tier.chain_sweep hands the free places of a category whose sale window
	// closed to the next category of its chain and opens it (migration 0112),
	// then self-schedules the next run 30s later.
	reg.Register(tierchain.JobType, tierchain.NewHandler(tierchain.Options{
		Store:     tierchain.NewPGStore(pool),
		Logger:    logger,
		Scheduler: tierchain.NewPGScheduler(pool),
	}))

	// ticket.deliver sends transactional emails with PDF attachments for
	// issued tickets. Feature #141.
	// In development (no SMTP configured), a LogSender writes emails to
	// the structured logger instead of delivering them.
	// The dependencies are assembled by buildDeliveryHandlerOptions so the
	// wiring is unit-testable — this is the ONLY place in the platform where
	// a delivery handler is built, so a dependency missing here (Media was,
	// for every ticket ever sent) is invisible everywhere else.
	queries := gen.New(pool)
	reg.Register(reporting.JobType, reporting.NewHandler(reporting.HandlerOptions{
		ReportQueries: queries,
		OutboxWriter:  outbox.NewPGEventsWriter(pool),
		Pool:          pool,
		Logger:        logger,
	}))
	deliveryOpts := buildDeliveryHandlerOptions(
		cfg, queries, buildDeliveryMediaResolver(mediaRepo, cfg, logger), logger,
	)
	if !deliveryOpts.ContactFormEnabled {
		// arena-api and this worker must share the Turnstile keys: without
		// them here, letters of hosted pages without a public e-mail carry
		// no organizer contact at all.
		logger.Warn("contact form keys are not set: letters will not link the hosted page's contact form",
			"env", "CONTACT_FORM_TURNSTILE_SECRET/CONTACT_FORM_TURNSTILE_SITE_KEY")
	}
	reg.Register(delivery.JobType, delivery.NewHandler(deliveryOpts))
	// session.change_email is the letter Arena writes to a buyer whose session
	// moved or was cancelled (sessionchange.Apply queues it in the move's own
	// transaction). It shares the sender, media store and queries of
	// ticket.deliver, so it is built from the same options.
	reg.Register(sessionchange.JobTypeChangeEmail, delivery.NewChangeEmailHandler(delivery.ChangeEmailOptions{
		HandlerOptions: deliveryOpts,
		DB:             pool,
	}))
	// invitation.cancel_email tells a guest their staff invitation was
	// withdrawn (spec 46, section 3.4); the cancel route queues it.
	reg.Register(delivery.JobTypeInvitationCancelEmail, delivery.NewInvitationCancelEmailHandler(delivery.InvitationCancelEmailOptions{
		HandlerOptions: deliveryOpts,
		DB:             pool,
	}))
	// refund.buyer_email is the letter about money that went back (PAY-07);
	// the refund engine queues it once a refund of an operation settles.
	reg.Register(refunds.JobTypeBuyerEmail, delivery.NewRefundEmailHandler(delivery.RefundEmailOptions{
		HandlerOptions: deliveryOpts,
		DB:             pool,
	}))

	// shop.order_email is the buyer's letter of a merchandise shop order
	// (received when it is paid, shipped when the organizer ships it); the
	// shop queues it in the same transaction as the status change.
	registerShopEmailHandler(reg, pool, cfg, deliveryOpts)
	// shop_subscription.email: the subscription letters (spec 73 §7) and the
	// sales-chat message of an unpaid pause; shopsub queues them.
	registerShopSubscriptionEmailHandler(reg, pool, cfg, deliveryOpts, logger)

	// refund.scanned_alert_email tells an organization's owners that a refund
	// of an already scanned ticket was refused (refunds.RecordScannedBlock
	// queues it, at most once a day per ticket and actor).
	reg.Register(refunds.JobTypeScannedAlertEmail, delivery.NewScannedAlertHandler(delivery.ScannedAlertOptions{
		Sender:      deliveryOpts.Sender,
		FromAddress: deliveryOpts.FromAddress,
		Templates:   deliveryOpts.Templates,
		DB:          pool,
		Logger:      logger,
	}))

	// sales_state.alert_email tells the owners and managers that a session
	// sold out, or the owners that the sites did not take a sales state
	// change (salesalert queues it).
	// referral.cashback_email writes to the referrer (cashback sent, or not
	// returnable to their card), referral.reversal_email to the owners (a friend
	// took the money back). The referral sweep and payout queue them.
	reg.Register(referral.JobTypeCashbackEmail, delivery.NewReferralCashbackEmailHandler(delivery.ReferralEmailOptions{
		HandlerOptions: deliveryOpts,
		DB:             pool,
	}))
	reg.Register(referral.JobTypeReversalEmail, delivery.NewReferralReversalEmailHandler(delivery.ReferralReversalEmailOptions{
		Sender:    deliveryOpts.Sender,
		Templates: deliveryOpts.Templates,
		DB:        pool,
		Logger:    logger,
	}))
	// referral.organizer_email: the owners hear that cashbacks wait for the
	// Stripe balance, that Stripe holds them, or that one was not paid.
	reg.Register(referral.JobTypeOrganizerEmail, delivery.NewReferralPayoutEmailHandler(delivery.ReferralPayoutEmailOptions{
		Sender:    deliveryOpts.Sender,
		Templates: deliveryOpts.Templates,
		DB:        pool,
		Logger:    logger,
	}))
	// guest_list.schedule writes the due guest lists and mails the ones of
	// members without the bot (package guestlist).
	registerGuestListSchedule(reg, pool, deliveryOpts.Sender, logger)
	// guest_list.team_send: the current list to owners, managers and the
	// organization's sales groups 24 h and 3 h before every session.
	registerGuestListTeamSend(reg, pool, deliveryOpts.Sender, cfg, logger)

	reg.Register(salesalert.JobTypeAlertEmail, delivery.NewSalesAlertHandler(delivery.SalesAlertOptions{
		Sender:    deliveryOpts.Sender,
		Templates: deliveryOpts.Templates,
		DB:        pool,
		Logger:    logger,
	}))

	// "Notify me when sales open" (salesubscribe): the confirmation letter
	// of a new address, and the letter when the session opens.
	saleLetters := delivery.SaleLetterOptions{
		Sender:         deliveryOpts.Sender,
		Templates:      deliveryOpts.Templates,
		DB:             pool,
		APIBaseURL:     cfg.APIPublicBaseURL(),
		TicketsBaseURL: cfg.PublicTicketsBaseURL,
		Logger:         logger,
	}
	reg.Register(salesubscribe.JobTypeConfirmEmail, delivery.NewSaleConfirmHandler(saleLetters))
	reg.Register(salesubscribe.JobTypeOpenEmail, delivery.NewSaleOpenHandler(saleLetters))
	// "My tickets by link" (mytickets, spec 62 item P-7): the one-time link.
	reg.Register(mytickets.JobTypeLinkEmail, delivery.NewMyTicketsLinkHandler(delivery.MyTicketsLinkOptions{
		Sender:         deliveryOpts.Sender,
		Templates:      deliveryOpts.Templates,
		DB:             pool,
		Media:          deliveryOpts.Media,
		TicketsBaseURL: cfg.PublicTicketsBaseURL,
		Logger:         logger,
	}))
	// The tickets site's general entry (no feed token): one job per request
	// fans out to one link letter per organization with orders for the address.
	reg.Register(mytickets.JobTypeGeneralLink, mytickets.New(pool, nil).GeneralLinkHandler(cfg.PublicTicketsBaseURL))

	// Spec 51-1: the one reminder about an unpaid widget order (the sweep
	// picks the orders, the letter checks them again) and the confirmation of
	// a marketing consent ticked at checkout.
	growthLetters := buildGrowthLetterOptions(deliveryOpts, pool, cfg, logger)
	reg.Register(cartreminder.JobTypeSweep, cartreminder.NewSweepHandler(pool, logger))
	reg.Register(cartreminder.JobTypeEmail, delivery.NewCartReminderHandler(growthLetters))
	reg.Register(marketing.JobTypeConfirmEmail, delivery.NewMarketingConfirmHandler(growthLetters))
	// Spec 62 П-15: the letter about a payment that came after its order
	// had closed (the money goes back).
	reg.Register(latepayment.JobTypeEmail, delivery.NewLatePaymentEmailHandler(growthLetters))

	// event.email_note_test mails the organizer a sample ticket letter with
	// the event's own note (EC-31). A preview: never recorded as a buyer letter.
	reg.Register(eventnote.JobTypeTestEmail, delivery.NewEventNoteTestHandler(delivery.EventNoteTestOptions{
		Sender:    deliveryOpts.Sender,
		Templates: deliveryOpts.Templates,
		DB:        pool,
		Logger:    logger,
	}))

	// auth.email_verification and auth.password_reset_email deliver
	// account-management emails for the registration and password-reset flows.
	// Links are built from AppPublicURL (configured in the environment) so they
	// are never derived from untrusted HTTP headers. Feature PR-02.
	authEmailHandler := authemail.NewHandler(authemail.HandlerOptions{
		Sender:       buildEmailSender(cfg, logger),
		AppPublicURL: cfg.AppPublicURL,
		FromAddress:  coalesce(cfg.SMTPFrom, "noreply@arena.example.com"),
		Logger:       logger,
		BotUsername:  cfg.EventsTelegramBotUsername,

		OnboardingSiteURL: cfg.OnboardingSiteURL,
		// Organizers' password links land on the web event center
		// (EVENT_CENTER_PUBLIC_URL); platform users keep APP_PUBLIC_URL.
		EventCenterURL: cfg.EventCenterPublicURL,
		Recipients:     authemail.PGRecipients{DB: pool},
	})
	reg.Register(authemail.JobTypeEmailVerification, authEmailHandler.HandleEmailVerification)
	reg.Register(authemail.JobTypePasswordResetEmail, authEmailHandler.HandlePasswordResetEmail)
	// bot.invitation_email carries the Telegram deep link of an event-center
	// bot invitation (spec 28 §3.3); the link needs EVENTS_TELEGRAM_BOT_USERNAME.
	reg.Register(authemail.JobTypeBotInvitationEmail, authEmailHandler.HandleBotInvitationEmail)
	// auth.org_added_email tells an EXISTING account it was added to an
	// organization through the web channel of a bot invitation; it needs
	// EVENT_CENTER_PUBLIC_URL.
	reg.Register(authemail.JobTypeOrgAddedEmail, authEmailHandler.HandleOrgAddedEmail)
	// onboarding.email carries the organizer-application letters (confirm and
	// continue link, reminders, decision); its links need ONBOARDING_SITE_URL.
	reg.Register(authemail.JobTypeOnboardingEmail, authEmailHandler.HandleOnboardingEmail)

	// checkout.issue_tickets issues tickets after a payment.succeeded webhook
	// (feature #363, PR2-07). The handler is enqueued atomically alongside the
	// idempotency event INSERT and state transition UPDATE in
	// HandlePaymentIntentWebhook. IssueTicketsForCheckout (feature #366) is
	// idempotent — re-runs after a crash detect already-issued tickets and
	// return them without duplicate INSERTs. Delivery is enqueued inside
	// IssueTicketsForCheckout (feature #367).
	ticketIssueHandler := htickets.New(
		queries, // ticketQ
		queries, // credentialQ (not used in issuance path)
		nil,     // complimentaryQ — not needed for webhook issuance
		nil,     // inventoryQ — not needed for webhook issuance
		queries, // reservationQ
		nil,     // barcodeQ — not needed for webhook issuance
		queries, // deliveryJobQ — used by EnqueueDeliveryJobs inside IssueTicketsForCheckout
		nil,     // feedTokenQ — not needed for webhook issuance
		pool,    // workerPool for delivery job enqueue
		pool,    // pool (TxStarter) for advisory-lock transaction
		nil,     // audit — not required for background issuance
		logger,
		nil, // publishTicketIssuedEvents — scanner events not required in worker context
		nil, // publishTicketRevokedV1Events — revocation events not required here
		nil, // appendTicketCancelledEvent — this handler only issues tickets, it never cancels one
		// v1.order.paid is written on the issuance transaction itself
		// (feature #488), so the worker — which is where issuance actually
		// runs in production — must carry the outbox writer.
	).WithOutboxWriter(outbox.NewPGEventsWriter(pool))
	reg.Register(issuejob.JobType, issuejob.NewHandler(issuejob.HandlerOptions{
		Queries: queries,
		IssueTickets: func(ctx context.Context, cs gen.CheckoutSessionRow, suppressDelivery *bool) ([]gen.TicketRow, error) {
			var suppress bool
			if suppressDelivery != nil {
				suppress = *suppressDelivery
			} else {
				var err error
				suppress, err = hbil24.LegacyIssuanceSuppressDelivery(ctx, queries, cs)
				if err != nil {
					return nil, fmt.Errorf("resolve issuance delivery settings: %w", err)
				}
			}
			return ticketIssueHandler.IssueTicketsForCheckoutWithOptions(ctx, cs, htickets.IssuanceOptions{
				SuppressDelivery: suppress,
			})
		},
		Logger: logger,
	}))

	// checkout.convert_reservation: durable held→sold conversion for the webhook
	// path (PR2-27, feature #383). A minimal Handler is built here — only the
	// fields needed by convertReservationTx (reservationQueries, inventoryQueries,
	// pool) need to be non-nil; the rest are wired as nil/zero.
	convertHandler := hcheckout.New(
		nil,     // checkoutQ — not needed for conversion
		queries, // reservationQ
		queries, // inventoryQ
		nil,     // paymentIntentQ — not needed
		nil,     // refundQ — not needed
		nil,     // promoQ — not needed
		nil,     // tierQ — not needed
		nil,     // ticketQ — not needed
		nil,     // channelQ — not needed
		nil,     // orgQ — not needed
		pool,    // pool (TxStarter)
		logger,
		hcheckout.PricingRules{},
		"", "", // webhookStripeSecret, webhookAllPaySecret
		nil, nil, nil, // issueTickets, publishRefunded, publishRefundedV1
	)
	reg.Register(convertjob.JobType, convertjob.NewHandler(convertjob.HandlerOptions{
		ConvertFn: convertHandler.ConvertReservationTx,
		Logger:    logger,
	}))

	// tickets.backfill_ean13 mints the EAN-13 credential + platform barcode
	// for tickets issued before feature #502 wired that into issuance.
	// Feature #503, W1-B6b. Not self-scheduling — an operator/stand-setup
	// script enqueues it (repeatedly, if the batch is large); each run is
	// a bounded, idempotent pass.
	reg.Register(backfill.JobType, backfill.NewHandler(backfill.Options{
		Store:  backfill.NewPGStore(queries),
		Logger: logger,
	}))
}

// registerOpsWatchdogHandler registers the self-scheduling ops.watchdog job
// (internal/platform/opswatchdog). It always registers — unlike
// registerMediaGCHandler, there is no configuration state under which the
// watchdog should be entirely absent, since it degrades to a logging no-op
// notifier rather than needing a feature flag.
func registerOnboardingHandlers(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, notifier opsalert.Notifier, logger *slog.Logger) {
	svc := onboarding.New(onboarding.Options{
		Pool: pool, Notifier: notifier, Audit: audit.NewPGWriter(pool), Logger: logger, AdminURL: cfg.AppPublicURL,
		AdminTelegram: cfg.EventsTelegramBotToken != "",
	})
	reg.Register(onboarding.JobTypeNotify, svc.HandleNotify)
	// A new application reaches every platform admin personally through the
	// event-center bot (arena-bot polls its token, the worker only sends).
	var adminSender adminnotify.TelegramSender
	if cfg.EventsTelegramBotToken != "" {
		adminSender = salesnotify.NewTelegramSender(cfg.EventsTelegramBotToken, "")
	} else {
		logger.Warn("EVENTS_TELEGRAM_BOT_TOKEN is not set on arena-worker: platform admins get new applications by e-mail only")
	}
	tgHandler := adminnotify.NewTelegramHandler(adminSender, logger)
	reg.Register(adminnotify.JobTypeTelegram, tgHandler)
	// Legacy type: rows queued before the move to adminnotify have the same payload.
	reg.Register(onboarding.JobTypeAdminTelegram, tgHandler)
	reg.Register(adminnotify.JobTypeEmail, adminnotify.NewEmailHandler(buildEmailSender(cfg, logger), logger))
	reg.Register(onboarding.JobTypeSweep, onboarding.NewSweepHandler(svc, pool, logger))
	// Hall plan intake events (spec 64 section 3.2) reach the same administrators
	// through the same admin_notify jobs.
	reg.Register(venueplannotify.JobType, venueplannotify.NewHandler(venueplannotify.Options{
		Pool: pool, AppURL: cfg.AppPublicURL, Telegram: cfg.EventsTelegramBotToken != "", Logger: logger,
	}))
}

// registerVenuePlanGenerateHandler registers venue_plan.generate (spec 64 wave
// 2): the files of a hall plan intake go to the venue SVG generator. It always
// registers: without VENUE_GEN_URL / VENUE_GEN_TOKEN or without a media store
// the job sends the intake to an administrator with the reason no_generator,
// so an intake never waits in received.
func registerVenuePlanGenerateHandler(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, mediaRepo *mediastore.Repo, logger *slog.Logger) {
	g := buildVenueGenerator(cfg, logger)
	opts := venueplangenerate.Options{
		Pool: pool, Media: mediaRepo, Generator: g, Notifier: venueplannotify.Notifier{},
		Audit: audit.WithServiceActor(audit.NewPGWriter(pool)), Logger: logger,
	}
	reg.Register(venueplangenerate.JobType, venueplangenerate.NewHandler(opts))
	// The sweep sends an intake no step moved for 30 minutes to an administrator.
	reg.Register(venueplangenerate.JobTypeSweep, venueplangenerate.NewSweepHandler(opts))
	logger.Info("venue_plan.generate handler registered",
		"generator_configured", g != nil, "media_configured", mediaRepo != nil)
}

// registerContentTranslateHandler registers content.translate (spec 63 section
// 16.4). It always registers: without TRANSLATE_LLM_API_KEY the handler logs
// and completes without writing (the api refuses to enqueue then).
func registerContentTranslateHandler(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, logger *slog.Logger) {
	var tr contenttranslate.Translator
	if cfg.TranslateLLMAPIKey != "" {
		tr = contenttranslate.NewAnthropic(cfg.TranslateLLMAPIKey, cfg.TranslateLLMModel, cfg.TranslateLLMBaseURL, nil)
	}
	reg.Register(contenttranslate.JobType, contenttranslate.NewHandler(contenttranslate.Options{
		Store: contenttranslate.PGStore{DB: pool}, Translator: tr, Logger: logger,
	}))
	logger.Info("content.translate handler registered", "translator_configured", tr != nil)
}

// buildVenueGenerator returns the generator client, or nil (generator off).
// Exactly one of VENUE_GEN_URL / VENUE_GEN_TOKEN set is logged as a WARN that
// names the missing variable (never the token); both empty is an info line.
func buildVenueGenerator(cfg *config.Config, logger *slog.Logger) venueplangenerate.Generator {
	if cfg.VenueGenURL != "" && cfg.VenueGenToken != "" {
		return venueplangenerator.New(cfg.VenueGenURL, cfg.VenueGenToken)
	}
	if msg := cfg.VenueGenHalfConfigured(); msg != "" {
		logger.Warn("arena-worker: " + msg)
	} else {
		logger.Info("venue generator is off: VENUE_GEN_URL and VENUE_GEN_TOKEN are not set")
	}
	return nil
}

func registerOpsWatchdogHandler(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, notifier opsalert.Notifier, logger *slog.Logger) {
	reg.Register(opswatchdog.JobType, opswatchdog.NewHandler(opswatchdog.Options{
		Pool:             pool,
		Notifier:         notifier,
		Logger:           logger,
		Interval:         opswatchdog.DefaultInterval,
		Scheduler:        opswatchdog.NewPGScheduler(pool),
		HeartbeatHourUTC: cfg.OpsWatchdogHeartbeatHourUTC,
	}))
	logger.Info("ops.watchdog handler registered",
		"interval", opswatchdog.DefaultInterval.String(),
		"heartbeat_hour_utc", cfg.OpsWatchdogHeartbeatHourUTC,
	)
}

// registerEventWatchHandler registers the self-scheduling events.change_watch
// job (internal/platform/eventwatch): it tells the operator's Telegram group,
// through the sales bot, when an event is published and when a published
// event's name, poster, dates or prices change. It always registers; without
// SALES_TELEGRAM_BOT_TOKEN the sales notifier simply sends nothing.
func registerEventWatchHandler(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, notifier *salesnotify.Dispatcher, logger *slog.Logger) {
	reg.Register(eventwatch.JobType, eventwatch.NewHandler(eventwatch.Options{
		Pool:           pool,
		Announcer:      notifier,
		Logger:         logger,
		Interval:       eventwatch.DefaultInterval,
		StableFor:      eventwatch.DefaultStableFor,
		TicketsBaseURL: cfg.PublicTicketsBaseURL,
		Scheduler:      eventwatch.NewPGScheduler(pool),
	}))
	logger.Info("event change watch registered",
		"interval", eventwatch.DefaultInterval.String(), "stable_for", eventwatch.DefaultStableFor.String())
}

// registerContactFormHandler registers contact.organizer_message and
// contact.purge. contact.organizer_message is a buyer's
// message from the hosted page's "Write to the organizer" form, mailed to the
// channel's public e-mail (Reply-To = the buyer) and, when the organization
// keeps the switch on, posted to its own sales chat.
func registerContactFormHandler(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, notifier *salesnotify.Dispatcher, ops opsalert.Notifier, logger *slog.Logger) {
	var announcer contactform.Announcer
	if notifier != nil {
		announcer = notifier
	}
	reg.Register(contactform.JobType, contactform.New(contactform.Options{
		Pool:      pool,
		Sender:    buildEmailSender(cfg, logger),
		Announcer: announcer,
		Ops:       ops,
		Logger:    logger,
	}).Handle)
	// contact.purge deletes messages older than 90 days every hour, so a page
	// that stops receiving messages does not keep old ones forever.
	reg.Register(contactform.PurgeJobType, contactform.NewPurgeHandler(pool, logger))
}

// buildSalesNotifier builds the outbox leg that posts sales and refunds to
// organizers' Telegram groups. Without SALES_TELEGRAM_BOT_TOKEN it is a no-op.
func buildSalesNotifier(pool *pgxpool.Pool, cfg *config.Config, logger *slog.Logger) *salesnotify.Dispatcher {
	var sender salesnotify.Sender
	if cfg.SalesTelegramBotToken != "" {
		sender = salesnotify.NewTelegramSender(cfg.SalesTelegramBotToken, "")
	}
	logger.Info("sales notifier built", "telegram_configured", sender != nil, "events_bot", cfg.EventsTelegramBotUsername, "shop_delivery_buttons", cfg.ShopDeliveryButtonsEnabled)
	return salesnotify.NewDispatcher(salesnotify.NewPGStore(pool), sender, logger).
		WithAdNames(buildAdNames(pool, cfg, logger)).
		WithEventsBot(cfg.EventsTelegramBotUsername).
		WithDeliveryButtons(cfg.ShopDeliveryButtonsEnabled)
}

// buildMediaRepo opens the media storage backend and wraps it in a
// mediastore.Repo, or returns nil when MEDIA_BACKEND is unset or the backend
// cannot be opened. Never fatal: a worker that cannot reach media storage
// must still deliver tickets, run the sweeps and drain the outbox.
//
// SigningSecret mirrors arena-api (cmd/arena-api/main.go): the two processes
// must sign /v1/media-files/{id} with the SAME key, or a URL this worker
// puts in an e-mail is rejected by the API that serves it.
func buildMediaRepo(pool *pgxpool.Pool, cfg *config.Config, logger *slog.Logger) *mediastore.Repo {
	if cfg.MediaBackend == "" {
		logger.Info("media storage not configured (MEDIA_BACKEND not set)")
		return nil
	}
	st, err := storage.NewFromConfig(storage.Config{
		Backend:           storage.Backend(cfg.MediaBackend),
		LocalRoot:         cfg.MediaLocalRoot,
		S3Endpoint:        cfg.MediaS3Endpoint,
		S3Region:          cfg.MediaS3Region,
		S3Bucket:          cfg.MediaS3Bucket,
		S3AccessKeyID:     cfg.MediaS3AccessKeyID,
		S3SecretAccessKey: cfg.MediaS3SecretAccessKey,
		S3UsePathStyle:    cfg.MediaS3UsePathStyle,
	})
	if err != nil {
		logger.Error("media storage init failed", "error", err.Error())
		return nil
	}
	repo, err := mediastore.New(mediastore.Options{
		Pool:          pool,
		Storage:       st,
		SigningSecret: cfg.MediaSigningKey(),
		// The prerender job renders under the same one-at-a-time limit.
		VariantWorkers: cfg.MediaVariantWorkers,
	})
	if err != nil {
		logger.Error("media repo init failed", "error", err.Error())
		return nil
	}
	logger.Info("media storage configured", "backend", cfg.MediaBackend)
	return repo
}

// buildDeliveryMediaResolver adapts the shared media repo to the narrow
// resolver the ticket-delivery handler uses for the organizer logo and the
// event poster. A nil repo yields a nil resolver, which is exactly the
// pre-fix behaviour: platform logo in the e-mail, no poster on the PDF.
//
// The API's public origin is needed because the signed download path is
// host-relative and an e-mail <img src> must be absolute; it is the same
// value the API builds its own site-facing links on (API_PUBLIC_URL,
// falling back to APP_PUBLIC_URL). Unset is tolerated — the logo <img> is
// then simply dropped by the template rather than pointing nowhere.
func buildDeliveryMediaResolver(repo *mediastore.Repo, cfg *config.Config, logger *slog.Logger) delivery.MediaResolver {
	if repo == nil {
		return nil
	}
	base := cfg.APIPublicBaseURL()
	if base == "" {
		logger.Warn("ticket delivery: neither API_PUBLIC_URL nor APP_PUBLIC_URL is set; " +
			"the e-ticket PDF still embeds the organizer logo but the e-mail header cannot link to it")
	}
	return mediaresolver.New(repo, base, logger)
}

// buildDeliveryHandlerOptions assembles the ticket.deliver handler's
// dependencies. Extracted from registerBuiltinHandlers so the wiring —
// specifically, that Media is actually populated — is testable without a
// database: arena-worker is the ONLY process that renders live ticket
// e-mails, and it shipped with Media nil, so no organizer logo ever reached
// a real ticket.
func buildDeliveryHandlerOptions(cfg *config.Config, queries *gen.Queries, media delivery.MediaResolver, logger *slog.Logger) delivery.HandlerOptions {
	return delivery.HandlerOptions{
		TicketQueries:      queries,
		DeliveryJobQueries: queries,
		CredentialQueries:  queries,
		Sender:             buildEmailSender(cfg, logger),
		FromAddress:        coalesce(getEmailFrom(cfg), "tickets@arena.example.com"),
		TicketFromAddress:  cfg.TicketEmailFrom,
		Media:              media,
		TicketsBaseURL:     cfg.PublicTicketsBaseURL,
		ContactFormEnabled: cfg.ContactFormReady(),
		APIBaseURL:         cfg.APIPublicBaseURL(),
		Logger:             logger,
	}
}

// registerMediaGCHandler registers the media-gc worker handler when the
// media storage backend is configured. When MEDIA_BACKEND is unset the
// handler is not registered — any media-gc job sitting in the queue
// fails fast with worker.ErrUnknownJobType, surfacing the
// misconfiguration to operators instead of silently leaking bytes.
func registerMediaGCHandler(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, repo *mediastore.Repo, logger *slog.Logger) {
	if repo == nil {
		logger.Info("media-gc handler skipped (media storage not configured)")
		return
	}
	reg.Register(mediastore.JobType, mediastore.NewGCHandler(mediastore.GCHandlerOptions{
		Repo:   repo,
		Logger: logger,
	}))
	reg.Register(mediastore.RenderVariantsJobType, mediastore.NewRenderVariantsHandler(mediastore.RenderVariantsHandlerOptions{
		Repo:   repo,
		Logger: logger,
	}))
	logger.Info("media.render_variants handler registered", "widths", mediastore.PrerenderWidths)
	logger.Info("media-gc handler registered",
		"backend", cfg.MediaBackend,
		"retention", mediastore.DefaultRetention.String(),
	)

	// customer.import (feature #519) reads its uploaded export through the
	// same mediastore.Repo, so it shares this MEDIA_BACKEND-gated wiring
	// point rather than duplicating the storage.NewFromConfig call. No
	// HTTP endpoint enqueues this job yet — feature #520 builds the
	// create-import endpoint; until then a row inserted into worker_jobs
	// by hand (or a future admin tool) is the only producer.
	reg.Register(customerimport.JobType, customerimport.NewHandler(customerimport.Options{
		Pool:   pool,
		Media:  repo,
		Logger: logger,
	}))
	logger.Info("customer.import handler registered", "backend", cfg.MediaBackend)
}

// buildEmailSender returns an email.Sender appropriate for the current
// environment. EMAIL_MODE=smtp (required in production) returns an
// SMTPSender using the typed SMTP_* config values. Any other mode (or
// empty) returns a LogSender so development/CI environments work without
// an SMTP server.
func buildEmailSender(cfg *config.Config, logger *slog.Logger) email.Sender {
	if cfg.EmailMode == config.EmailModeSMTP {
		logger.Info("email: using SMTP sender", "host", cfg.SMTPHost, "from", cfg.SMTPFrom)
		return email.NewSMTPSender(email.SMTPConfig{
			Host:     cfg.SMTPHost,
			Port:     coalesce(cfg.SMTPPort, "587"),
			Username: cfg.SMTPUsername,
			Password: cfg.SMTPPassword,
			From:     coalesce(cfg.SMTPFrom, "tickets@arena.example.com"),
			UseTLS:   cfg.SMTPUseTLS,

			FromName:      cfg.EmailFromName,
			PlatformFroms: []string{cfg.TicketEmailFrom},
		})
	}
	logger.Info("email: EMAIL_MODE is not 'smtp'; using LogSender (emails logged, not sent)",
		"email_mode", string(cfg.EmailMode))
	return &email.LogSender{Logger: logger}
}

// getEmailFrom returns the canonical from-address from config.
func getEmailFrom(cfg *config.Config) string { return cfg.SMTPFrom }

// buildOutboxDispatcher constructs the Dispatcher for the outbox events loop
// based on cfg.OutboxMode.
//
//   - webhook  → WebhookDispatcher posting signed payloads to OUTBOX_WEBHOOK_URL.
//   - disabled → DisabledDispatcher; outboxLegs drops it from the fan-out, so
//     the other legs keep delivering.
//   - noop/"" → NoopDispatcher (dev/test only; rejected in production by PR-00).
func buildOutboxDispatcher(cfg *config.Config, logger *slog.Logger) outbox.Dispatcher {
	switch cfg.OutboxMode {
	case config.OutboxModeDisabled:
		logger.Info("outbox events dispatcher: OUTBOX_MODE=disabled; the generic webhook leg is off, Telegram, MACS and site webhooks still deliver")
		return outbox.DisabledDispatcher{}

	case config.OutboxModeWebhook:
		if cfg.OutboxWebhookURL == "" {
			// Config validation should have caught this. Fail-safe to noop.
			logger.Error("outbox: OUTBOX_MODE=webhook but OUTBOX_WEBHOOK_URL is empty; falling back to noop (check config)")
			return outbox.NoopDispatcher{}
		}
		d, err := outbox.NewWebhookDispatcher(outbox.WebhookDispatcherOptions{
			TargetURL:     cfg.OutboxWebhookURL,
			SigningSecret: []byte(cfg.OutboxSigningSecret),
		})
		if err != nil {
			logger.Error("outbox events dispatcher: failed to build webhook dispatcher; falling back to noop",
				"error", err.Error(),
			)
			return outbox.NoopDispatcher{}
		}
		logger.Info("outbox events dispatcher: OUTBOX_MODE=webhook",
			"webhook_url", cfg.OutboxWebhookURL,
			"signed", cfg.OutboxSigningSecret != "",
		)
		return d

	default: // OutboxModeNoop, "" — dev/test only; rejected in production by PR-00
		logger.Info("outbox events dispatcher: no webhook configured; using noop dispatcher (dev/test only)")
		return outbox.NoopDispatcher{}
	}
}

// coalesce returns the first non-empty argument.
func coalesce(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// buildBilling makes the collect and rate workers. The rater is nil, and the
// collector disabled, until the owner names the date X.
func buildBilling(pool *pgxpool.Pool, cfg *config.Config, logger *slog.Logger) (*billingcollect.Collector, *billingrate.Rater) {
	collector := billingcollect.New(gen.New(pool), billingcollect.Options{Since: cfg.BillingCollectSince, Logger: logger})
	if cfg.BillingCollectSince.IsZero() {
		return collector, nil
	}
	return collector, billingrate.New(pool, billingrate.Options{
		Since:   cfg.BillingCollectSince,
		Settler: billingcredits.NewSettler(billingcredits.Options{}),
		Logger:  logger,
	})
}

// billingAccelLeg turns a possibly nil accelerator into a leg; a nil one is
// an inert no-op (Dispatch on a nil *Accelerator answers nil).
func billingAccelLeg(a *billingaccel.Accelerator) outbox.Dispatcher { return a }

// Stable names of the outbox fan-out legs. They are stored in
// outbox_event_legs.leg: renaming one makes every pending event call that leg
// again.
const (
	legSalesNotify  = "sales_notify"
	legConversions  = "conversions"
	legWebhook      = "webhook"
	legMACS         = "macs"
	legBil24WP      = "bil24_wp"
	legBillingAccel = "billing_accel"
)

// outboxLegs returns the fan-out members in delivery order, leaving out any
// leg that is explicitly disabled. OUTBOX_MODE=disabled switches off only the
// generic OUTBOX_WEBHOOK_URL leg: kept inside the fan-out, its
// DisabledDispatcher would answer every event with ErrDispatchDisabled and
// the outbox would leave the row unprocessed, so MACS and the selling sites
// would never see their event marked done.
func outboxLegs(legs ...outbox.Leg) []outbox.Leg {
	out := make([]outbox.Leg, 0, len(legs))
	for _, l := range legs {
		if dm, ok := l.Dispatcher.(outbox.DisabledModeDispatcher); ok && dm.IsDisabled() {
			continue
		}
		out = append(out, l)
	}
	return out
}
