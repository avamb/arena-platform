// Package handoverlist lists and records product pickup for an event session.
package handoverlist

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

const (
	ShopOrder   = "shop_order"
	GoodsTicket = "goods_ticket"
	MaxPageSize = 500
	MaxSearch   = 200
)

var (
	ErrNotFound    = errors.New("pickup session or product not found")
	ErrReason      = errors.New("enter a reason of 1 to 500 characters")
	ErrInvalid     = errors.New("invalid pickup request")
	ErrUnavailable = errors.New("pickup service unavailable")
	ErrOrderMoved  = errors.New("the order changed, retry the pickup action")
)

type Scope struct {
	OrgID, EventID, SessionID uuid.UUID
}

type Entry struct {
	Source          string     `json:"source"`
	TargetID        uuid.UUID  `json:"target_id"`
	LineID          uuid.UUID  `json:"line_id"`
	BuyerName       string     `json:"buyer_name"`
	BuyerEmail      string     `json:"buyer_email"`
	BuyerPhone      *string    `json:"buyer_phone"`
	OrderNumber     *int64     `json:"order_number"`
	ProductName     string     `json:"product_name"`
	VariantName     string     `json:"variant_name"`
	Quantity        int32      `json:"quantity"`
	FulfillmentStep string     `json:"fulfillment_step"`
	HandedOver      bool       `json:"handed_over"`
	HandedAt        *time.Time `json:"handed_at"`
	HandedBy        *uuid.UUID `json:"handed_by"`
	HandedByName    *string    `json:"handed_by_name"`
}

type Actor struct {
	UserID uuid.UUID
	Via    string
}

type Service struct {
	db    shop.DB
	shop  *shop.Service
	audit audit.Writer
}

func New(db shop.DB, orders *shop.Service, writer audit.Writer) *Service {
	return &Service{db: db, shop: orders, audit: writer}
}

func (s *Service) List(ctx context.Context, scope Scope, search string, limit, offset int) ([]Entry, error) {
	if s.db == nil {
		return nil, ErrUnavailable
	}
	search = strings.TrimSpace(search)
	if !validText(search, MaxSearch) || limit < 1 || limit > MaxPageSize || offset < 0 {
		return nil, ErrInvalid
	}
	var id uuid.UUID
	if err := s.db.QueryRow(ctx, sessionScopeSQL, scope.OrgID, scope.EventID, scope.SessionID).Scan(&id); err != nil {
		return nil, scopedError(err)
	}
	rows, err := s.db.Query(ctx, listSQL, scope.OrgID, scope.EventID, scope.SessionID, search, limit, offset)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Entry, error) {
		var e Entry
		err := row.Scan(&e.Source, &e.TargetID, &e.LineID, &e.BuyerName, &e.BuyerEmail, &e.BuyerPhone,
			&e.OrderNumber, &e.ProductName, &e.VariantName, &e.Quantity, &e.FulfillmentStep,
			&e.HandedOver, &e.HandedAt, &e.HandedBy, &e.HandedByName)
		return e, err
	})
}

func (s *Service) Mark(ctx context.Context, scope Scope, source string, id uuid.UUID, actor Actor) (bool, error) {
	return s.change(ctx, scope, source, id, actor, "")
}

func (s *Service) Unmark(ctx context.Context, scope Scope, source string, id uuid.UUID, actor Actor, reason string) (bool, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || !validText(reason, shop.MaxReasonLen) {
		return false, ErrReason
	}
	return s.change(ctx, scope, source, id, actor, reason)
}

func validText(value string, limit int) bool {
	return utf8.ValidString(value) && utf8.RuneCountInString(value) <= limit && !strings.ContainsRune(value, 0)
}

func scopedError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func (s *Service) change(ctx context.Context, scope Scope, source string, id uuid.UUID, actor Actor, reason string) (bool, error) {
	if (source != ShopOrder && source != GoodsTicket) || id == uuid.Nil ||
		actor.UserID == uuid.Nil || (actor.Via != "web" && actor.Via != "bot") {
		return false, ErrInvalid
	}
	if s.db == nil || (source == ShopOrder && s.shop == nil) {
		return false, ErrUnavailable
	}

	// Read the payment before opening the transaction. The first statement
	// inside it must lock that payment, ahead of the shop order's row lock.
	var paymentID *uuid.UUID
	if source == ShopOrder {
		err := s.db.QueryRow(ctx, shopPaymentSQL, scope.OrgID, scope.EventID, scope.SessionID, id).Scan(&paymentID)
		if err != nil {
			return false, scopedError(err)
		}
	}
	var changed bool
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{}, func(tx pgx.Tx) error {
		var err error
		if source == GoodsTicket {
			changed, err = s.changeTicket(ctx, tx, scope, id, actor, reason)
		} else {
			changed, err = s.changeOrder(ctx, tx, scope, id, paymentID, actor, reason)
		}
		return err
	})
	return changed && err == nil, err
}

func (s *Service) changeTicket(ctx context.Context, tx pgx.Tx, scope Scope, id uuid.UUID, actor Actor, reason string) (bool, error) {
	q := gen.New(tx)
	if err := q.LockHandoverTicket(ctx, scope.OrgID, scope.EventID, scope.SessionID, id); err != nil {
		return false, scopedError(err)
	}
	if reason == "" {
		count, err := q.MarkGoodsHandover(ctx, id, scope.OrgID, &actor.UserID, actor.Via)
		return count != 0, err
	}
	count, err := q.UnmarkGoodsHandover(ctx, id, scope.OrgID)
	if err != nil || count == 0 {
		return false, err
	}
	if !audit.IsDurableInTx(s.audit) {
		return false, ErrUnavailable
	}
	err = s.audit.WriteTx(ctx, tx, audit.Event{
		OccurredAt: time.Now().UTC(), ActorType: "user", ActorID: actor.UserID.String(),
		Action: "goods_handover.removed", ResourceType: "ticket", ResourceID: id.String(),
		Metadata: map[string]any{
			"reason": reason, "org_id": scope.OrgID, "event_id": scope.EventID,
			"session_id": scope.SessionID, "via": actor.Via,
		},
	})
	return err == nil, err
}

func (s *Service) changeOrder(ctx context.Context, tx pgx.Tx, scope Scope, id uuid.UUID, paymentID *uuid.UUID, actor Actor, reason string) (bool, error) {
	if paymentID != nil {
		if err := refunds.LockPayment(ctx, tx, *paymentID); err != nil {
			return false, err
		}
	}
	var lockedPayment *uuid.UUID
	if err := tx.QueryRow(ctx, lockShopOrderSQL, scope.OrgID, scope.EventID, scope.SessionID, id).Scan(&lockedPayment); err != nil {
		return false, scopedError(err)
	}
	if (paymentID == nil) != (lockedPayment == nil) || (paymentID != nil && *paymentID != *lockedPayment) {
		return false, ErrOrderMoved
	}
	in := shop.StepInput{Via: shop.ViaEventCenterWeb, ActorUserID: &actor.UserID, Reason: reason}
	if actor.Via == "bot" {
		in.Via = shop.ViaTelegramBot
	}
	if err := tx.QueryRow(ctx, actorNameSQL, actor.UserID).Scan(&in.ActorName); err != nil {
		return false, err
	}
	if reason != "" {
		return s.shop.UndoPickupHandover(ctx, tx, scope.OrgID, id, in)
	}
	result, err := s.shop.SetFulfillmentStep(ctx, tx, scope.OrgID, id, shop.StepHandedOver, in)
	return result.Changed, err
}
