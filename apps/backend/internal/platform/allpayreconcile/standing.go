package allpayreconcile

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
)

const (
	// StalledAfter is how long a configuration may go without one window read
	// completely before the operator is told.
	StalledAfter = 24 * time.Hour
	// StandingRenotify: an alert about a configuration is repeated this rarely
	// while its cause lasts.
	StandingRenotify = 24 * time.Hour

	// Prefixes of the fingerprints; the organization and the configuration
	// follow.
	StalledAlertPrefix  = "allpay_reconcile_stalled"
	TestModeAlertPrefix = "allpay_live_in_test_mode"
)

// StandingAlerter keeps one open alert per configuration and cause, repeats it
// at its own interval and closes it (opswatchdog.AlertEngine).
type StandingAlerter interface {
	BeginPass()
	Raise(ctx context.Context, in opswatchdog.AlertInput) error
	Resolve(ctx context.Context, fingerprint, title string) error
}

// reportMode tells the operator that the login of a live configuration is in
// test mode at AllPay: every payment page is then refused
// (allpay.Adapter.CreateCheckoutSession), and the organization sells nothing
// until somebody turns the switch off. nil: AllPay did not say, nothing changes.
func (r *Reconciler) reportMode(ctx context.Context, cfg Config, test *bool, log *slog.Logger) {
	if test == nil {
		return
	}
	fingerprint := standingFingerprint(TestModeAlertPrefix, cfg)
	if !*test {
		logStanding(r.o.Standing.Resolve(ctx, fingerprint,
			"the live AllPay configuration "+cfg.ID.String()+" is out of test mode"), log)
		return
	}
	log.Error("allpay reconcile: a live AllPay configuration is in test mode; no buyer can pay",
		"event", "allpay_live_in_test_mode")
	logStanding(r.o.Standing.Raise(ctx, opswatchdog.AlertInput{
		Fingerprint: fingerprint,
		Severity:    "critical",
		Title:       "Live AllPay configuration is in test mode, sales are blocked",
		Details: map[string]any{
			"org_id":    cfg.OrgID.String(),
			"config_id": cfg.ID.String(),
			"what_to_do": "AllPay app, Settings, Integrations, My sites: switch Test mode off for this integration. " +
				"Then press Check again in the payment settings",
		},
	}), log)
}

// reportStalled tells the operator about a configuration without a complete
// window for StalledAfter, whatever the reason (refused credentials, an answer
// that cannot be read, no answer), and closes the alert after the next
// complete window.
func (r *Reconciler) reportStalled(ctx context.Context, cfg Config, got readResult, readErr error, log *slog.Logger) {
	fingerprint := standingFingerprint(StalledAlertPrefix, cfg)
	if got.complete {
		logStanding(r.o.Standing.Resolve(ctx, fingerprint,
			"the AllPay transactions of configuration "+cfg.ID.String()+" are read again"), log)
		return
	}
	if cfg.CompleteAt.IsZero() || r.o.Now().Sub(cfg.CompleteAt) <= StalledAfter {
		return
	}
	lastError := cfg.LastError
	if readErr != nil {
		lastError = cleanError(readErr)
	}
	if lastError == "" {
		lastError = "none, the reading did not get to the end of a window"
	}
	logStanding(r.o.Standing.Raise(ctx, opswatchdog.AlertInput{
		Fingerprint: fingerprint,
		Severity:    "high",
		Title:       "AllPay transactions are not read for more than a day",
		Details: map[string]any{
			"org_id":     cfg.OrgID.String(),
			"config_id":  cfg.ID.String(),
			"mode":       cfg.Mode,
			"since":      cfg.CompleteAt.UTC().Format(time.RFC3339),
			"last_error": lastError,
		},
	}), log)
}

func standingFingerprint(prefix string, cfg Config) string {
	return fmt.Sprintf("%s:%s:%s", prefix, cfg.OrgID, cfg.ID)
}

// logStanding: an alert that cannot be stored never stops the reading; the
// next pass raises it again.
func logStanding(err error, log *slog.Logger) {
	if err != nil {
		log.Warn("allpay reconcile: the alert about the configuration was not stored", "error", err.Error())
	}
}
