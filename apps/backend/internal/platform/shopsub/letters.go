package shopsub

// letters.go — queuing the subscription letters (spec 73 §7, stage S7b).
//
// Every letter is one shop_subscription.email job whose payload names ids
// only (never a code, a token, a card or an address). The job's key is
// (subscription, kind, purpose, event): the journal entry of a status change,
// the attempt of a payment or a payment link, the cycle of a reminder. The
// letter job (delivery/shop_sub_email.go) records a sent letter in the
// journal (letter_sent) under that key and never sends one key twice.
//
// Queuing happens on the caller's transaction behind a SAVEPOINT: a letter
// that cannot be queued is logged and dropped, it never rolls a payment back
// (AGENTS.md: best-effort writes inside a money transaction).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Letter kinds of the subscription (spec 73 §7) besides EmailKindCode and
// EmailKindLogin.
const (
	EmailKindCreated   = "sub_created"
	EmailKindUpcoming  = "sub_upcoming"
	EmailKindPaid      = "sub_paid"
	EmailKindPayLink   = "sub_pay_link"
	EmailKindPaused    = "sub_paused"
	EmailKindCancelled = "sub_cancelled"
	EmailKindResumed   = "sub_resumed"
	// EmailKindPaymentFailed: a card refusal with a retry ahead (§6.1); keyed
	// on the refused attempt, the retry date rides its letter_queued entry.
	EmailKindPaymentFailed = "sub_payment_failed"
	// EmailKindCardChanged: a new card was saved pending (§3.3); keyed on
	// the card_saved journal entry.
	EmailKindCardChanged = "sub_card_changed"
	// EmailKindCardExpiring: 30 days before the active card's expiry; keyed
	// on the card.
	EmailKindCardExpiring = "sub_card_expiring"
	// EmailKindSkipped: a month skipped or a skip taken back; keyed on the
	// skipped / unskipped journal entry.
	EmailKindSkipped = "sub_skipped"
	// EmailKindBlocked: a month blocked for a reason the buyer can act on
	// (§6.5, §3.6); keyed on the cycle with the reason as the purpose, so the
	// hourly out-of-stock retries do not mail again.
	EmailKindBlocked = "sub_blocked"
	// EmailKindItemReplaced: an operator replaced a position of one month's
	// box (spec 73 §6.5); keyed on the cycle_item_replaced journal entry.
	EmailKindItemReplaced = "sub_item_replaced"
	// EmailKindUnpaidChat is not a letter: the organizer's own sales chats
	// are told that a subscription was paused unpaid (spec 73 §6.1 step 5).
	// It rides the same job so it is sent at most once per event too.
	EmailKindUnpaidChat = "sub_unpaid_chat"
)

// PurposeReminder marks the reminder of a payment link (spec 73 §7): its own
// key, and the letter job checks the link is still open before sending.
const PurposeReminder = "reminder"

// Journal entries of the letters.
const (
	// EventLetterSent: the letter job sent the letter of a key.
	EventLetterSent = "letter_sent"
	// EventLetterUnconfirmed: the mail server got the letter of a key and
	// never answered; it is not sent again by itself.
	EventLetterUnconfirmed = "letter_unconfirmed"
	// EventLetterQueued: the sweep queued the 5-day reminder of a cycle.
	EventLetterQueued = "letter_queued"
)

// UpcomingLead is how long before a cycle's charge its reminder goes out.
const UpcomingLead = 5 * 24 * time.Hour

// CardExpiringLead is how long before a card's expiry its letter goes out.
const CardExpiringLead = 30 * 24 * time.Hour

// BuyerBlockReason tells whether a block is one the buyer is told about
// (spec 73 §7 sub_blocked: goods, country, age; and an address arena cannot
// ship to). Merchant-side blocks (configuration, module, shop, limits) are
// the organizer's and the operator's.
func BuyerBlockReason(reason string) bool {
	switch reason {
	case BlockOutOfStock, BlockCountryNotAllowed, BlockAgeReconfirm, BlockInvalidAddress:
		return true
	}
	return false
}

// payLinkReminderBefore: a payment link's reminder goes out this long
// before the link ends, when the link lives longer than that.
const payLinkReminderBefore = 24 * time.Hour

// LetterPayload is the payload of every shop_subscription.email job.
type LetterPayload = AccessLetterPayload

// LetterKey is the once-only key of a letter: kind, purpose and the event
// (or the code or sign-in request it carries).
func LetterKey(p LetterPayload) string {
	ref := p.EventID
	switch {
	case ref != "":
	case p.CodeID != "":
		ref = "code:" + p.CodeID
	case p.LoginID != "":
		ref = "login:" + p.LoginID
	}
	return p.Kind + "/" + p.Purpose + "/" + ref
}

const insertLetterJob = `INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
VALUES ($1, $2::jsonb, $3, 'pending', COALESCE($4::timestamptz, now()))`

// insertLetter inserts one letter job on db (no savepoint of its own).
func insertLetter(ctx context.Context, db gen.DBTX, p LetterPayload, at *time.Time) error {
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = db.Exec(ctx, insertLetterJob, JobEmail, body, emailMaxAttempts, at)
	return err
}

// queueLetterTx queues one letter on tx behind a SAVEPOINT; at, when set,
// delays it. A failure is logged and swallowed.
func queueLetterTx(ctx context.Context, tx pgx.Tx, p LetterPayload, at *time.Time) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		slog.Default().Error("shop subscription: no savepoint for a letter; it is not queued",
			slog.String("kind", p.Kind), slog.String("subscription_id", p.SubscriptionID), slog.String("error", err.Error()))
		return
	}
	if err := insertLetter(ctx, sp, p, at); err != nil {
		_ = sp.Rollback(ctx)
		slog.Default().Error("shop subscription: a letter could not be queued; nothing else is affected",
			slog.String("kind", p.Kind), slog.String("subscription_id", p.SubscriptionID), slog.String("error", err.Error()))
		return
	}
	if err := sp.Commit(ctx); err != nil {
		slog.Default().Error("shop subscription: could not release a letter savepoint",
			slog.String("kind", p.Kind), slog.String("error", err.Error()))
	}
}

// queueStatusLettersTx queues what a status change tells the buyer (and the
// organizer): sub_paused (plus the sales-chat message for an unpaid pause),
// sub_cancelled, sub_resumed. eventID is the journal entry of the change.
func queueStatusLettersTx(ctx context.Context, tx pgx.Tx, cur, next gen.ShopSubscriptionRow, reason string, eventID uuid.UUID) {
	if cur.Status == next.Status {
		return
	}
	base := LetterPayload{SubscriptionID: next.ID.String(), OrgID: next.OrgID.String(), EventID: eventID.String()}
	queue := func(kind string) {
		p := base
		p.Kind = kind
		queueLetterTx(ctx, tx, p, nil)
	}
	switch next.Status {
	case StatusPaused:
		queue(EmailKindPaused)
		if reason == "unpaid" {
			queue(EmailKindUnpaidChat)
		}
	case StatusActive:
		if cur.Status == StatusPaused || cur.Status == StatusCancelled {
			queue(EmailKindResumed)
		}
	}
}

// queueCancelledLetterTx queues sub_cancelled on the payments_stopped entry
// of a cancellation, which says what happened to the payments already
// started (spec 73 §6.2, §7).
func queueCancelledLetterTx(ctx context.Context, tx pgx.Tx, sub gen.ShopSubscriptionRow, eventID uuid.UUID) {
	queueEventLetterTx(ctx, tx, sub, EmailKindCancelled, eventID)
}

// queuePaidLetterTx queues the letter of a paid cycle: sub_created for the
// first one, sub_paid for every later one; keyed on the attempt.
func queuePaidLetterTx(ctx context.Context, tx pgx.Tx, sub gen.ShopSubscriptionRow, cycle gen.ShopSubscriptionCycleRow, chargeID uuid.UUID) {
	kind := EmailKindPaid
	if cycle.CycleNo == 1 {
		kind = EmailKindCreated
	}
	queueLetterTx(ctx, tx, LetterPayload{Kind: kind, SubscriptionID: sub.ID.String(), OrgID: sub.OrgID.String(),
		EventID: chargeID.String()}, nil)
}

// queuePayLinkLettersTx queues the letter of a payment link the buyer did
// not open themselves, and its reminder a day before the link ends.
func queuePayLinkLettersTx(ctx context.Context, tx pgx.Tx, subscriptionID, orgID, chargeID uuid.UUID, linkEnds *time.Time, now time.Time) {
	p := LetterPayload{Kind: EmailKindPayLink, SubscriptionID: subscriptionID.String(), OrgID: orgID.String(),
		EventID: chargeID.String()}
	queueLetterTx(ctx, tx, p, nil)
	if linkEnds == nil {
		return
	}
	at := linkEnds.Add(-payLinkReminderBefore)
	if at.Before(now.Add(time.Hour)) {
		return // the link is too short for a reminder
	}
	p.Purpose = PurposeReminder
	queueLetterTx(ctx, tx, p, &at)
}

// queueOnceTx queues a letter whose trigger repeats (a sweep step, an hourly
// re-block): a letter_queued entry under its key keeps it to one job, and
// data is journaled with it for the letter to read. Everything runs behind a
// SAVEPOINT; a failure is logged and the caller's transaction goes on.
func queueOnceTx(ctx context.Context, tx pgx.Tx, subscriptionID uuid.UUID, p LetterPayload, data map[string]any) bool {
	sp, err := tx.Begin(ctx)
	if err != nil {
		slog.Default().Error("shop subscription: no savepoint for a letter; it is not queued",
			slog.String("kind", p.Kind), slog.String("error", err.Error()))
		return false
	}
	key := LetterKey(p)
	queued, err := func() (bool, error) {
		if done, err := LetterSentTx(ctx, sp, subscriptionID, EventLetterQueued, key); err != nil || done {
			return false, err
		}
		d := map[string]any{"key": key, "letter": p.Kind}
		for k, v := range data {
			d[k] = v
		}
		if err := Append(ctx, gen.New(sp), Event{SubscriptionID: subscriptionID, Kind: EventLetterQueued,
			Actor: Actor{Type: ActorSystem}, Data: d}); err != nil {
			return false, err
		}
		// The job and its marker commit together or not at all: a marker
		// without a job would silence the letter for good.
		if err := insertLetter(ctx, sp, p, nil); err != nil {
			return false, err
		}
		return true, nil
	}()
	if err != nil {
		_ = sp.Rollback(ctx)
		slog.Default().Error("shop subscription: a letter could not be queued; nothing else is affected",
			slog.String("kind", p.Kind), slog.String("subscription_id", subscriptionID.String()), slog.String("error", err.Error()))
		return false
	}
	if err := sp.Commit(ctx); err != nil {
		slog.Default().Error("shop subscription: could not release a letter savepoint", slog.String("kind", p.Kind),
			slog.String("error", err.Error()))
		return false
	}
	return queued
}

// queueEventLetterTx queues the letter of one journal entry (eventID).
func queueEventLetterTx(ctx context.Context, tx pgx.Tx, sub gen.ShopSubscriptionRow, kind string, eventID uuid.UUID) {
	queueLetterTx(ctx, tx, LetterPayload{Kind: kind, SubscriptionID: sub.ID.String(), OrgID: sub.OrgID.String(),
		EventID: eventID.String()}, nil)
}

// queueBlockedLetterTx queues sub_blocked once per cycle and reason.
func queueBlockedLetterTx(ctx context.Context, tx pgx.Tx, cycle gen.ShopSubscriptionCycleRow, reason string) {
	if !BuyerBlockReason(reason) {
		return
	}
	var org uuid.UUID
	sp, err := tx.Begin(ctx)
	if err != nil {
		return
	}
	err = sp.QueryRow(ctx, `SELECT org_id FROM shop_subscriptions WHERE id = $1`, cycle.SubscriptionID).Scan(&org)
	_ = sp.Rollback(ctx)
	if err != nil {
		slog.Default().Error("shop subscription: the blocked letter could not find its organization",
			slog.String("cycle_id", cycle.ID.String()), slog.String("error", err.Error()))
		return
	}
	queueOnceTx(ctx, tx, cycle.SubscriptionID, LetterPayload{Kind: EmailKindBlocked, SubscriptionID: cycle.SubscriptionID.String(),
		OrgID: org.String(), EventID: cycle.ID.String(), Purpose: reason}, map[string]any{"cycle_no": cycle.CycleNo})
}

// queuePaymentFailedLetterTx queues sub_payment_failed for a refused attempt
// with a retry ahead.
func queuePaymentFailedLetterTx(ctx context.Context, tx pgx.Tx, sub gen.ShopSubscriptionRow, chargeID uuid.UUID, retryAt time.Time) {
	queueOnceTx(ctx, tx, sub.ID, LetterPayload{Kind: EmailKindPaymentFailed, SubscriptionID: sub.ID.String(),
		OrgID: sub.OrgID.String(), EventID: chargeID.String()}, map[string]any{"retry_at": retryAt.UTC()})
}

// QueuedLetterData reads the data journaled with a letter's letter_queued
// entry (nil when there is none).
func QueuedLetterData(ctx context.Context, db gen.DBTX, subscriptionID uuid.UUID, key string) (map[string]any, error) {
	var raw []byte
	err := db.QueryRow(ctx, `SELECT data FROM shop_subscription_events
WHERE subscription_id = $1 AND kind = $2 AND data->>'key' = $3 ORDER BY seq LIMIT 1`, subscriptionID, EventLetterQueued, key).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var d map[string]any
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, err
	}
	return d, nil
}

const letterSentExists = `SELECT EXISTS (SELECT 1 FROM shop_subscription_events
WHERE subscription_id = $1 AND kind = $2 AND data->>'key' = $3)`

// LetterSentTx tells whether the letter of key was sent (or the 5-day
// reminder of key queued: kind EventLetterQueued).
func LetterSentTx(ctx context.Context, db gen.DBTX, subscriptionID uuid.UUID, kind, key string) (bool, error) {
	var done bool
	err := db.QueryRow(ctx, letterSentExists, subscriptionID, kind, key).Scan(&done)
	return done, err
}

// LockLetterTx serializes the senders of one key until tx ends.
func LockLetterTx(ctx context.Context, tx pgx.Tx, subscriptionID uuid.UUID, key string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('shop_subscription_letter:' || $1::text || ':' || $2, 0))`,
		subscriptionID, key)
	return err
}

// RecordLetterSentTx journals a sent letter (or chat message) under its key.
func RecordLetterSentTx(ctx context.Context, tx pgx.Tx, subscriptionID uuid.UUID, p LetterPayload) error {
	return recordLetterTx(ctx, tx, subscriptionID, EventLetterSent, p)
}

// RecordLetterUnconfirmedTx journals a letter the mail server got and never
// answered for.
func RecordLetterUnconfirmedTx(ctx context.Context, tx pgx.Tx, subscriptionID uuid.UUID, p LetterPayload) error {
	return recordLetterTx(ctx, tx, subscriptionID, EventLetterUnconfirmed, p)
}

func recordLetterTx(ctx context.Context, tx pgx.Tx, subscriptionID uuid.UUID, kind string, p LetterPayload) error {
	return Append(ctx, gen.New(tx), Event{SubscriptionID: subscriptionID, Kind: kind, Actor: Actor{Type: ActorSystem},
		Data: map[string]any{"key": LetterKey(p), "letter": p.Kind}})
}

// OrderReceipt is the receipt state of an attempt's order (spec 73 §6.6):
// status and an https link, "" when there is none.
func OrderReceipt(o gen.ShopOrderRow) (status, link string) {
	return receiptOf(o)
}

// LoginLinkURL is the page a sign-in letter links to: the requested page or
// <storefront>/subscription, with ?login=<token>.
func LoginLinkURL(storefront, page, token string) string {
	target := strings.TrimSpace(page)
	if target == "" {
		base := strings.TrimRight(strings.TrimSpace(storefront), "/")
		if base == "" {
			return ""
		}
		target = base + "/subscription"
	}
	u, err := url.Parse(target)
	if err != nil {
		return ""
	}
	q := u.Query()
	q.Set("login", token)
	u.RawQuery = q.Encode()
	u.Fragment, u.RawFragment = "", ""
	return u.String()
}

// ─────────────────────────────────────────────────────────────────────────────
// The 5-day reminder (sweep step 2).
// ─────────────────────────────────────────────────────────────────────────────

const listUpcomingReminders = `SELECT c.id, c.subscription_id, s.org_id
FROM   shop_subscription_cycles c
JOIN   shop_subscriptions s ON s.id = c.subscription_id
WHERE  c.state = 'scheduled' AND s.status = 'active'
  AND  c.charge_at > now() AND c.charge_at <= now() + $1::interval
  AND  NOT EXISTS (SELECT 1 FROM shop_subscription_events e
                   WHERE e.subscription_id = c.subscription_id AND e.kind = 'letter_queued'
                     AND e.data->>'key' = 'sub_upcoming/' || '/' || c.id::text)
ORDER  BY c.charge_at
LIMIT  $2`

// runReminders queues the 5-day reminder of every scheduled cycle that has
// none yet, each under its subscription's lock.
func (w *Sweeper) runReminders(ctx context.Context, st *SweepStats) error {
	rows, err := w.db().Query(ctx, listUpcomingReminders, UpcomingLead, w.o.Batch)
	if err != nil {
		return err
	}
	type due struct{ cycle, sub, org uuid.UUID }
	var list []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.cycle, &d.sub, &d.org); err != nil {
			rows.Close()
			return err
		}
		list = append(list, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, d := range list {
		if err := w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
			q := gen.New(tx)
			sub, err := lockSubscription(ctx, q, d.sub, d.org)
			if err != nil {
				return err
			}
			cycle, err := q.GetShopSubscriptionCycle(ctx, d.cycle, sub.ID)
			if err != nil {
				return err
			}
			if sub.Status != StatusActive || cycle.State != CycleScheduled {
				return nil
			}
			p := LetterPayload{Kind: EmailKindUpcoming, SubscriptionID: sub.ID.String(), OrgID: sub.OrgID.String(), EventID: cycle.ID.String()}
			if queueOnceTx(ctx, tx, sub.ID, p, map[string]any{"cycle_no": cycle.CycleNo}) {
				st.Reminders++
			}
			return nil
		}); err != nil {
			st.Failed++
			w.o.Logger.Error("shop subscription: queuing a reminder failed",
				slog.String("cycle_id", d.cycle.String()), slog.String("error", fmt.Sprint(err)))
		}
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// The card-expiry letter (sweep step 2b).
// ─────────────────────────────────────────────────────────────────────────────

// listExpiringCards: active cards of running subscriptions whose expiry
// (valid through the end of the MMYY month) falls within the lead and whose
// letter is not queued yet.
const listExpiringCards = `SELECT c.id, c.subscription_id, s.org_id
FROM   shop_subscription_cards c
JOIN   shop_subscriptions s ON s.id = c.subscription_id
WHERE  c.state = 'active' AND s.status IN ('active','past_due')
  AND  (CASE WHEN c.card_exp ~ '^(0[1-9]|1[0-2])[0-9]{2}$'
             THEN make_date(2000 + substr(c.card_exp, 3, 2)::int, substr(c.card_exp, 1, 2)::int, 1) + interval '1 month'
        END) BETWEEN now() AND now() + $1::interval
  AND  NOT EXISTS (SELECT 1 FROM shop_subscription_cards p
                   WHERE p.subscription_id = c.subscription_id AND p.state = 'pending')
  AND  NOT EXISTS (SELECT 1 FROM shop_subscription_events e
                   WHERE e.subscription_id = c.subscription_id AND e.kind = 'letter_queued'
                     AND e.data->>'key' = 'sub_card_expiring/' || '/' || c.id::text)
LIMIT  $2`

// runCardExpiry queues sub_card_expiring once per active card.
func (w *Sweeper) runCardExpiry(ctx context.Context, st *SweepStats) error {
	rows, err := w.db().Query(ctx, listExpiringCards, CardExpiringLead, w.o.Batch)
	if err != nil {
		return err
	}
	type due struct{ card, sub, org uuid.UUID }
	var list []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.card, &d.sub, &d.org); err != nil {
			rows.Close()
			return err
		}
		list = append(list, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, d := range list {
		if err := w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
			q := gen.New(tx)
			sub, err := lockSubscription(ctx, q, d.sub, d.org)
			if err != nil {
				return err
			}
			card, err := q.GetShopSubscriptionCard(ctx, d.card, sub.ID)
			if err != nil {
				return err
			}
			if card.State != CardActive {
				return nil
			}
			// A new card waits for the next charge: the expiring one is not
			// the card that will be charged.
			if _, err := q.GetShopSubscriptionCardInState(ctx, sub.ID, CardPending); err == nil {
				return nil
			} else if !isNoRows(err) {
				return err
			}
			if queueOnceTx(ctx, tx, sub.ID, LetterPayload{Kind: EmailKindCardExpiring, SubscriptionID: sub.ID.String(),
				OrgID: sub.OrgID.String(), EventID: card.ID.String()}, map[string]any{"card_exp": card.CardExp}) {
				st.Reminders++
			}
			return nil
		}); err != nil {
			st.Failed++
			w.o.Logger.Error("shop subscription: queuing a card-expiry letter failed",
				slog.String("card_id", d.card.String()), slog.String("error", fmt.Sprint(err)))
		}
	}
	return nil
}

// lastRefusal is the latest refused card attempt of a month.
func lastRefusal(attempts []gen.ShopSubscriptionChargeRow) (uuid.UUID, bool) {
	for i := len(attempts) - 1; i >= 0; i-- {
		if failedTokenState(attempts[i]) {
			return attempts[i].ID, true
		}
	}
	return uuid.Nil, false
}
