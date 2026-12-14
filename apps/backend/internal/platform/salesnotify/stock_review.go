package salesnotify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

type missingItem struct {
	VariantID uuid.UUID `json:"variant_id"`
	Ordered   int32     `json:"ordered"`
	Available int32     `json:"available"`
}

func stockReviewText(s ShopOrder, event string, start time.Time, zone string, short []missingItem) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<b>Товара не хватило</b> · %s\n", esc(clip(s.OrgName, 100)))
	writeShopHeader(&b, "ru", s.Order)
	writeEvent(&b, clip(event, 150), start, zone, "")
	writeShopBuyer(&b, s.Order)
	fmt.Fprintf(&b, "За товар уплачено %s\nНе хватило\n", shopMoney(s.Order.Total, s.Order.Currency, "ru"))
	names := make(map[uuid.UUID]string)
	for _, item := range s.Items {
		if item.VariantID != nil {
			names[*item.VariantID] = shopItemName(item)
		}
	}
	for i, item := range short {
		name := names[item.VariantID]
		if name == "" {
			name = item.VariantID.String()
		}
		line := fmt.Sprintf("• %s × %d\n", esc(clip(name, maxShopItemName)), item.Ordered-item.Available)
		if utf8.RuneCountInString(b.String())+utf8.RuneCountInString(line) > shopMessageBudget {
			fmt.Fprintf(&b, "Ещё позиций — %d\n", len(short)-i)
			break
		}
		b.WriteString(line)
	}
	return b.String() + "Откройте заказ и выберите «Вернуть деньги за товар» или «Оплачено, выдадим»."
}

// StockReviewHandler sends buyer details only to personal event bot chats.
func (s *PGStore) StockReviewHandler(bot Sender) worker.HandlerFunc {
	return func(ctx context.Context, payload []byte) error {
		var job struct {
			Org   uuid.UUID     `json:"org_id"`
			Order uuid.UUID     `json:"order_id"`
			Short []missingItem `json:"short_items"`
		}
		if err := json.Unmarshal(payload, &job); err != nil {
			return err
		}
		order, err := s.ShopOrder(ctx, job.Org.String(), job.Order.String())
		if err != nil {
			return err
		}
		o := order.Order
		if o.Origin != "ticket_cart" || o.Status != shop.StatusManualReview || o.ReviewReason == nil || *o.ReviewReason != shop.ReviewLatePaymentNoStock {
			return nil
		}
		if bot == nil {
			return errors.New("stock review: event bot is not configured")
		}
		var event, zone string
		var start time.Time
		err = s.pool.QueryRow(ctx, `SELECT e.name,s.start_at,coalesce(v.timezone,'')
 FROM sessions s JOIN events e ON e.id=s.event_id
 LEFT JOIN venues v ON v.id=s.venue_id
 WHERE s.id=$1 AND e.org_id=$2`, o.PickupSessionID, o.OrgID).Scan(&event, &start, &zone)
		if err != nil {
			return err
		}
		// Migration 0172 calls the shop edit permission shop.manage. Prefer
		// shop.update exclusively when present in the permission catalog.
		rows, err := s.pool.Query(ctx, `SELECT DISTINCT l.telegram_user_id::text
 FROM memberships m
 JOIN organizations org ON org.id=m.org_id AND org.deleted_at IS NULL
 JOIN users u ON u.id=m.user_id AND u.deactivated_at IS NULL
 JOIN bot_telegram_links l ON l.user_id=u.id AND l.revoked_at IS NULL
 JOIN roles r ON r.name=m.role AND r.org_id IS NULL
 JOIN role_permissions rp ON rp.role_id=r.id
 WHERE m.org_id=$1 AND m.status='active' AND rp.permission_id=COALESCE(
 (SELECT id FROM permissions WHERE name='shop.update'),
 (SELECT id FROM permissions WHERE name='shop.manage'))`, o.OrgID)
		if err != nil {
			return err
		}
		chats, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		msg := stockReviewText(order, event, start, zone, job.Short)
		var sendErr error
		for _, chat := range chats {
			// Claim before sending: even an ambiguous Telegram timeout must not
			// cause a second send to this chat when the job runs again.
			first, err := s.Claim(ctx, "shortage:"+o.ID.String()+":"+chat)
			if err != nil {
				return err
			}
			if first {
				if err := bot.Send(ctx, chat, msg); err != nil {
					sendErr = errors.New("stock review: Telegram delivery failed")
				}
			}
		}
		return sendErr
	}
}
