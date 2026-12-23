// Package salesnotify sends every sale and every refund to the Telegram chats
// that subscribed to them — the organizer's own group and the operator's.
//
// It is the arena counterpart of Bil24's per-organization "Notifications"
// (chat id + triggers "Order paid" / "Ticket refunded" + "Allowed"), stored
// in sales_notification_subscriptions (migration 0111). A subscription with
// no org_id is an operator one and receives every organization's events.
//
// It is event-driven: Dispatcher is a leg of arena-worker's outbox fan-out,
// next to the WordPress and MACS webhooks, so a message follows
// v1.order.paid / v1.ticket.refunded / v1.ticket.cancelled within seconds.
// The leg never fails the fan-out — it queues the event and returns nil, so
// a slow or broken Telegram can neither delay nor re-trigger the webhooks a
// site or the scanner depend on. Because the fan-out still retries an event
// whenever ANOTHER leg fails, every announcement is claimed once in
// sales_notification_deliveries ('paid:<order>', 'refund:<ticket>').
//
// A subscription also says which announcements it hears (kinds, migrations
// 0173 and 0198): "tickets" for the sales and refunds above, and for the
// merchandise shop's v1.shop.order.paid / .refunded / .manual_review two
// kinds (shop.go, spec 08_architecture/61 section 7a): "shop_sale" is the
// sales chat, which hears only the FACT of a sale, and "shop_delivery" is the
// delivery group, which hears the full courier card. One chat is one row; a
// chat with both shop kinds gets the card alone. The two messages are claimed
// under their own keys (shop_paid:<order> for the card, shop_sale_paid:<order>
// for the fact, and the refund and review twins).
//
// It posts through its own bot (SALES_TELEGRAM_BOT_TOKEN), so organizers
// never see the operator alerts the ops watchdog's bot sends.
package salesnotify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/orgmodules"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/outbox"
)

// Outbox event types this leg announces.
const (
	EventOrderPaid       = "v1.order.paid"
	EventTicketRefunded  = "v1.ticket.refunded"
	EventTicketCancelled = "v1.ticket.cancelled"
	// EventRefundBlockedScanned: a refund of a ticket that was already
	// scanned at the gate was refused (the refund engine, one per ticket and
	// actor per day). Routed like a refund: the organization's group and the
	// operator's.
	EventRefundBlockedScanned = "v1.refund.blocked_scanned"
	// EventScanExceptionGranted: a platform superadmin allowed one refund of
	// a ticket that was already scanned. Routed like a refund.
	EventScanExceptionGranted = "v1.refund.scan_exception_granted"
	// EventShopOrderPaid / EventShopOrderRefunded: a merchandise shop order
	// was paid or had money returned (internal/platform/shop). Routed to the
	// subscriptions of the shop kinds (shop_sale, shop_delivery), see RouteShop.
	EventShopOrderPaid     = "v1.shop.order.paid"
	EventShopOrderRefunded = "v1.shop.order.refunded"
	// EventShopOrderManualReview: a payment arrived after the order's hold
	// ended and the goods were no longer free, so the order was parked.
	EventShopOrderManualReview = "v1.shop.order.manual_review"
)

// Subscription kinds (sales_notification_subscriptions.kinds, migrations 0173
// and 0198). KindShopDelivery is the DELIVERY group's kind: the full courier
// card with the buyer's contact data and address. KindShopSale is the sales
// chat's: the fact of a sale or a refund, never a name, a phone, an e-mail or
// an address. Migration 0198 renamed the stored value 'shop' to
// 'shop_delivery' and gave 'shop_sale' to every subscription with 'tickets'.
const (
	KindTickets      = "tickets"
	KindShopSale     = "shop_sale"
	KindShopDelivery = "shop_delivery"
)

// queueSize bounds the events waiting for Telegram. A burst beyond it is
// dropped with a log line rather than blocking the outbox.
const queueSize = 1024

// Trigger names an event a subscription can opt into.
type Trigger int

const (
	TriggerOrderPaid Trigger = iota
	TriggerTicketRefunded
	// TriggerShopOrderPaid / TriggerShopOrderRefunded are the shop's own
	// triggers: they reach only subscriptions of the shop kinds (RouteShop).
	TriggerShopOrderPaid
	TriggerShopOrderRefunded
	// TriggerShopOrderReview: a shop order parked for the organizer's attention.
	TriggerShopOrderReview
)

// Subscription is one allowed row of sales_notification_subscriptions.
type Subscription struct {
	ID               string
	OrgID            string // "" = operator: every organization
	Name             string
	ChatID           string
	OnOrderPaid      bool
	OnTicketRefunded bool
	// OnEventChanges: "event published / event changed" messages
	// (migration 0124). Only an operator subscription ever gets them.
	OnEventChanges bool
	// OnVIPScan / OnScanConflict: the door-control app announcements of
	// scan_notice.go (migration 0234); organization chats only.
	OnVIPScan      bool
	OnScanConflict bool
	// OnSessionReport: the report after a date (migration 0235, session_report.go).
	OnSessionReport bool
	// Kinds says which announcements the chat hears (KindTickets,
	// KindShopSale, KindShopDelivery). Empty means tickets only, the meaning of every row created
	// before migration 0173.
	Kinds []string
}

// Hears reports whether the subscription listens to kind.
func (s Subscription) Hears(kind string) bool {
	if len(s.Kinds) == 0 {
		return kind == KindTickets
	}
	for _, k := range s.Kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// RouteEventChanges returns the subscriptions that receive the "event
// published / changed" messages: the operator's (no org_id) that switched
// them on. An organization's own group never does (owner decision 2026-10-07).
func RouteEventChanges(subs []Subscription) []Subscription {
	var out []Subscription
	for _, s := range subs {
		if s.OrgID == "" && s.OnEventChanges {
			out = append(out, s)
		}
	}
	return out
}

// Route returns the subscriptions that must receive a TICKET trigger for
// orgID: those of kind "tickets", with the per-chat paid / refunded switches.
// The shop's triggers go through RouteShop.
func Route(subs []Subscription, orgID string, trigger Trigger) []Subscription {
	var out []Subscription
	for _, s := range subs {
		if s.OrgID != "" && s.OrgID != orgID {
			continue
		}
		switch trigger {
		case TriggerOrderPaid:
			if s.Hears(KindTickets) && s.OnOrderPaid {
				out = append(out, s)
			}
		case TriggerTicketRefunded:
			if s.Hears(KindTickets) && s.OnTicketRefunded {
				out = append(out, s)
			}
		}
	}
	return out
}

// ErrNotFound: the order or ticket an event names does not exist (any more).
var ErrNotFound = errors.New("salesnotify: not found")

// Store is what the notifier reads and writes.
type Store interface {
	Subscriptions(ctx context.Context) ([]Subscription, error)
	SaleByOrder(ctx context.Context, orderID string) (Sale, error)
	// MetaNames returns the stored names of the organization's Meta campaign
	// and ad ids.
	MetaNames(ctx context.Context, orgID string, ids []string) (map[string]string, error)
	TicketCart(ctx context.Context, orgID, orderID string) (ShopOrder, error)
	// ShopOrder reads one merchandise shop order of the organization.
	ShopOrder(ctx context.Context, orgID, orderID string) (ShopOrder, error)
	// ShopMode says how much of the shop the organization has today (full,
	// orders only, none): shop announcements go out for the first two only.
	ShopMode(ctx context.Context, orgID string) (orgmodules.Mode, error)
	RefundByTicket(ctx context.Context, ticketID string) (Refund, error)
	// Claim records key and reports whether this call was the first.
	Claim(ctx context.Context, key string) (bool, error)
	// UpdateChatID follows a group upgraded to a supergroup.
	UpdateChatID(ctx context.Context, subscriptionID, chatID string) error
	// RecordDelivery stores the last delivery error ("" clears it).
	RecordDelivery(ctx context.Context, subscriptionID, lastError string) error
}

// Sender delivers one message to one chat.
type Sender interface {
	Send(ctx context.Context, chatID, text string) error
}

// Dispatcher is the outbox leg. Construct with NewDispatcher and start Run.
type Dispatcher struct {
	store     Store
	sender    Sender
	logger    *slog.Logger
	queue     chan outbox.Event
	eventsBot string
	// deliveryButtons: the delivery group's card goes out with step buttons
	// (SHOP_DELIVERY_BUTTONS_ENABLED). Off, it is the plain text message of
	// before the buttons existed.
	deliveryButtons bool
	// names resolves Meta ids of the "Source" line (source.go).
	names adNames
}

// NewDispatcher returns the leg; a nil sender (no bot token configured)
// makes Dispatch a no-op.
func NewDispatcher(store Store, sender Sender, logger *slog.Logger) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Dispatcher{store: store, sender: sender, logger: logger, queue: make(chan outbox.Event, queueSize)}
}

// WithEventsBot names the Telegram event-center bot (spec 28 §10 step 7):
// every sale and refund message then ends with a link to it, so an
// organizer reading the sales feed is one tap from creating or editing an
// event. Empty leaves the messages as they are.
func (d *Dispatcher) WithEventsBot(username string) *Dispatcher {
	if d != nil {
		d.eventsBot = strings.TrimPrefix(strings.TrimSpace(username), "@")
	}
	return d
}

// WithDeliveryButtons switches the step buttons of the delivery card on
// (spec 61 section 7b). Off is the default: the card is a plain text message
// and nothing is remembered for editing. A card sent while it was on is still
// edited when its order moves, with the buttons removed.
func (d *Dispatcher) WithDeliveryButtons(on bool) *Dispatcher {
	if d != nil {
		d.deliveryButtons = on
	}
	return d
}

// withFooter appends the event-center bot link when one is configured.
func (d *Dispatcher) withFooter(text string) string {
	if d == nil || d.eventsBot == "" {
		return text
	}
	return text + "\n\n" + EventsBotFooter(d.eventsBot)
}

// Dispatch implements outbox.Dispatcher. It only queues the event and never
// returns an error — see the package doc.
func (d *Dispatcher) Dispatch(_ context.Context, ev outbox.Event) error {
	if d == nil || d.sender == nil {
		return nil
	}
	// vip is on the event since MA-17; an event without the key (an older
	// row in the outbox) still goes to the send-time DB check.
	if v, has := ev.Payload["vip"].(bool); ev.EventType == EventTicketScanned && has && !v {
		return nil
	}
	if ev.EventType == EventTicketScanned && !isVIPAdmission(ev) {
		return nil // every scan is an event: only a first admission can be a VIP's
	}
	switch ev.EventType {
	case EventOrderPaid, EventTicketRefunded, EventTicketCancelled, EventRefundBlockedScanned, EventScanExceptionGranted,
		EventShopOrderPaid, EventShopOrderRefunded, EventShopOrderManualReview, EventShopOrderFulfillmentChanged,
		EventTicketScanned, EventScanConflict:
	default:
		return nil
	}
	select {
	case d.queue <- ev:
	default:
		d.logger.Warn("sales.notify: queue full, notification dropped",
			"event_type", ev.EventType, "aggregate_id", ev.AggregateID)
	}
	return nil
}

// Run delivers queued events until ctx ends.
func (d *Dispatcher) Run(ctx context.Context) {
	if d == nil || d.sender == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-d.queue:
			d.Handle(ctx, ev)
		}
	}
}

// Handle announces one event synchronously. Failures are logged, never
// returned: a notification is best effort.
func (d *Dispatcher) Handle(ctx context.Context, ev outbox.Event) {
	defer func() {
		if r := recover(); r != nil {
			d.logger.Error("sales.notify: panic while handling event", "event_type", ev.EventType, "panic", fmt.Sprint(r))
		}
	}()
	switch ev.EventType {
	case EventShopOrderPaid, EventShopOrderRefunded, EventShopOrderManualReview:
		d.handleShop(ctx, ev)
		return
	case EventShopOrderFulfillmentChanged:
		d.handleShopStep(ctx, ev)
		return
	case EventTicketScanned, EventScanConflict:
		d.handleScanNotice(ctx, ev)
		return
	}
	key, trigger, text, orgID, sale, err := d.compose(ctx, ev)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			d.logger.Warn("sales.notify: could not build notification",
				"event_type", ev.EventType, "aggregate_id", ev.AggregateID, "error", err.Error())
		}
		return
	}
	subs, err := d.store.Subscriptions(ctx)
	if err != nil {
		d.logger.Warn("sales.notify: load subscriptions", "error", err.Error())
		return
	}
	targets := Route(subs, orgID, trigger)
	if len(targets) == 0 {
		return
	}
	first, err := d.store.Claim(ctx, key)
	if err != nil {
		d.logger.Warn("sales.notify: claim", "key", key, "error", err.Error())
		return
	}
	if !first {
		return // an outbox retry, or the sibling event of the same refund
	}
	// Names are looked up only for a message that is really going out.
	if sale != nil {
		d.nameAds(ctx, sale)
		text = d.withFooter(FormatSale(*sale))
	}
	for _, sub := range targets {
		_ = d.deliver(ctx, sub, text)
	}
}

// compose loads what the event is about and renders the message.
func (d *Dispatcher) compose(ctx context.Context, ev outbox.Event) (key string, trigger Trigger, text, orgID string, sale *Sale, err error) {
	switch ev.EventType {
	case EventOrderPaid:
		id := payloadString(ev.Payload, "order_id", ev.AggregateID)
		s, err := d.store.SaleByOrder(ctx, id)
		if err != nil {
			return "", 0, "", "", nil, err
		}
		cart, err := d.store.TicketCart(ctx, s.OrgID, id)
		if err != nil {
			// Keep the ticket announcement even if the shop lookup fails.
			d.logger.Warn("sales.notify: ticket cart", "order_id", id, "error", err.Error())
		} else {
			s.Cart = cart
		}
		return "paid:" + id, TriggerOrderPaid, "", s.OrgID, &s, nil
	case EventRefundBlockedScanned:
		id := payloadString(ev.Payload, "ticket_id", ev.AggregateID)
		r, err := d.store.RefundByTicket(ctx, id)
		if err != nil {
			return "", 0, "", "", nil, err
		}
		// The event row id keeps two blocks of one ticket apart (one per day
		// and actor), while an outbox retry of the same row stays a no-op.
		return "scanblock:" + ev.ID, TriggerTicketRefunded, d.withFooter(FormatRefundBlocked(r, payloadString(ev.Payload, "actor", ""))), r.OrgID, nil, nil
	case EventScanExceptionGranted:
		id := payloadString(ev.Payload, "ticket_id", ev.AggregateID)
		r, err := d.store.RefundByTicket(ctx, id)
		if err != nil {
			return "", 0, "", "", nil, err
		}
		text := FormatScanException(r, payloadString(ev.Payload, "note", ""), payloadString(ev.Payload, "expires_at", ""))
		return "scanexc:" + ev.ID, TriggerTicketRefunded, d.withFooter(text), r.OrgID, nil, nil
	default: // v1.ticket.refunded / v1.ticket.cancelled
		id := payloadString(ev.Payload, "ticket_id", ev.AggregateID)
		r, err := d.store.RefundByTicket(ctx, id)
		if err != nil {
			return "", 0, "", "", nil, err
		}
		// A provider refund names its amount on the event before the ticket
		// row carries it.
		if r.Amount == 0 {
			if amt, ok := payloadInt(ev.Payload, "amount"); ok {
				r.Amount = amt
			}
		}
		return "refund:" + id, TriggerTicketRefunded, d.withFooter(FormatRefund(r)), r.OrgID, nil, nil
	}
}

// AnnounceEventChange posts text to every operator subscription that switched
// event messages on (RouteEventChanges). It is the one door the event watcher
// (internal/platform/eventwatch) uses, so delivery, the supergroup migration
// and the last_error bookkeeping stay in this package. Best effort: nothing
// is returned, and a Dispatcher without a bot token does nothing.
func (d *Dispatcher) AnnounceEventChange(ctx context.Context, text string) {
	if d == nil || d.sender == nil {
		return
	}
	subs, err := d.store.Subscriptions(ctx)
	if err != nil {
		d.logger.Warn("sales.notify: load subscriptions for an event message", "error", err.Error())
		return
	}
	for _, sub := range RouteEventChanges(subs) {
		_ = d.deliver(ctx, sub, text)
	}
}

// AnnounceToOrg posts text to the organization's OWN sales chats (rows of
// sales_notification_subscriptions with that org_id, whatever their sale and
// refund switches) and never to the operator's: it carries a buyer's message
// to that organizer (the hosted page's contact form, contactform). It answers
// how many chats the organization has and how many took the text, so the
// caller can retry when none did; err means the chats could not be listed.
// A dispatcher without a Telegram sender has no chats.
func (d *Dispatcher) AnnounceToOrg(ctx context.Context, orgID, text string) (chats, delivered int, err error) {
	if d == nil || d.sender == nil || orgID == "" {
		return 0, 0, nil
	}
	subs, err := d.store.Subscriptions(ctx)
	if err != nil {
		d.logger.Warn("sales.notify: load subscriptions for an organization message", "error", err.Error())
		return 0, 0, err
	}
	for _, sub := range subs {
		// A shop-only chat (the logistics group) is not where a buyer's
		// message to the organizer belongs.
		if sub.OrgID == orgID && sub.Hears(KindTickets) {
			chats++
			if d.deliver(ctx, sub, text) == nil {
				delivered++
			}
		}
	}
	return chats, delivered, nil
}

// deliver sends text to one chat, following a supergroup migration once and
// recording the outcome on the subscription. It returns the send error.
func (d *Dispatcher) deliver(ctx context.Context, sub Subscription, text string) error {
	err := d.sender.Send(ctx, sub.ChatID, text)
	var mig *MigratedError
	if errors.As(err, &mig) {
		d.logger.Info("sales.notify: chat upgraded to a supergroup",
			"subscription", sub.Name, "from", sub.ChatID, "to", mig.NewChatID)
		if uerr := d.store.UpdateChatID(ctx, sub.ID, mig.NewChatID); uerr != nil {
			d.logger.Warn("sales.notify: could not store the new chat id", "subscription", sub.Name, "error", uerr.Error())
		}
		err = d.sender.Send(ctx, mig.NewChatID, text)
	}
	lastErr := ""
	if err != nil {
		lastErr = err.Error()
		d.logger.Warn("sales.notify: delivery failed", "subscription", sub.Name, "error", lastErr)
	}
	if rerr := d.store.RecordDelivery(ctx, sub.ID, lastErr); rerr != nil {
		d.logger.Warn("sales.notify: could not record delivery", "subscription", sub.Name, "error", rerr.Error())
	}
	return err
}

func payloadString(p map[string]any, key, fallback string) string {
	if v, ok := p[key].(string); ok && v != "" {
		return v
	}
	return fallback
}

func payloadBool(p map[string]any, key string) bool {
	v, _ := p[key].(bool)
	return v
}

func payloadInt(p map[string]any, key string) (int64, bool) {
	switch v := p[key].(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	}
	return 0, false
}
