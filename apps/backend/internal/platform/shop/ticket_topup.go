package shop

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mytickets"
)

var (
	ErrTopUpUnavailable = invalid("shop.topup_unavailable", "Products are no longer available for this ticket order.")
	ErrTopUpPending     = newErr(http.StatusConflict, "shop.topup_pending", "A product order is already waiting for payment for these tickets.")
)

// Only the primary session shown for this ticket order is used for pickup.
// The session-level sales window and each offer's cutoff apply independently.
const topUpOffersSQL = `
	FROM orders o
	JOIN sessions s ON s.id = o.session_id AND s.event_id = o.event_id
	JOIN events e ON e.id = s.event_id AND e.org_id = o.org_id AND e.deleted_at IS NULL
	JOIN shop_settings ss ON ss.org_id = o.org_id AND ss.enabled AND ss.currency = s.currency AND ss.currency = o.currency
	JOIN event_shop_offers f ON f.event_id = e.id AND f.org_id = o.org_id
	JOIN shop_products p ON p.id = f.product_id AND p.org_id = o.org_id
	JOIN shop_variants v ON v.product_id = p.id AND v.deleted_at IS NULL
	WHERE o.org_id = $1 AND o.id = ANY($2::uuid[])
	  AND o.status IN ('paid', 'partially_refunded')
	  AND s.deleted_at IS NULL AND s.status = 'scheduled' AND s.sales_mode = 'platform'
	  AND clock_timestamp() < LEAST(s.sales_end_at, s.start_at - f.cutoff_minutes * interval '1 minute')
	  AND NOT EXISTS (SELECT 1 FROM session_sales_states st WHERE st.session_id = s.id AND st.state IN ('soon', 'sold_out'))
	  AND EXISTS (
	      SELECT 1 FROM ticket_tiers tt
	      WHERE tt.session_id = s.id AND tt.deleted_at IS NULL AND tt.is_open AND tt.admits
	        AND (tt.sale_window_start IS NULL OR tt.sale_window_start <= clock_timestamp())
	        AND (tt.sale_window_end IS NULL OR tt.sale_window_end >= clock_timestamp())
	  )
	  AND EXISTS (
	      SELECT 1 FROM tickets t LEFT JOIN ticket_tiers tt ON tt.id = t.tier_id
	      WHERE t.checkout_session_id = o.checkout_session_id AND (t.order_id IS NULL OR t.order_id = o.id)
	        AND t.session_id = s.id AND t.status = 'active' AND COALESCE(tt.admits, true)
	  )
	  AND p.status = 'active' AND p.kind = 'physical' AND p.deleted_at IS NULL`

const topUpStockSQL = " AND (NOT v.track_stock OR v.stock > (" + gen.ShopHeldSQL + "))"

// TopUpAvailability takes order IDs already listed for the authenticated buyer.
func TopUpAvailability(ctx context.Context, q *gen.Queries, orgID uuid.UUID, orderIDs []uuid.UUID) (map[uuid.UUID]bool, error) {
	available := make(map[uuid.UUID]bool)
	if len(orderIDs) == 0 {
		return available, nil
	}
	closed, err := moduleClosed(ctx, q, orgID, time.Now())
	if err != nil || closed {
		return available, err
	}
	rows, err := q.DB().Query(ctx, "SELECT DISTINCT o.id "+topUpOffersSQL+topUpStockSQL, orgID, orderIDs)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	for _, id := range ids {
		available[id] = true
	}
	return available, err
}

type TopUpOffer struct {
	ProductID     uuid.UUID `json:"product_id"`
	VariantID     uuid.UUID `json:"variant_id"`
	ProductTitle  string    `json:"product_title"`
	VariantTitle  string    `json:"variant_title"`
	PriceMinor    int64     `json:"price_minor"`
	MaxQty        int       `json:"max_qty"`
	MaxPerProduct int       `json:"max_per_product"`
}

type TopUpCatalog struct {
	Currency      string       `json:"currency"`
	AgeGateMinAge *int32       `json:"age_gate_min_age,omitempty"`
	Offers        []TopUpOffer `json:"offers"`
}

func (s *Service) TicketTopUpCatalog(ctx context.Context, sess mytickets.Session, orderID uuid.UUID) (TopUpCatalog, error) {
	if err := s.ready(); err != nil {
		return TopUpCatalog{}, err
	}
	if _, err := mytickets.ReadTopUpOrder(ctx, s.q, sess, orderID, false); err != nil {
		return TopUpCatalog{}, topUpOrderError(err)
	}
	closed, err := moduleClosed(ctx, s.q, sess.OrgID, time.Now())
	if err != nil {
		return TopUpCatalog{}, err
	}
	if closed {
		return TopUpCatalog{}, ErrTopUpUnavailable
	}
	pricing, err := salePricing(ctx, s.q.DB(), sess.OrgID, false)
	if err != nil {
		return TopUpCatalog{}, err
	}
	rows, err := s.q.DB().Query(ctx, `
		SELECT ss.currency, ss.age_gate_min_age, p.id, v.id, p.title, v.title, v.price_minor, v.compare_at_minor,
		       LEAST(ss.max_line_qty, f.max_per_order, CASE WHEN v.track_stock THEN v.stock - (`+gen.ShopHeldSQL+`) ELSE 99 END),
		       f.max_per_order`+topUpOffersSQL+topUpStockSQL+`
		ORDER BY f.position, p.id, v.position, v.id`, sess.OrgID, []uuid.UUID{orderID})
	if err != nil {
		return TopUpCatalog{}, err
	}
	defer rows.Close()
	var catalog TopUpCatalog
	for rows.Next() {
		var offer TopUpOffer
		var v gen.ShopVariantRow
		if err := rows.Scan(&catalog.Currency, &catalog.AgeGateMinAge, &offer.ProductID, &offer.VariantID,
			&offer.ProductTitle, &offer.VariantTitle, &v.PriceMinor, &v.CompareAtMinor, &offer.MaxQty, &offer.MaxPerProduct); err != nil {
			return TopUpCatalog{}, err
		}
		v.ID, v.ProductID = offer.VariantID, offer.ProductID
		offer.PriceMinor = PriceAt(v, pricing.Sales, pricing.ServerNow).PriceMinor
		catalog.Offers = append(catalog.Offers, offer)
	}
	if err := rows.Err(); err != nil {
		return TopUpCatalog{}, err
	}
	if len(catalog.Offers) == 0 {
		return TopUpCatalog{}, ErrTopUpUnavailable
	}
	return catalog, nil
}

// TicketTopUpStore checks ownership before the HTTP handler resolves payment
// configuration. PlaceTicketTopUp checks ownership again under the order lock.
func (s *Service) TicketTopUpStore(ctx context.Context, sess mytickets.Session, orderID uuid.UUID) (Storefront, error) {
	if err := s.ready(); err != nil {
		return Storefront{}, err
	}
	if _, err := mytickets.ReadTopUpOrder(ctx, s.q, sess, orderID, false); err != nil {
		return Storefront{}, topUpOrderError(err)
	}
	org, err := s.q.GetOrganizationByID(ctx, sess.OrgID)
	if err != nil {
		return Storefront{}, err
	}
	settings, err := s.GetSettings(ctx, sess.OrgID)
	return Storefront{Org: org, Settings: settings}, err
}

type ticketTopUp struct {
	session mytickets.Session
	orderID uuid.UUID
}

func (s *Service) PlaceTicketTopUp(ctx context.Context, sess mytickets.Session, orderID uuid.UUID, in CheckoutInput) (PlacedOrder, error) {
	return s.PlaceOrder(ctx, CheckoutInput{
		OrgID: sess.OrgID, Items: in.Items, AgeConfirmed: in.AgeConfirmed,
		ExpectedSubtotalMinor: in.ExpectedSubtotalMinor, HoldFor: in.HoldFor,
		PaymentReady: in.PaymentReady, ChannelID: in.ChannelID, ClientKeyHash: in.ClientKeyHash,
		topUp: &ticketTopUp{session: sess, orderID: orderID},
	})
}

func topUpOrderError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrOrderNotFound
	}
	return err
}

func lockTopUpOrder(ctx context.Context, q *gen.Queries, topup ticketTopUp) (mytickets.TopUpOrder, error) {
	order, err := mytickets.ReadTopUpOrder(ctx, q, topup.session, topup.orderID, true)
	if err != nil {
		return order, topUpOrderError(err)
	}
	if _, err := q.LockSessionSalesMode(ctx, order.SessionID); errors.Is(err, pgx.ErrNoRows) {
		return order, ErrTopUpUnavailable
	} else if err != nil {
		return order, err
	}
	var pending bool
	err = q.DB().QueryRow(ctx, `
		SELECT EXISTS (
		    SELECT 1 FROM shop_orders WHERE ticket_order_id = $1 AND org_id = $2 AND origin = 'ticket_topup'
		      AND ((status = 'pending_payment' AND expires_at > clock_timestamp())
		        OR (status = 'manual_review' AND review_reason = $3))
		)`, order.ID, topup.session.OrgID, ReviewPaymentUnconfirmed).Scan(&pending)
	if err == nil && pending {
		return order, ErrTopUpPending
	}
	return order, err
}

func checkTopUpItems(ctx context.Context, q *gen.Queries, orgID, orderID uuid.UUID, ids []uuid.UUID, items []CheckoutItem) error {
	rows, err := q.DB().Query(ctx, `SELECT v.id, p.id, f.max_per_order`+topUpOffersSQL+
		` AND v.id = ANY($3::uuid[]) FOR SHARE OF f, p`, orgID, []uuid.UUID{orderID}, ids)
	if err != nil {
		return err
	}
	type limit struct {
		variantID, productID uuid.UUID
		max                  int32
	}
	limits, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (limit, error) {
		var l limit
		err := row.Scan(&l.variantID, &l.productID, &l.max)
		return l, err
	})
	if err != nil {
		return err
	}
	if len(limits) != len(ids) {
		return ErrTopUpUnavailable
	}
	byVariant := make(map[uuid.UUID]limit, len(limits))
	for _, l := range limits {
		byVariant[l.variantID] = l
	}
	qty := make(map[uuid.UUID]int)
	for _, item := range items {
		l := byVariant[item.VariantID]
		qty[l.productID] += item.Qty
		if qty[l.productID] > int(l.max) {
			return invalid("shop.invalid_items", "A product exceeds the quantity limit.")
		}
	}
	return nil
}

// RecordTopUpPayment links a provider's known payment ID before the provider
// call. The regular shop webhook can then find even a very early callback.
func (s *Service) RecordTopUpPayment(ctx context.Context, o gen.ShopOrderRow, provider, paymentID string, cfg gen.PaymentConfigRef) (gen.PaymentIntentRow, error) {
	var intent gen.PaymentIntentRow
	err := s.inTx(ctx, func(_ pgx.Tx, q *gen.Queries) error {
		current, err := q.GetShopOrderForUpdate(ctx, o.ID, o.OrgID)
		if err != nil {
			return err
		}
		if current.Origin != "ticket_topup" || current.Status != StatusPendingPayment ||
			current.PaymentIntentID != nil || current.ExpiresAt == nil || !time.Now().Before(*current.ExpiresAt) {
			return ErrTopUpUnavailable
		}
		intent, err = q.InsertHostedPaymentAttempt(ctx, nil, o.OrgID, provider, paymentID, current.Total, current.Currency, cfg)
		if err != nil {
			return err
		}
		return q.SetShopOrderPayment(ctx, o.ID, intent.ID, provider)
	})
	return intent, err
}

// SetPaymentConfig records the payment configuration a recorded attempt's page
// is asked for with, before the provider is called.
func (s *Service) SetPaymentConfig(ctx context.Context, orgID uuid.UUID, provider, paymentID string, cfg gen.PaymentConfigRef) error {
	return s.q.SetPaymentIntentConfig(ctx, orgID, provider, paymentID, cfg)
}

func (s *Service) FinishTopUpPayment(ctx context.Context, o gen.ShopOrderRow, intentID uuid.UUID, paymentURL string) (gen.ShopOrderRow, string, error) {
	saved, err := s.q.SetPaymentIntentHostedURL(ctx, intentID, paymentURL)
	if err != nil || saved {
		return o, paymentURL, err
	}
	current, err := s.q.GetShopOrder(ctx, o.ID, o.OrgID)
	return current, "", err
}
