// shop_sub_email.go — the shop_subscription.email worker job: the letters of
// a shop subscription (spec 08_architecture/73_shop_subscription_execution_ru.md
// §7, stage S7b) and the one sales-chat message of an unpaid pause.
//
// internal/platform/shopsub queues the job with ids only (shopsub.LetterPayload)
// on the transaction of the event: a status change (paused, cancelled,
// resumed), a paid cycle (created, paid), a payment link the buyer did not
// open themselves (pay_link and its reminder), the sweep's 5-day reminder
// (upcoming), a code or a sign-in request. The handler:
//
//  1. takes a lock on the letter's key (subscription, kind, purpose, event)
//     and ends without sending when the journal already records the letter
//     as sent (letter_sent), so a replayed or duplicated job never mails
//     twice;
//  2. reads what the letter says: payment data from the attempt's order
//     (immutable once paid), the action's data from its journal entry, never
//     the subscription's later state where the event has its own;
//  3. skips what no longer makes sense (a reminder of a link that closed, a
//     reminder of a cycle that is no longer scheduled, an expired code);
//  4. renders the letter in the subscription's language with the footer
//     every letter carries (cancel link signed at send time, organizer's
//     contact, subscription number), sends it and journals letter_sent on
//     the same transaction.
//
// The code's digits and the sign-in token are minted here (shopsub.MintCode,
// shopsub.MintLoginToken), never stored in the job, never logged. Buyer
// addresses never reach the logs.
package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/email"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery/templates"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesnotify"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// ShopSubSalesChat posts a message to an organization's own sales chats
// (salesnotify.Dispatcher.AnnounceShopNotice: the shop sales chats, routed
// like the other shop notices for the organizer's attention).
type ShopSubSalesChat interface {
	AnnounceShopNotice(ctx context.Context, orgID, text string) (chats, delivered int, err error)
}

// ShopSubEmailOptions are the dependencies of the shop_subscription.email job.
type ShopSubEmailOptions struct {
	// HandlerOptions supplies the sender, media resolver, templates and logger.
	HandlerOptions
	// DB reads the subscription and journals the sends.
	DB shopsub.DB
	// ShopBaseURL is SHOP_PUBLIC_BASE_URL: the platform's storefront origin
	// for organizations without their own shop domain.
	ShopBaseURL string
	// LinkKey is SHOP_SUBSCRIPTION_LINK_KEY, which signs the letter links.
	LinkKey string
	// SalesChat posts the unpaid-pause message; nil drops it.
	SalesChat ShopSubSalesChat
	// Now is the clock (time.Now by default).
	Now func() time.Time
}

// NewShopSubEmailHandler builds the worker handler of shopsub.JobEmail.
func NewShopSubEmailHandler(opts ShopSubEmailOptions) worker.HandlerFunc {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	renderer := opts.Templates
	if renderer == nil {
		r, err := templates.Shared()
		if err != nil {
			return func(context.Context, []byte) error {
				return fmt.Errorf("delivery: subscription e-mail templates unavailable: %w", err)
			}
		}
		renderer = r
	}
	h := &shopSubEmail{opts: opts, logger: logger, renderer: renderer, links: shopsub.NewLinkSigner(opts.LinkKey)}
	return h.handle
}

type shopSubEmail struct {
	opts     ShopSubEmailOptions
	logger   *slog.Logger
	renderer *templates.Renderer
	links    shopsub.LinkSigner
}

// shopSubTemplateKind is the template of a letter kind ("" for none).
func shopSubTemplateKind(kind string) string {
	switch kind {
	case shopsub.EmailKindCreated:
		return templates.TemplateKindShopSubCreated
	case shopsub.EmailKindUpcoming:
		return templates.TemplateKindShopSubUpcoming
	case shopsub.EmailKindPaid:
		return templates.TemplateKindShopSubPaid
	case shopsub.EmailKindPayLink:
		return templates.TemplateKindShopSubPayLink
	case shopsub.EmailKindPaused:
		return templates.TemplateKindShopSubPaused
	case shopsub.EmailKindCancelled:
		return templates.TemplateKindShopSubCancelled
	case shopsub.EmailKindResumed:
		return templates.TemplateKindShopSubResumed
	case shopsub.EmailKindPaymentFailed:
		return templates.TemplateKindShopSubPaymentFailed
	case shopsub.EmailKindCardChanged:
		return templates.TemplateKindShopSubCardChanged
	case shopsub.EmailKindCardExpiring:
		return templates.TemplateKindShopSubCardExpiring
	case shopsub.EmailKindSkipped:
		return templates.TemplateKindShopSubSkipped
	case shopsub.EmailKindBlocked:
		return templates.TemplateKindShopSubBlocked
	case shopsub.EmailKindItemReplaced:
		return templates.TemplateKindShopSubItemReplaced
	case shopsub.EmailKindCode:
		return templates.TemplateKindShopSubCode
	case shopsub.EmailKindLogin:
		return templates.TemplateKindShopSubLogin
	}
	return ""
}

// errSkipLetter carries why a letter is not sent; the job ends without an error.
type errSkipLetter struct{ reason string }

func (e errSkipLetter) Error() string { return e.reason }

func skipLetter(reason string) error { return errSkipLetter{reason: reason} }

func (h *shopSubEmail) handle(ctx context.Context, payload []byte) error {
	var p shopsub.LetterPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		h.logger.Error("delivery: malformed subscription e-mail payload", slog.String("error", err.Error()))
		return nil // permanent: a retry cannot fix a bad payload
	}
	if p.Kind == shopsub.EmailKindLogin {
		return h.login(ctx, p)
	}
	if shopSubTemplateKind(p.Kind) == "" && p.Kind != shopsub.EmailKindUnpaidChat {
		h.logger.Error("delivery: unknown subscription letter kind", slog.String("kind", p.Kind))
		return nil
	}
	subID, err1 := uuid.Parse(p.SubscriptionID)
	orgID, err2 := uuid.Parse(p.OrgID)
	if err1 != nil || err2 != nil {
		h.logger.Error("delivery: invalid ids in subscription e-mail payload", slog.String("kind", p.Kind))
		return nil
	}
	sub, err := gen.New(h.opts.DB).GetShopSubscription(ctx, subID, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		h.logger.Warn("delivery: subscription letter for a subscription that is gone; dropping", slog.String("subscription_id", subID.String()))
		return nil
	}
	if err != nil {
		return fmt.Errorf("delivery: read subscription %s: %w", subID, err)
	}
	if p.Kind != shopsub.EmailKindUnpaidChat {
		if strings.TrimSpace(sub.BuyerEmail) == "" {
			return nil
		}
		if h.opts.Sender == nil || email.IsDevOnly(h.opts.Sender) {
			h.logger.Info("delivery: subscription letter not sent", slog.String("subscription_id", subID.String()),
				slog.String("kind", p.Kind), slog.String("reason", "no production e-mail sender configured"))
			return nil
		}
	} else if h.opts.SalesChat == nil {
		return nil
	}

	tx, err := h.opts.DB.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	key := shopsub.LetterKey(p)
	if err := shopsub.LockLetterTx(ctx, tx, sub.ID, key); err != nil {
		return err
	}
	if sent, err := shopsub.LetterSentTx(ctx, tx, sub.ID, shopsub.EventLetterSent, key); err != nil {
		return err
	} else if sent {
		return nil
	}
	if unconfirmed, err := shopsub.LetterSentTx(ctx, tx, sub.ID, shopsub.EventLetterUnconfirmed, key); err != nil {
		return err
	} else if unconfirmed {
		return fmt.Errorf("delivery: subscription letter %s: %w", p.Kind, errStoppedWaiting())
	}

	if p.Kind == shopsub.EmailKindUnpaidChat {
		if sub.Status != shopsub.StatusPaused {
			h.logger.Info("delivery: unpaid-pause notice not sent", slog.String("subscription_id", subID.String()),
				slog.String("reason", "the subscription is no longer paused"))
			return nil
		}
		if err := h.unpaidChat(ctx, tx, sub); err != nil {
			return err
		}
	} else {
		msg, err := h.buildMessage(ctx, tx, sub, p)
		var skip errSkipLetter
		if errors.As(err, &skip) {
			h.logger.Info("delivery: subscription letter not sent", slog.String("subscription_id", subID.String()),
				slog.String("kind", p.Kind), slog.String("reason", skip.reason))
			return nil
		}
		if err != nil {
			return err
		}
		if err := h.opts.Sender.Send(ctx, msg); err != nil {
			h.logger.Warn("delivery: subscription letter send failed; worker will retry",
				slog.String("subscription_id", subID.String()), slog.String("kind", p.Kind))
			if email.IsOutcomeUnknown(err) {
				h.recordUnconfirmed(ctx, tx, sub.ID, p)
			}
			return fmt.Errorf("delivery: send subscription letter %s: %w", p.Kind, err)
		}
	}
	ctx = context.WithoutCancel(ctx) // the letter is out: record it even during a shutdown
	if err := shopsub.RecordLetterSentTx(ctx, tx, sub.ID, p); err != nil {
		h.logger.Error("delivery: could not record the subscription letter", slog.String("subscription_id", subID.String()),
			slog.String("kind", p.Kind), slog.String("error", err.Error()))
		return nil // the letter is out; a retry would mail it again
	}
	if err := tx.Commit(ctx); err != nil {
		h.logger.Error("delivery: could not commit the subscription letter record", slog.String("subscription_id", subID.String()),
			slog.String("kind", p.Kind), slog.String("error", err.Error()))
		return nil
	}
	h.logger.Info("delivery: subscription letter sent", slog.String("subscription_id", subID.String()), slog.String("kind", p.Kind))
	return nil
}

// recordUnconfirmed journals that the mail server has the letter and never
// answered, so no later run of a job with the same key sends it again.
func (h *shopSubEmail) recordUnconfirmed(ctx context.Context, tx pgx.Tx, subID uuid.UUID, p shopsub.LetterPayload) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), letterRecordTimeout)
	defer cancel()
	err := shopsub.RecordLetterUnconfirmedTx(rctx, tx, subID, p)
	if err == nil {
		err = tx.Commit(rctx)
	}
	if err != nil {
		h.logger.Error("delivery: could not record the unconfirmed subscription letter",
			slog.String("subscription_id", subID.String()), slog.String("kind", p.Kind), slog.String("error", err.Error()))
	}
}

// shopSubStorefront is the storefront origin of an organization: its own
// shop domain, else the platform host plus the organization's slug.
func shopSubStorefront(g shopOrg, platformBase string) string {
	if d := ptrStr(g.ShopDomain); d != "" {
		return "https://" + d
	}
	base := strings.TrimRight(strings.TrimSpace(platformBase), "/")
	if base == "" || g.Slug == "" {
		return ""
	}
	return base + "/" + g.Slug
}

// shopSubPageURL is the "my subscription" link of a letter: signed for the
// subscription's current link epoch, or the sign-in page when links cannot
// be signed.
func shopSubPageURL(links shopsub.LinkSigner, storefront string, id uuid.UUID, epoch int32) string {
	if storefront == "" {
		return ""
	}
	if u := links.URL(storefront, id, epoch); u != "" {
		return u
	}
	return strings.TrimRight(storefront, "/") + "/subscription"
}

// shopSubDate and shopSubDateTime print a moment on the plan's clock.
func shopSubDate(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("02.01.2006") // allow:timeformat
}

func shopSubDateTime(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("02.01.2006 15:04") // allow:timeformat
}

func (h *shopSubEmail) buildMessage(ctx context.Context, tx pgx.Tx, sub gen.ShopSubscriptionRow, p shopsub.LetterPayload) (email.Message, error) {
	q := gen.New(tx)
	g, err := loadShopOrg(ctx, tx, sub.OrgID)
	if err != nil {
		return email.Message{}, fmt.Errorf("delivery: read organization of subscription: %w", err)
	}
	seller, err := shopLetterPayload(ctx, tx, sub.OrgID)
	if err != nil {
		return email.Message{}, err
	}
	plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
	if err != nil {
		return email.Message{}, fmt.Errorf("delivery: read subscription plan: %w", err)
	}
	loc, err := shopsub.LoadLocation(plan.Timezone)
	if err != nil {
		loc = time.UTC
	}
	storefront := shopSubStorefront(g, h.opts.ShopBaseURL)
	page := shopSubPageURL(h.links, storefront, sub.ID, sub.LinkEpoch)
	data := templates.Data{
		RecipientEmail: sub.BuyerEmail,
		HolderName:     strings.TrimSpace(sub.BuyerName),
		Branding:       resolveBranding(ctx, h.opts.Media, seller, h.logger).Branding,
		HumanCode:      strconv.Itoa(int(sub.Number)),
		Marketing:      templates.MarketingConfirmData{WithdrawURL: page},
		Contact:        templates.BuyerContact{Email: seller.OrgContactEmail},
		WhiteLabel:     whiteLabelForOrg(ctx, whiteLabelQueries(gen.New(tx)), h.logger, sub.OrgID),
	}
	if err := h.fill(ctx, tx, &data, sub, plan, loc, page, p); err != nil {
		return email.Message{}, err
	}
	out, err := h.renderer.Render(shopSubTemplateKind(p.Kind), sub.Locale, data)
	if err != nil {
		return email.Message{}, fmt.Errorf("delivery: render subscription letter: %w", err)
	}
	msg := ticketEmailMessage(seller, sub.BuyerEmail, out.Subject, out.HTMLBody, out.TextBody)
	applyBrandSender(&msg, seller.OrgName)
	return msg, nil
}

// fill puts what each kind says into data.
func (h *shopSubEmail) fill(ctx context.Context, tx pgx.Tx, data *templates.Data, sub gen.ShopSubscriptionRow,
	plan gen.ShopSubscriptionPlanRow, loc *time.Location, page string, p shopsub.LetterPayload) error {
	q := gen.New(tx)
	switch p.Kind {
	case shopsub.EmailKindCode:
		codeID, err := uuid.Parse(p.CodeID)
		if err != nil {
			return skipLetter("no code request")
		}
		// Minted on its own short statement, committed at once: the code row
		// is not locked while the letter is sent, and a code that leaves in
		// a letter always works (a failed send just draws new digits on the
		// retry, which replaces these).
		code, err := shopsub.MintCode(ctx, h.opts.DB, codeID, h.opts.Now())
		if errors.Is(err, shopsub.ErrCodeGone) {
			return skipLetter("the code request expired or burnt")
		}
		if err != nil {
			return err
		}
		if code.SubscriptionID != sub.ID {
			return skipLetter("the code belongs to another subscription")
		}
		data.Change.Message = code.Code
	case shopsub.EmailKindCreated, shopsub.EmailKindPaid:
		order, err := h.attemptOrder(ctx, q, sub, p.EventID)
		if err != nil {
			return err
		}
		items, err := q.ListShopOrderItems(ctx, []uuid.UUID{order.ID})
		if err != nil {
			return fmt.Errorf("delivery: read subscription order lines: %w", err)
		}
		_, receipt := shopsub.OrderReceipt(order)
		if p.Kind == shopsub.EmailKindCreated {
			receipt = page
		}
		data.Shop = buildShopOrderData(order, items, receipt)
		data.Shop.Note = ""
		if p.Kind == shopsub.EmailKindPaid {
			if receipt == "" && plan.ReceiptMode == "organizer" {
				data.Change.Message = "organizer"
			}
			return nil
		}
		next, err := paidNextCharge(ctx, tx, sub, p.EventID)
		if err != nil {
			return err
		}
		if next != nil {
			data.Change.NewStart = shopSubDate(*next, loc)
		}
		data.Change.Message = fmt.Sprintf("%s, v%d", plan.Title, sub.ConsentTermsVersion)
		if plan.GiftVariantID != nil {
			if gift, err := variantTitle(ctx, tx, *plan.GiftVariantID); err == nil {
				data.Shop.Note = gift
			}
		}
	case shopsub.EmailKindPayLink:
		return h.fillPayLink(ctx, tx, data, sub, loc, p)
	case shopsub.EmailKindUpcoming:
		return h.fillUpcoming(ctx, tx, data, sub, plan, loc, page, p)
	case shopsub.EmailKindPaused:
		if sub.Status != shopsub.StatusPaused {
			return skipLetter("the subscription is no longer paused")
		}
		data.Shop = &templates.ShopOrderData{StatusURL: page}
	case shopsub.EmailKindCancelled:
		data.Shop = &templates.ShopOrderData{StatusURL: page}
		ev, err := readSubEvent(ctx, tx, sub, p.EventID)
		if err != nil {
			return err
		}
		at := ev.At
		if t := ev.time("cancel_notice_at"); t != nil {
			at = *t
		}
		data.Change.NewStart = shopSubDateTime(at, loc)
		data.Change.Message = cancelPaymentText(ev, sub.Locale)
	case shopsub.EmailKindResumed:
		if sub.Status != shopsub.StatusActive && sub.Status != shopsub.StatusPastDue {
			return skipLetter("the subscription is no longer running")
		}
		ev, err := readSubEvent(ctx, tx, sub, p.EventID)
		if err != nil {
			return err
		}
		if next := ev.time("next_charge_at"); next != nil {
			data.Change.NewStart = shopSubDate(*next, loc)
		} else if sub.NextChargeAt != nil {
			// An entry written before the date was journaled.
			data.Change.NewStart = shopSubDate(*sub.NextChargeAt, loc)
		}
	case shopsub.EmailKindPaymentFailed:
		if err := paymentFailedStillDue(ctx, q, sub, p.EventID); err != nil {
			return err
		}
		d, err := shopsub.QueuedLetterData(ctx, tx, sub.ID, shopsub.LetterKey(p))
		if err != nil {
			return err
		}
		at := subEvent{Data: d}.time("retry_at")
		if at == nil {
			return skipLetter("no retry date was recorded")
		}
		data.Change.NewStart = shopSubDate(*at, loc)
		data.Shop = &templates.ShopOrderData{StatusURL: page}
	case shopsub.EmailKindCardChanged:
		data.Shop = &templates.ShopOrderData{StatusURL: page}
	case shopsub.EmailKindCardExpiring:
		cardID, err := uuid.Parse(p.EventID)
		if err != nil {
			return skipLetter("no card")
		}
		card, err := q.GetShopSubscriptionCard(ctx, cardID, sub.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return skipLetter("the card is gone")
		}
		if err != nil {
			return err
		}
		if card.State != shopsub.CardActive {
			return skipLetter("the card was replaced")
		}
		if _, err := q.GetShopSubscriptionCardInState(ctx, sub.ID, shopsub.CardPending); err == nil {
			return skipLetter("a new card waits for the next charge")
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		data.Shop = &templates.ShopOrderData{StatusURL: page}
	case shopsub.EmailKindSkipped:
		ev, err := readSubEvent(ctx, tx, sub, p.EventID)
		if err != nil {
			return err
		}
		month := ""
		if m := ev.time("period_month"); m != nil {
			month = m.UTC().Format("01.2006") // allow:timeformat
		}
		data.Change.NewStart = month
		if ev.Kind == shopsub.EventUnskipped {
			data.Change.OldStart = month
		}
		if left, ok := ev.Data["skips_left"].(float64); ok {
			data.Change.Message = strconv.Itoa(int(left))
		}
	case shopsub.EmailKindBlocked:
		cycleID, err := uuid.Parse(p.EventID)
		if err != nil {
			return skipLetter("no cycle")
		}
		cycle, err := q.GetShopSubscriptionCycle(ctx, cycleID, sub.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return skipLetter("the cycle is gone")
		}
		if err != nil {
			return err
		}
		switch cycle.State {
		case shopsub.CyclePaid, shopsub.CycleSkipped, shopsub.CycleCancelled, shopsub.CycleUnpaid:
			return skipLetter("the blocked month was settled before the letter")
		}
		data.Change.Message = blockedAdvice(p.Purpose, sub.Locale)
		data.Shop = &templates.ShopOrderData{StatusURL: page}
	case shopsub.EmailKindItemReplaced:
		ev, err := readSubEvent(ctx, tx, sub, p.EventID)
		if err != nil {
			return err
		}
		if m := ev.time("period_month"); m != nil {
			data.Change.NewStart = m.UTC().Format("01.2006") // allow:timeformat
		}
		for key, dst := range map[string]*string{"variant_id": &data.Change.OldStart, "replacement_variant_id": &data.Change.Message} {
			raw, _ := ev.Data[key].(string)
			id, err := uuid.Parse(raw)
			if err != nil {
				return skipLetter("the replacement names no goods")
			}
			title, err := variantTitle(ctx, tx, id)
			if err != nil {
				return err
			}
			*dst = title
		}
		data.Shop = &templates.ShopOrderData{StatusURL: page}
	}
	return nil
}

// subEvent is one journal entry a letter reads.
type subEvent struct {
	Kind string
	At   time.Time
	Data map[string]any
}

// time reads an RFC 3339 value of the entry's data.
func (e subEvent) time(key string) *time.Time {
	s, ok := e.Data[key].(string)
	if !ok || s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil
	}
	return &t
}

// readSubEvent loads the journal entry a letter is keyed on.
func readSubEvent(ctx context.Context, db gen.DBTX, sub gen.ShopSubscriptionRow, eventRef string) (subEvent, error) {
	eventID, err := uuid.Parse(eventRef)
	if err != nil {
		return subEvent{}, skipLetter("no journal entry")
	}
	var e subEvent
	var raw []byte
	err = db.QueryRow(ctx, `SELECT kind, at, data FROM shop_subscription_events WHERE id = $1 AND subscription_id = $2`,
		eventID, sub.ID).Scan(&e.Kind, &e.At, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return subEvent{}, skipLetter("the journal entry is gone")
	}
	if err != nil {
		return subEvent{}, err
	}
	if err := json.Unmarshal(raw, &e.Data); err != nil {
		return subEvent{}, err
	}
	return e, nil
}

// paidNextCharge is the next charge date the payment's charge_succeeded entry
// recorded; an entry written before the date was journaled falls back to the
// subscription's.
func paidNextCharge(ctx context.Context, db gen.DBTX, sub gen.ShopSubscriptionRow, chargeRef string) (*time.Time, error) {
	var raw []byte
	err := db.QueryRow(ctx, `SELECT data FROM shop_subscription_events
WHERE subscription_id = $1 AND kind = $2 AND data->>'charge_id' = $3 ORDER BY seq DESC LIMIT 1`,
		sub.ID, shopsub.EventChargeSucceeded, chargeRef).Scan(&raw)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	e := subEvent{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &e.Data); err != nil {
			return nil, err
		}
		if _, recorded := e.Data["next_charge_at"]; recorded {
			return e.time("next_charge_at"), nil
		}
	}
	return sub.NextChargeAt, nil
}

// attemptOrder is the order of the attempt a payment letter is about.
func (h *shopSubEmail) attemptOrder(ctx context.Context, q *gen.Queries, sub gen.ShopSubscriptionRow, chargeRef string) (gen.ShopOrderRow, error) {
	chargeID, err := uuid.Parse(chargeRef)
	if err != nil {
		return gen.ShopOrderRow{}, skipLetter("no attempt")
	}
	ref, err := q.GetShopSubscriptionChargeRef(ctx, chargeID, sub.OrgID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && ref.SubscriptionID != sub.ID) {
		return gen.ShopOrderRow{}, skipLetter("the attempt is not this subscription's")
	}
	if err != nil {
		return gen.ShopOrderRow{}, err
	}
	order, err := q.GetShopOrder(ctx, ref.ShopOrderID, sub.OrgID)
	if err != nil {
		return gen.ShopOrderRow{}, fmt.Errorf("delivery: read subscription order: %w", err)
	}
	return order, nil
}

// fillPayLink: the link, if it is still open (the reminder checks the same).
func (h *shopSubEmail) fillPayLink(ctx context.Context, tx pgx.Tx, data *templates.Data, sub gen.ShopSubscriptionRow,
	loc *time.Location, p shopsub.LetterPayload) error {
	q := gen.New(tx)
	chargeID, err := uuid.Parse(p.EventID)
	if err != nil {
		return skipLetter("no attempt")
	}
	ref, err := q.GetShopSubscriptionChargeRef(ctx, chargeID, sub.OrgID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && ref.SubscriptionID != sub.ID) {
		return skipLetter("the attempt is not this subscription's")
	}
	if err != nil {
		return err
	}
	charge, err := q.GetShopSubscriptionCharge(ctx, ref.ChargeID, ref.CycleID)
	if err != nil {
		return err
	}
	if charge.State != shopsub.ChargeLinkOpen {
		return skipLetter("the payment link is no longer open")
	}
	order, err := q.GetShopOrder(ctx, ref.ShopOrderID, sub.OrgID)
	if err != nil {
		return err
	}
	if order.Status != shop.StatusPendingPayment || order.ExpiresAt == nil {
		return skipLetter("the payment link is no longer open")
	}
	ends := order.ExpiresAt.Add(-shopsub.LinkHoldExtra)
	if !h.opts.Now().Before(ends) {
		return skipLetter("the payment link is no longer open")
	}
	var link *string
	if err := tx.QueryRow(ctx, `SELECT hosted_checkout_url FROM payment_intents WHERE id = $1`, ref.PaymentIntentID).Scan(&link); err != nil {
		return err
	}
	if ptrStr(link) == "" {
		return skipLetter("the payment page has no address")
	}
	data.CartReminder = templates.CartReminderData{URL: ptrStr(link), HoldUntil: shopSubDateTime(ends, loc)}
	return nil
}

// fillUpcoming: the cycle's date, box and amount, while the cycle is still
// scheduled.
func (h *shopSubEmail) fillUpcoming(ctx context.Context, tx pgx.Tx, data *templates.Data, sub gen.ShopSubscriptionRow,
	plan gen.ShopSubscriptionPlanRow, loc *time.Location, page string, p shopsub.LetterPayload) error {
	q := gen.New(tx)
	cycleID, err := uuid.Parse(p.EventID)
	if err != nil {
		return skipLetter("no cycle")
	}
	cycle, err := q.GetShopSubscriptionCycle(ctx, cycleID, sub.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return skipLetter("the cycle is gone")
	}
	if err != nil {
		return err
	}
	if cycle.State != shopsub.CycleScheduled || sub.Status != shopsub.StatusActive {
		return skipLetter("the cycle is no longer scheduled")
	}
	var set gen.ShopSubscriptionItemSetRow
	if cycle.ItemSetID != nil {
		set, err = q.GetShopSubscriptionItemSetByID(ctx, *cycle.ItemSetID, sub.ID)
	} else {
		set, err = q.GetShopSubscriptionItemSetAt(ctx, sub.ID, cycle.CycleNo)
	}
	if err != nil {
		return fmt.Errorf("delivery: read the box of cycle %d: %w", cycle.CycleNo, err)
	}
	lines, total, err := boxLines(ctx, tx, set, sub.Currency)
	if err != nil {
		return err
	}
	if cycle.AmountMinor != nil {
		total = *cycle.AmountMinor
	}
	data.Shop = &templates.ShopOrderData{Items: lines, Total: shop.FormatMinor(total, sub.Currency), StatusURL: page}
	data.Change.NewStart = shopSubDate(cycle.ChargeAt, loc)
	data.CartReminder.HoldUntil = shopSubDate(cycle.ChargeAt.AddDate(0, 0, -int(plan.SkipNoticeDays)), loc)
	data.SaleNotice.URL = page
	data.MyTickets.URL = page
	return nil
}

const boxLinesSQL = `SELECT p.title, v.title, i.qty, i.unit_price_minor
FROM   shop_subscription_items i
JOIN   shop_variants v ON v.id = i.variant_id
JOIN   shop_products p ON p.id = v.product_id
WHERE  i.item_set_id = $1
ORDER  BY p.title, v.title`

// boxLines are the printed lines of a box version and its total with the
// version's shipping fee.
func boxLines(ctx context.Context, db gen.DBTX, set gen.ShopSubscriptionItemSetRow, currency string) ([]templates.ShopLine, int64, error) {
	rows, err := db.Query(ctx, boxLinesSQL, set.ID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []templates.ShopLine
	total := set.ShippingFeeMinor
	for rows.Next() {
		var it gen.ShopOrderItemRow
		var qty int16
		var unit int64
		if err := rows.Scan(&it.ProductTitle, &it.VariantTitle, &qty, &unit); err != nil {
			return nil, 0, err
		}
		line := unit * int64(qty)
		total += line
		out = append(out, templates.ShopLine{Title: shop.ItemLabel(it), Qty: int(qty), Kind: templates.ShopKindPhysical,
			UnitPrice: shop.FormatMinor(unit, currency), LineTotal: shop.FormatMinor(line, currency)})
	}
	return out, total, rows.Err()
}

func variantTitle(ctx context.Context, db gen.DBTX, id uuid.UUID) (string, error) {
	var it gen.ShopOrderItemRow
	err := db.QueryRow(ctx, `SELECT p.title, v.title FROM shop_variants v JOIN shop_products p ON p.id = v.product_id WHERE v.id = $1`, id).
		Scan(&it.ProductTitle, &it.VariantTitle)
	return shop.ItemLabel(it), err
}

// unpaidChat tells the organization's sales chats that a subscription was
// paused unpaid, in the organization's language like the other shop
// announcements. A chat that took it counts as sent; when the organization
// has chats and none took it the job is retried.
func (h *shopSubEmail) unpaidChat(ctx context.Context, db gen.DBTX, sub gen.ShopSubscriptionRow) error {
	var orgName, locale string
	if err := db.QueryRow(ctx, `SELECT name, COALESCE(default_locale, '') FROM organizations WHERE id = $1`, sub.OrgID).
		Scan(&orgName, &locale); err != nil {
		return err
	}
	text := salesnotify.FormatShopSubscriptionUnpaid(locale, orgName, int64(sub.Number))
	chats, delivered, err := h.opts.SalesChat.AnnounceShopNotice(ctx, sub.OrgID.String(), text)
	if err != nil {
		return err
	}
	if chats > 0 && delivered == 0 {
		return errors.New("delivery: no sales chat took the unpaid subscription message")
	}
	return nil
}

// login sends a sign-in letter: the token is minted now, the link points at
// the storefront's subscription page.
func (h *shopSubEmail) login(ctx context.Context, p shopsub.LetterPayload) error {
	loginID, err := uuid.Parse(p.LoginID)
	if err != nil {
		h.logger.Error("delivery: sign-in letter without a request id")
		return nil
	}
	if h.opts.Sender == nil || email.IsDevOnly(h.opts.Sender) {
		h.logger.Info("delivery: subscription sign-in letter not sent", slog.String("reason", "no production e-mail sender configured"))
		return nil
	}
	tx, err := h.opts.DB.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	minted, err := shopsub.MintLoginToken(ctx, tx, loginID, h.opts.Now())
	if errors.Is(err, shopsub.ErrLoginGone) {
		return nil
	}
	if err != nil {
		return err
	}
	g, err := loadShopOrg(ctx, tx, minted.OrgID)
	if err != nil {
		return fmt.Errorf("delivery: read organization of sign-in letter: %w", err)
	}
	link := shopsub.LoginLinkURL(shopSubStorefront(g, h.opts.ShopBaseURL), minted.PageURL, minted.Token)
	if link == "" {
		h.logger.Error("delivery: subscription sign-in letter has no page to point at", slog.String("login_id", loginID.String()))
		return nil
	}
	seller, err := shopLetterPayload(ctx, tx, minted.OrgID)
	if err != nil {
		return err
	}
	out, err := h.renderer.Render(templates.TemplateKindShopSubLogin, minted.Locale, templates.Data{
		RecipientEmail: minted.Email,
		Branding:       resolveBranding(ctx, h.opts.Media, seller, h.logger).Branding,
		MyTickets:      templates.MyTicketsLinkData{URL: link},
		Contact:        templates.BuyerContact{Email: seller.OrgContactEmail},
		WhiteLabel:     whiteLabelForOrg(ctx, whiteLabelQueries(gen.New(tx)), h.logger, minted.OrgID),
	})
	if err != nil {
		return fmt.Errorf("delivery: render subscription sign-in letter: %w", err)
	}
	msg := ticketEmailMessage(seller, minted.Email, out.Subject, out.HTMLBody, out.TextBody)
	applyBrandSender(&msg, seller.OrgName)
	// The token's hash is committed before the letter leaves, so the link
	// works the moment it arrives; a failed send leaves a token nobody holds.
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if err := h.opts.Sender.Send(ctx, msg); err != nil {
		return fmt.Errorf("delivery: send subscription sign-in letter: %w", err)
	}
	return nil
}

// blockedAdviceTexts say what the buyer can do about a blocked month, per
// block reason and letter language (shopsub.Locales).
var blockedAdviceTexts = map[string]map[string]string{
	shopsub.BlockOutOfStock: {
		"en": "Some items of this month's box are out of stock. We will try again when they are back; you can also change the items or skip the month.",
		"cs": "Některé položky tohoto měsíce nejsou skladem. Zkusíme to znovu, až budou zpět; můžete také změnit položky nebo měsíc vynechat.",
		"de": "Einige Artikel der Box dieses Monats sind nicht vorrätig. Wir versuchen es erneut, sobald sie wieder da sind; Sie können auch die Artikel ändern oder den Monat überspringen.",
		"es": "Algunos productos de la caja de este mes están agotados. Lo intentaremos de nuevo cuando vuelvan; también puedes cambiar los productos o saltar el mes.",
		"fr": "Certains articles de la box de ce mois sont en rupture de stock. Nous réessaierons dès leur retour ; vous pouvez aussi changer les articles ou sauter le mois.",
		"he": "חלק מהפריטים בחבילה של החודש אזלו מהמלאי. ננסה שוב כשיחזרו; אפשר גם לשנות את הפריטים או לדלג על החודש.",
		"ru": "Части товаров из набора этого месяца нет в наличии. Мы попробуем снова, когда они появятся; можно также поменять состав или пропустить месяц.",
	},
	shopsub.BlockCountryNotAllowed: {
		"en": "We cannot ship to the country of your address. Change the delivery address to continue.",
		"cs": "Do země vaší adresy nemůžeme doručit. Pro pokračování změňte doručovací adresu.",
		"de": "In das Land Ihrer Adresse können wir nicht liefern. Ändern Sie die Lieferadresse, um fortzufahren.",
		"es": "No podemos enviar al país de tu dirección. Cambia la dirección de entrega para continuar.",
		"fr": "Nous ne pouvons pas livrer dans le pays de votre adresse. Modifiez l’adresse de livraison pour continuer.",
		"he": "איננו יכולים לשלוח למדינה של הכתובת שלך. יש לשנות את כתובת המשלוח כדי להמשיך.",
		"ru": "Мы не можем доставить в страну вашего адреса. Чтобы продолжить, смените адрес доставки.",
	},
	shopsub.BlockAgeReconfirm: {
		"en": "Please confirm your age again on the subscription page to continue.",
		"cs": "Pro pokračování prosím znovu potvrďte svůj věk na stránce předplatného.",
		"de": "Bitte bestätigen Sie Ihr Alter auf der Abo-Seite erneut, um fortzufahren.",
		"es": "Confirma de nuevo tu edad en la página de la suscripción para continuar.",
		"fr": "Veuillez confirmer à nouveau votre âge sur la page de l’abonnement pour continuer.",
		"he": "יש לאשר שוב את גילך בדף המינוי כדי להמשיך.",
		"ru": "Чтобы продолжить, подтвердите ещё раз свой возраст на странице подписки.",
	},
	shopsub.BlockInvalidAddress: {
		"en": "We cannot ship to your delivery address. Correct it on the subscription page to continue.",
		"cs": "Na vaši doručovací adresu nemůžeme doručit. Opravte ji na stránce předplatného.",
		"de": "An Ihre Lieferadresse können wir nicht liefern. Korrigieren Sie sie auf der Abo-Seite, um fortzufahren.",
		"es": "No podemos enviar a tu dirección de entrega. Corrígela en la página de la suscripción para continuar.",
		"fr": "Nous ne pouvons pas livrer à votre adresse. Corrigez-la sur la page de l’abonnement pour continuer.",
		"he": "איננו יכולים לשלוח לכתובת המשלוח שלך. יש לתקן אותה בדף המינוי כדי להמשיך.",
		"ru": "Мы не можем доставить по вашему адресу. Исправьте его на странице подписки, чтобы продолжить.",
	},
}

// blockedAdvice is the "what to do" of a blocked month in the letter's
// language (English when the language or the reason is unknown).
func blockedAdvice(reason, locale string) string {
	texts, ok := blockedAdviceTexts[reason]
	if !ok {
		texts = blockedAdviceTexts[shopsub.BlockOutOfStock]
	}
	if t, ok := texts[shopsub.NormalizeLocale(locale)]; ok {
		return t
	}
	return texts["en"]
}

// paymentFailedStillDue: a refusal letter is sent only while its month still
// waits for the retry it announces (the cycle in dunning, the subscription
// running).
func paymentFailedStillDue(ctx context.Context, q *gen.Queries, sub gen.ShopSubscriptionRow, chargeRef string) error {
	if sub.Status != shopsub.StatusActive && sub.Status != shopsub.StatusPastDue {
		return skipLetter("the subscription is no longer running")
	}
	chargeID, err := uuid.Parse(chargeRef)
	if err != nil {
		return skipLetter("no attempt")
	}
	ref, err := q.GetShopSubscriptionChargeRef(ctx, chargeID, sub.OrgID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && ref.SubscriptionID != sub.ID) {
		return skipLetter("the attempt is not this subscription's")
	}
	if err != nil {
		return err
	}
	cycle, err := q.GetShopSubscriptionCycle(ctx, ref.CycleID, sub.ID)
	if err != nil {
		return err
	}
	if cycle.State != shopsub.CycleDunning {
		return skipLetter("the month no longer waits for a retry")
	}
	return nil
}

// Cancel letter: what happened to a payment already started (spec 73 §6.2,
// §7), from the payments_stopped entry of the cancellation.
const (
	cancelPayInFlight = "in_flight"
	cancelPayRevoked  = "revoking"
	cancelPayNone     = "none"
)

var cancelPaymentTexts = map[string]map[string]string{
	cancelPayInFlight: {
		"en": "A payment started before your cancellation request is still being processed. If it goes through, we’ll ship that order.",
		"cs": "Platba zahájená před vaší žádostí o zrušení se ještě zpracovává. Pokud proběhne úspěšně, objednávku odešleme.",
		"de": "Eine vor Ihrer Kündigung eingeleitete Zahlung wird noch bearbeitet. Wenn sie erfolgreich ist, versenden wir die Bestellung.",
		"es": "Un cobro iniciado antes de tu solicitud de cancelación todavía se está procesando. Si se completa, enviaremos ese pedido.",
		"fr": "Un paiement lancé avant votre demande de résiliation est encore en cours. S’il aboutit, nous expédierons la commande.",
		"he": "חיוב שהחל לפני בקשת הביטול עדיין בעיבוד. אם יושלם בהצלחה, נשלח את ההזמנה.",
		"ru": "Списание, начатое до запроса на отмену, ещё обрабатывается. Если оно пройдёт успешно, мы отправим заказ.",
	},
	cancelPayRevoked: {
		"en": "The open payment link has been closed: no money will be taken through it.",
		"cs": "Otevřený platební odkaz byl uzavřen: žádné peníze přes něj nebudou strženy.",
		"de": "Der offene Zahlungslink wurde geschlossen: Darüber wird kein Geld abgebucht.",
		"es": "El enlace de pago abierto se ha cerrado: no se cobrará nada a través de él.",
		"fr": "Le lien de paiement ouvert a été fermé : aucun montant ne sera prélevé par ce lien.",
		"he": "קישור התשלום הפתוח נסגר: לא ייגבה דרכו כסף.",
		"ru": "Открытая ссылка на оплату закрыта: по ней деньги списаны не будут.",
	},
	cancelPayNone: {
		"en": "No payment was under way: nothing more will be charged.",
		"cs": "Neprobíhala žádná platba: nic dalšího nebude strženo.",
		"de": "Es lief keine Zahlung: Es wird nichts mehr abgebucht.",
		"es": "No había ningún cobro en curso: no se cobrará nada más.",
		"fr": "Aucun paiement n’était en cours : plus rien ne sera prélevé.",
		"he": "לא היה חיוב בתהליך: לא ייגבה דבר נוסף.",
		"ru": "Списаний в процессе не было: больше ничего списано не будет.",
	},
}

// cancelPaymentCase reads the payments_stopped counts: an attempt already
// sent wins (its outcome may still ship an order), then a link closed.
func cancelPaymentCase(ev subEvent) string {
	count := func(k string) float64 {
		n, _ := ev.Data[k].(float64)
		return n
	}
	switch {
	case count("in_flight") > 0:
		return cancelPayInFlight
	case count("revoking") > 0:
		return cancelPayRevoked
	}
	return cancelPayNone
}

func cancelPaymentText(ev subEvent, locale string) string {
	texts := cancelPaymentTexts[cancelPaymentCase(ev)]
	if t, ok := texts[shopsub.NormalizeLocale(locale)]; ok {
		return t
	}
	return texts["en"]
}
