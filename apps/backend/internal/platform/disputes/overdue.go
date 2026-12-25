package disputes

// overdue.go: a dispute of the provider's API whose deadline passed and whose
// closing event never came. It counts as open, so nothing else ends it: the
// organizer can no longer answer or accept it, and every refund is refused.
//
//   - dispute.watch asks the provider about it now and then and applies the
//     answer as an ordinary provider event.
//   - When the provider cannot be asked (no answer, no key, the dispute is
//     unknown there), a platform superadmin records the outcome (SetOutcome).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

const (
	// noticeReread is the payment_dispute_notices key whose sent_at is the
	// time of the last question.
	noticeReread = "provider_reread"
	// rereadEvery is the pause between two questions about one dispute;
	// rereadEveryOld once the deadline is rereadOldAfter behind.
	rereadEvery    = 6 * time.Hour
	rereadEveryOld = 24 * time.Hour
	rereadOldAfter = 14 * 24 * time.Hour
	// rereadPerPass disputes are asked about in one pass of the watch.
	rereadPerPass = 5
	// rereadTimeout bounds one question.
	rereadTimeout = 10 * time.Second
)

// overdueSQL is true for an API dispute that is not decided although its
// deadline passed; $1 is now. A deadline arena guessed ('default') is none.
const overdueSQL = `(channel = 'api' AND provider_dispute_id IS NOT NULL
	AND state IN ('needs_response', 'draft_ready', 'submitted', 'under_review', 'expired')
	AND lower(provider_status) <> 'lost'
	AND (state = 'expired' OR (due_by < $1::timestamptz AND due_by_source <> 'default')))`

// rereadOverdue asks the provider about a few overdue disputes, the ones not
// asked for the longest time first. A failure is logged and repeated later.
func (s *Service) rereadOverdue(ctx context.Context, now time.Time) {
	if s.modules == nil {
		return
	}
	list, err := s.claimOverdue(ctx, now)
	if err != nil {
		s.logger.Warn("dispute watch: listing the overdue disputes failed", slog.String("error", err.Error()))
	}
	for _, d := range list {
		if ctx.Err() != nil {
			return
		}
		if err := s.reread(ctx, d, now); err != nil {
			s.logger.Warn("dispute watch: the provider was asked about an overdue dispute in vain",
				slog.String("dispute_id", d.ID.String()), slog.String("provider", d.Provider), slog.String("error", err.Error()))
		}
	}
}

// claimOverdue picks the disputes of this pass and stamps the question before
// it is asked, so parallel passes never ask twice.
func (s *Service) claimOverdue(ctx context.Context, now time.Time) ([]Dispute, error) {
	rows, err := s.db.Query(ctx, `WITH due AS (
			SELECT id AS dispute_id FROM payment_disputes
			LEFT JOIN payment_dispute_notices x ON x.dispute_id = id AND x.notice_key = $2
			WHERE `+overdueSQL+` AND (x.sent_at IS NULL OR x.sent_at <= $1::timestamptz -
			  CASE WHEN due_by < $1::timestamptz - make_interval(secs => $5) THEN make_interval(secs => $4) ELSE make_interval(secs => $3) END)
			ORDER BY x.sent_at NULLS FIRST, id LIMIT $6),
		asked AS (
			INSERT INTO payment_dispute_notices AS n (dispute_id, notice_key, sent_at) SELECT dispute_id, $2, $1::timestamptz FROM due
			ON CONFLICT (dispute_id, notice_key) DO UPDATE SET sent_at = EXCLUDED.sent_at WHERE n.sent_at < EXCLUDED.sent_at
			RETURNING dispute_id)
		SELECT `+disputeColumns+` FROM payment_disputes WHERE id IN (SELECT dispute_id FROM asked) ORDER BY id`,
		now, noticeReread, rereadEvery.Seconds(), rereadEveryOld.Seconds(), rereadOldAfter.Seconds(), rereadPerPass)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Dispute
	for rows.Next() {
		d, err := scanDispute(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, d)
	}
	return list, rows.Err()
}

// errNoProviderAPI: the dispute's configuration cannot ask the provider.
var errNoProviderAPI = errors.New("the payment configuration cannot read disputes")

// askProvider reads the dispute from its provider.
func (s *Service) askProvider(ctx context.Context, d Dispute) (payments.Dispute, error) {
	if d.ProviderDisputeID == nil {
		return payments.Dispute{}, payments.ErrDisputeNotFound
	}
	resp, err := s.responder(ctx, d)
	if err != nil {
		return payments.Dispute{}, err
	}
	if resp == nil {
		return payments.Dispute{}, errNoProviderAPI
	}
	cctx, cancel := context.WithTimeout(ctx, min(rereadTimeout, s.callTimeout))
	defer cancel()
	return resp.GetDispute(cctx, *d.ProviderDisputeID)
}

// reread asks the provider and applies news as an ordinary provider event.
func (s *Service) reread(ctx context.Context, d Dispute, now time.Time) error {
	pd, err := s.askProvider(ctx, d)
	if err != nil {
		return err
	}
	return s.applyReread(ctx, d, pd, now)
}

func (s *Service) applyReread(ctx context.Context, d Dispute, pd payments.Dispute, now time.Time) error {
	moved := pd.DueBy != nil && pd.DueBy.After(now)
	if status := strings.ToLower(pd.Status); !moved &&
		(status == "" || status == strings.ToLower(d.ProviderStatus) || strings.HasSuffix(status, "needs_response")) {
		return nil // still undecided: reopening it would only expire it again
	}
	due := int64(0)
	if pd.DueBy != nil {
		due = pd.DueBy.Unix()
	}
	res, err := s.RecordProviderEvent(ctx, RecordInput{OrgID: d.OrgID, ConfigID: d.ConfigID, Provider: d.Provider,
		Event: payments.NormalizedEvent{Kind: payments.EventDisputeUpdated, Type: "arena.reread",
			ProviderEventID: fmt.Sprintf("arena.reread.%s.%d", strings.ToLower(pd.Status), due), Dispute: &pd}})
	if err == nil && !res.Found {
		err = errors.New("the provider's dispute names no payment of the organization")
	}
	return err
}

// providerSilent asks the provider about an API dispute whose outcome is to be
// recorded by hand and returns why it could not say. When it did answer, the
// answer is applied and the hand-made outcome is refused.
func (s *Service) providerSilent(ctx context.Context, d Dispute) (string, error) {
	if ok, err := outcomeByHand(ctx, s.db, d, s.now()); err != nil {
		return "", err
	} else if !ok {
		return "", ErrOutcomeWrongChannel
	}
	pd, err := s.askProvider(ctx, d)
	switch {
	case err == nil:
		if aerr := s.applyReread(ctx, d, pd, s.now()); aerr != nil {
			s.logger.Warn("disputes: the provider's answer about an overdue dispute was not applied",
				slog.String("dispute_id", d.ID.String()), slog.String("error", aerr.Error()))
		}
		return "", ErrOutcomeWrongChannel
	case ctx.Err() != nil:
		return "", ctx.Err()
	case errors.Is(err, payments.ErrDisputeNotFound):
		return "dispute_unknown", nil
	case errors.Is(err, payments.ErrDisputeNotWritable), errors.Is(err, errNoProviderAPI):
		return "no_access", nil
	}
	s.logger.Warn("disputes: the provider did not answer about an overdue dispute",
		slog.String("dispute_id", d.ID.String()), slog.String("error", err.Error()))
	return "unavailable", nil
}

// outcomeByHand reports whether staff may record the outcome of an API
// dispute: its deadline passed and the provider never told the decision, or
// the decision it has was recorded by staff and is being corrected.
func outcomeByHand(ctx context.Context, q querier, d Dispute, now time.Time) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT `+overdueSQL+` OR (channel = 'api' AND state = 'closed' AND COALESCE(
			(SELECT e.payload ? 'outcome_set' FROM payment_dispute_events e
			 WHERE e.dispute_id = payment_disputes.id AND (e.kind = 'provider_event' OR e.payload ? 'outcome_set')
			 ORDER BY e.created_at DESC, e.id DESC LIMIT 1), false))
		FROM payment_disputes WHERE id = $2`, now, d.ID).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNotFound
	}
	return ok, err
}
