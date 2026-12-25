package adminnotify

// date_gone.go - the owners' notice about a payment that arrived after the
// date was cancelled (package dategone): the order is paid, no tickets were
// issued, arena returns nothing by itself and the organizer decides.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
)

// KindPaymentAfterCancel names the notice in the e-mail job.
const KindPaymentAfterCancel = "payment_after_cancel"

// Values of late_payments.organizer_notice (migration 0266).
const (
	noticeSent        = "sent"
	noticeUnreachable = "unreachable"
)

// PaymentAfterCancelOptions tunes the notice job.
type PaymentAfterCancelOptions struct {
	Options
	// EventCenterURL is the web event center; empty leaves the link out.
	EventCenterURL string
}

// NewPaymentAfterCancelHandler is the worker handler of
// latepayment.JobTypeOrganizerNotice. In one transaction it claims the
// late_payments row and queues one e-mail and the Telegram messages of every
// owner, so the owners are told once however often the job runs. With nobody
// to tell it marks the row unreachable and ops.watchdog alerts the operator.
func NewPaymentAfterCancelHandler(pool interface {
	Begin(context.Context) (pgx.Tx, error)
}, opts PaymentAfterCancelOptions) func(context.Context, []byte) error {
	return func(ctx context.Context, payload []byte) error {
		var p latepayment.JobPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return nil // a payload nobody can read is never going to work
		}
		id, err := uuid.Parse(p.PaymentIntentID)
		if err != nil {
			return nil
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("adminnotify: begin: %w", err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		if err := notifyPaymentAfterCancelTx(ctx, tx, id, opts); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
}

func notifyPaymentAfterCancelTx(ctx context.Context, tx pgx.Tx, paymentID uuid.UUID, opts PaymentAfterCancelOptions) error {
	var (
		orgID, orderID             uuid.UUID
		number, amount             int64
		currency, org, event, zone string
		start                      time.Time
	)
	err := tx.QueryRow(ctx, `
		SELECT lp.org_id, o.id, o.system_id, lp.amount, lp.currency, org.name, e.name, s.start_at, COALESCE(v.timezone, '')
		  FROM late_payments lp
		  JOIN orders o          ON o.id = lp.order_id
		  JOIN organizations org ON org.id = lp.org_id
		  JOIN sessions s        ON s.id = o.session_id
		  JOIN events e          ON e.id = s.event_id
		  LEFT JOIN venues v     ON v.id = s.venue_id
		 WHERE lp.payment_intent_id = $1 AND lp.outcome = $2 AND lp.organizer_notice = ''
		   FOR UPDATE OF lp`, paymentID, latepayment.OutcomeOrganizerDecides).
		Scan(&orgID, &orderID, &number, &amount, &currency, &org, &event, &start, &zone)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // told already
	}
	if err != nil {
		return fmt.Errorf("adminnotify: read the payment: %w", err)
	}
	owners, err := OwnerRecipients(ctx, tx, orgID)
	if err != nil {
		return fmt.Errorf("adminnotify: load owners: %w", err)
	}
	reachable := owners[:0]
	for _, o := range owners {
		// A chat counts only when this process can write to it.
		if strings.TrimSpace(o.Email) != "" || (opts.Telegram && len(o.Chats) > 0) {
			reachable = append(reachable, o)
		}
	}
	state := noticeSent
	if len(reachable) == 0 {
		state = noticeUnreachable
	}
	msg := PaymentAfterCancelMessage(PaymentAfterCancel{
		OrgID: orgID, OrgName: org, OrderID: orderID, OrderNumber: number, Event: event, Start: inZone(start, zone),
		Amount: opsalert.FormatMinorUnits(amount, currency), EventCenterURL: opts.EventCenterURL,
	})
	if _, err := FanoutTo(ctx, tx, reachable, msg, opts.Options); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE late_payments SET organizer_notice = $2 WHERE payment_intent_id = $1`, paymentID, state); err != nil {
		return fmt.Errorf("adminnotify: mark the notice: %w", err)
	}
	return nil
}

// PaymentAfterCancel is what the notice says.
type PaymentAfterCancel struct {
	OrgID, OrderID uuid.UUID
	OrgName        string
	OrderNumber    int64
	Event          string
	// Start is the session start on the venue's clock, Amount the whole
	// payment, both ready to print.
	Start, Amount  string
	EventCenterURL string
}

// PaymentAfterCancelMessage words the notice. No data of the buyer goes in.
func PaymentAfterCancelMessage(p PaymentAfterCancel) Message {
	msg := Message{
		Kind:  KindPaymentAfterCancel,
		Icon:  "⚠️",
		Title: "Оплата пришла после отмены сеанса, билеты не выпущены",
		Details: []string{
			"Организация: " + strings.TrimSpace(p.OrgName),
			"Мероприятие: " + strings.TrimSpace(p.Event) + ", " + p.Start,
			"Заказ: " + strconv.FormatInt(p.OrderNumber, 10),
			"Оплачено: " + p.Amount,
			"Деньги сами покупателю не вернутся. Мы написали ему, что вы с ним свяжетесь.",
		},
		ButtonLabel: "Открыть заказ",
	}
	if base := strings.TrimRight(strings.TrimSpace(p.EventCenterURL), "/"); base != "" {
		msg.WhatToDo = "Решите, возвращать ли оплату. Кнопка возврата — в карточке заказа:"
		msg.Link = base + "/o/" + p.OrgID.String() + "/orders/" + p.OrderID.String()
	} else {
		msg.WhatToDo = "Решите, возвращать ли оплату. Кнопка возврата — в карточке заказа."
	}
	return msg
}

// inZone prints a moment on the venue's clock, Madrid when it has none.
func inZone(at time.Time, zone string) string {
	loc, err := time.LoadLocation(zone)
	if zone == "" || err != nil {
		if loc, err = time.LoadLocation("Europe/Madrid"); err != nil {
			return at.UTC().Format("02.01.2006 15:04") + " UTC" // allow:timeformat
		}
	}
	return at.In(loc).Format("02.01.2006 15:04") // allow:timeformat
}
