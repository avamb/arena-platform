package shop

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/geotz"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/richtext"
)

var (
	ErrSaleNotFound     = newErr(http.StatusNotFound, "shop.sale_not_found", "This sale could not be found.")
	errSaleNotEditable  = newErr(http.StatusConflict, "shop.sale_not_editable", "This change is unavailable in the current sale status. Reload the sale.")
	errSaleVersion      = newErr(http.StatusConflict, "shop.version_conflict", "Someone edited this sale. Reload it and try again.")
	errSaleExpansion    = newErr(http.StatusConflict, "shop.sale_confirmation_required", "Confirm the change to the active sale with confirm=true.")
	errSaleDeepDiscount = newErr(http.StatusConflict, "shop.sale_confirmation_required", "Confirm the discount above 50% with confirm=true.")
)

func saleInvalid(field, message string) *Error {
	err := invalid("shop.sale_invalid", message)
	err.Details = map[string]any{"field": field}
	return err
}

func normalizeSale(in *SaleInput, allowUndated bool) error {
	in.Title = strings.TrimSpace(in.Title)
	in.BadgeText = strings.TrimSpace(in.BadgeText)
	in.PageTitle = strings.TrimSpace(in.PageTitle)
	if in.Title == "" || !textOK(in.Title, 200) {
		return saleInvalid("title", "Enter a sale title of 1 to 200 characters.")
	}
	if !textOK(in.BadgeText, 40) {
		return saleInvalid("badge_text", "Enter a badge of up to 40 characters.")
	}
	if !textOK(in.PageTitle, MaxTitleLen) {
		return saleInvalid("page_title", "Enter a page title of up to 300 characters.")
	}
	if in.PageSlug != nil {
		slug, ok := NormalizeSlug(*in.PageSlug)
		if !ok || strings.IndexFunc(slug, unicode.IsSpace) >= 0 {
			return saleInvalid("page_slug", "Enter an address without spaces, slashes, question marks or hash signs.")
		}
		in.PageSlug = &slug
	}
	body, err := richtext.Sanitize(in.PageBody, PageBodyProfile)
	if err != nil {
		return saleInvalid("page_body", "Check the page text and shorten it to 200000 characters.")
	}
	in.PageBody = body
	switch in.DiscountKind {
	case "percent":
		if in.Percent == nil || *in.Percent < 1 || *in.Percent > 90 {
			return saleInvalid("percent", "Enter a percentage from 1 to 90.")
		}
	case "fixed_price":
		if in.Percent != nil || in.Scope != "selected" {
			return saleInvalid("discount_kind", "Set a price for each selected variant and clear the percentage.")
		}
	default:
		return saleInvalid("discount_kind", "Choose a percentage or a fixed price.")
	}
	switch in.Scope {
	case "all":
		if len(in.Items) != 0 {
			return saleInvalid("items", "Clear the selected products to include all products.")
		}
	case "selected":
		if len(in.Items) == 0 {
			return saleInvalid("items", "Select at least one product or variant.")
		}
	default:
		return saleInvalid("scope", "Choose all products or selected products.")
	}
	type target struct{ product, variant uuid.UUID }
	seen := make(map[target]bool, len(in.Items))
	for _, item := range in.Items {
		key := target{product: item.ProductID}
		switch in.DiscountKind {
		case "fixed_price":
			if item.VariantID == nil || *item.VariantID == uuid.Nil || item.PriceMinor == nil || *item.PriceMinor < 0 {
				return saleInvalid("items", "Select a variant and enter a non-negative price for each row.")
			}
			key.variant = *item.VariantID
		case "percent":
			if item.VariantID != nil || item.PriceMinor != nil {
				return saleInvalid("items", "Select whole products for a percentage sale.")
			}
		}
		if key.product == uuid.Nil || seen[key] {
			return saleInvalid("items", "Select each product or variant once.")
		}
		seen[key] = true
	}
	if (in.StartsAt == nil || in.EndsAt == nil) && !(allowUndated && in.StartsAt == nil && in.EndsAt == nil) {
		return saleInvalid("ends_at", "Set the start and end of the sale.")
	}
	if in.StartsAt != nil && in.EndsAt != nil {
		start := in.StartsAt.UTC().Truncate(time.Microsecond)
		end := in.EndsAt.UTC().Truncate(time.Microsecond)
		if !end.After(start) || end.Sub(start) > 90*24*time.Hour {
			return saleInvalid("ends_at", "Set the end after the start and within 90 days.")
		}
		in.StartsAt, in.EndsAt = &start, &end
	}
	return nil
}

func saleUpdateAllowed(before Sale, after SaleInput, now time.Time, confirmed bool) error {
	switch before.Status {
	case "draft":
		return nil
	case "upcoming":
		if after.StartsAt != nil && !after.StartsAt.Before(now) {
			return nil
		}
	case "active":
		if sameSaleTime(before.StartsAt, after.StartsAt) && before.Title == after.Title && before.DiscountKind == after.DiscountKind {
			if !confirmed && (after.EndsAt.After(*before.EndsAt) || saleScopeExpanded(before.SaleInput, after) ||
				(after.Percent != nil && before.Percent != nil && *after.Percent > *before.Percent)) {
				return errSaleExpansion
			}
			return nil
		}
	case "ended":
		if after.EndsAt == nil || !after.EndsAt.After(now) || !sameSaleTime(before.StartsAt, after.StartsAt) {
			return errSaleNotEditable
		}
		after.StartsAt, after.EndsAt = before.StartsAt, before.EndsAt
		if reflect.DeepEqual(before.SaleInput, after) {
			return nil
		}
	}
	return errSaleNotEditable
}

func saleScopeExpanded(before, after SaleInput) bool {
	if before.Scope == "all" {
		return false
	}
	if after.Scope == "all" {
		return true
	}
	type target struct{ product, variant uuid.UUID }
	key := func(item SaleItem) target {
		if item.VariantID != nil {
			return target{item.ProductID, *item.VariantID}
		}
		return target{product: item.ProductID}
	}
	existing := make(map[target]*int64, len(before.Items))
	for _, item := range before.Items {
		existing[key(item)] = item.PriceMinor
	}
	for _, item := range after.Items {
		price, ok := existing[key(item)]
		// A new target or a lower fixed price gives the buyer a bigger discount.
		if !ok || (price != nil && item.PriceMinor != nil && *item.PriceMinor < *price) {
			return true
		}
	}
	return false
}

func sameSaleTime(a, b *time.Time) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
}

// SaleAudit carries the request's actor and audit context into the same
// transaction as a sale change.
type SaleAudit struct {
	Writer    audit.Writer
	Event     audit.Event
	CreatedBy *uuid.UUID
}

func (a SaleAudit) write(ctx context.Context, tx pgx.Tx, sale Sale, action string, now time.Time) error {
	if a.Writer == nil {
		a.Writer = audit.NewPGWriter(nil)
	}
	ev := a.Event
	ev.OccurredAt = now
	if ev.ActorType == "" {
		ev.ActorType = "system"
	}
	ev.Action = "shop.sale." + action
	ev.ResourceType = "shop_sale"
	ev.ResourceID = sale.ID.String()
	ev.Metadata = map[string]any{"org_id": sale.OrgID.String(), "version": sale.Version, "state": sale.State}
	return a.Writer.WriteTx(ctx, tx, ev)
}

// SaleChange is one organization write. Edits and publication include the
// version shown to the organizer.
type SaleChange struct {
	Action  string
	ID      uuid.UUID
	Version int
	Confirm bool
	Input   SaleInput
	Patch   func(*SaleInput) error
	Audit   SaleAudit
}

func (s *Service) ChangeSale(ctx context.Context, orgID uuid.UUID, change SaleChange) (Sale, error) {
	var result Sale
	err := s.inTx(ctx, func(tx pgx.Tx, q *gen.Queries) error {
		if err := q.EnsureShopSettings(ctx, orgID); err != nil {
			return err
		}
		settings, err := q.GetShopSettingsForUpdate(ctx, orgID)
		if err != nil {
			return err
		}
		var before Sale
		var now time.Time
		if change.Action == "create" {
			err = tx.QueryRow(ctx, "SELECT now()").Scan(&now)
		} else {
			before, now, err = readSale(ctx, tx, orgID, change.ID)
		}
		if err != nil {
			return err
		}
		result, err = applySaleChange(ctx, tx, orgID, before, now, change)
		if err != nil {
			return err
		}
		if settings.Timezone == nil {
			if _, err := tx.Exec(ctx, "UPDATE shop_settings SET timezone = $2, updated_at = now() WHERE org_id = $1",
				orgID, ShopTimezone(settings)); err != nil {
				return err
			}
		}
		auditAction := change.Action
		if auditAction == "duplicate" {
			auditAction = "create"
		}
		return change.Audit.write(ctx, tx, result, auditAction, now)
	})
	if isUniqueViolation(err, "shop_sales_page_slug_unique") {
		err = saleInvalid("page_slug", "Choose a page address that this shop does not already use.")
	}
	return result, err
}

func applySaleChange(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, before Sale, now time.Time, change SaleChange) (Sale, error) {
	sale := before
	action := change.Action
	if (action == "update" || action == "publish") && change.Version != before.Version {
		return Sale{}, errSaleVersion
	}
	switch action {
	case "create", "duplicate":
		sale = Sale{SaleInput: change.Input, OrgID: orgID, State: "draft"}
		if action == "duplicate" {
			sale.SaleInput = before.SaleInput
			sale.StartsAt, sale.EndsAt, sale.PageSlug = nil, nil, nil
			// A copy should be editable even if the shop retired a target.
		} else {
			if err := normalizeSale(&sale.SaleInput, false); err != nil {
				return Sale{}, err
			}
			if err := checkSaleTargets(ctx, tx, orgID, sale.SaleInput, false, false); err != nil {
				return Sale{}, err
			}
		}
		if err := tx.QueryRow(ctx, insertSaleSQL, orgID, change.Audit.CreatedBy, sale.SaleInput).Scan(&sale.ID); err != nil {
			return Sale{}, err
		}
	case "update":
		if before.Status == "stopped" {
			return Sale{}, errSaleNotEditable
		}
		if err := change.Patch(&sale.SaleInput); err != nil {
			return Sale{}, err
		}
		if err := normalizeSale(&sale.SaleInput, before.Status == "draft" && before.StartsAt == nil); err != nil {
			return Sale{}, err
		}
		if err := saleUpdateAllowed(before, sale.SaleInput, now, change.Confirm); err != nil {
			return Sale{}, err
		}
	case "publish":
		if before.Status != "draft" {
			return Sale{}, errSaleNotEditable
		}
		if err := normalizeSale(&sale.SaleInput, false); err != nil {
			return Sale{}, err
		}
		sale.State = "published"
	case "stop":
		if before.Status != "active" && before.Status != "upcoming" {
			return Sale{}, errSaleNotEditable
		}
		sale.State, sale.StoppedAt = "stopped", &now
	case "delete":
		if before.Status != "draft" {
			return Sale{}, errSaleNotEditable
		}
		_, err := tx.Exec(ctx, "DELETE FROM shop_sales WHERE org_id = $1 AND id = $2", orgID, sale.ID)
		return sale, err
	default:
		return Sale{}, errors.New("unknown shop sale action")
	}
	if action == "publish" || action == "update" {
		published := sale.State == "published"
		if published && (sale.EndsAt == nil || !sale.EndsAt.After(now)) {
			return Sale{}, saleInvalid("ends_at", "Set an end time in the future.")
		}
		if err := checkSaleTargets(ctx, tx, orgID, sale.SaleInput, published, published && !change.Confirm); err != nil {
			return Sale{}, err
		}
	}
	switch action {
	case "update", "publish", "stop":
		if _, err := tx.Exec(ctx, updateSaleSQL, orgID, sale.ID, sale); err != nil {
			return Sale{}, err
		}
	}
	switch action {
	case "create", "duplicate", "update":
		if err := replaceSaleItems(ctx, tx, sale); err != nil {
			return Sale{}, err
		}
	}
	result, _, err := readSale(ctx, tx, orgID, sale.ID)
	return result, err
}

func ShopTimezone(settings gen.ShopSettingsRow) string {
	if settings.Timezone != nil {
		return *settings.Timezone
	}
	if settings.CountryISO2 != nil {
		if zone := geotz.ForCountry(*settings.CountryISO2); zone != "" {
			return zone
		}
	}
	return "UTC"
}
