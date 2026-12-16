package shopsub

// plan_org.go — the organizer writes a plan (spec 73 §3.1, §9, stage S8a):
// create and change it with its list of goods, and publish it only when
// CheckPublishable finds nothing. A plan's currency cannot change while it
// has subscribers that are not ended (§3.6); a change of the terms text
// grows terms_version, so a subscriber's later agreement names the new one.

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Plan refusals of the organizer's routes.
var (
	ErrPlanSlugTaken = newErr(http.StatusConflict, "shop_subscription.slug_taken",
		"another plan of this shop already uses this address")
	ErrInvalidPlan = newErr(http.StatusUnprocessableEntity, "shop_subscription.invalid_plan",
		"a field of the plan is not valid")
)

// PlanInput is a plan as the organizer saves it (the whole row after the
// change was merged) with its list of goods (nil keeps the list on a change).
type PlanInput struct {
	Plan       gen.ShopSubscriptionPlanRow
	VariantIDs []uuid.UUID
}

// invalidPlan names the refused field.
func invalidPlan(field string) error {
	e := *ErrInvalidPlan
	e.Details = map[string]any{"field": field}
	return &e
}

// checkPlanFields refuses values the table would refuse with a raw error.
func checkPlanFields(p gen.ShopSubscriptionPlanRow) error {
	switch {
	case strings.TrimSpace(p.Slug) == "" || len(p.Slug) > 100 || strings.ContainsAny(p.Slug, " /?#"):
		return invalidPlan("slug")
	case strings.TrimSpace(p.Title) == "" || len([]rune(p.Title)) > 200:
		return invalidPlan("title")
	case p.Currency != "ILS" && p.Currency != "USD" && p.Currency != "EUR":
		return invalidPlan("currency")
	case p.State != PlanDraft && p.State != PlanActive && p.State != PlanArchived:
		return invalidPlan("state")
	case p.ChargeHourLocal < 8 || p.ChargeHourLocal > 19:
		return invalidPlan("charge_hour_local")
	case p.ShippingFeeMinor < 0:
		return invalidPlan("shipping_fee_minor")
	case p.MaxCycleMinor <= 0:
		return invalidPlan("max_cycle_minor")
	case p.MinAge != nil && (*p.MinAge < 1 || *p.MinAge > 99):
		return invalidPlan("min_age")
	case p.MaxSkipsPerYear < 0 || p.MaxSkipsPerYear > 12:
		return invalidPlan("max_skips_per_year")
	case p.SkipNoticeDays < 0 || p.SkipNoticeDays > 14:
		return invalidPlan("skip_notice_days")
	case p.LinkDays < 1 || p.LinkDays > 7:
		return invalidPlan("link_days")
	case p.TokenKeepDays < 0 || p.TokenKeepDays > 180:
		return invalidPlan("token_keep_days")
	case p.ReceiptMode != "allpay" && p.ReceiptMode != "organizer":
		return invalidPlan("receipt_mode")
	}
	if _, err := LoadLocation(p.Timezone); err != nil {
		return invalidPlan("timezone")
	}
	if _, _, ok := boxSizeRange(p.BoxSizes); !ok {
		return invalidPlan("box_sizes")
	}
	for _, d := range p.RetryDays {
		if d < 1 || d > 30 {
			return invalidPlan("retry_days")
		}
	}
	for _, c := range p.ShipCountries {
		if n, ok := NormalizeCountry(c); !ok || n != c || IsEU(c) {
			return invalidPlan("ship_countries")
		}
	}
	return nil
}

// CreatePlan writes a new plan and its list on one transaction. A plan
// created as active is checked like a publication.
func (s *Service) CreatePlan(ctx context.Context, in PlanInput) (gen.ShopSubscriptionPlanRow, error) {
	if err := s.wired(); err != nil {
		return gen.ShopSubscriptionPlanRow{}, err
	}
	p := in.Plan
	if err := checkPlanFields(p); err != nil {
		return gen.ShopSubscriptionPlanRow{}, err
	}
	var out gen.ShopSubscriptionPlanRow
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		skips, notice, keep := p.MaxSkipsPerYear, p.SkipNoticeDays, p.TokenKeepDays
		row, err := q.InsertShopSubscriptionPlan(ctx, gen.InsertShopSubscriptionPlanParams{
			OrgID: p.OrgID, Slug: p.Slug, Title: p.Title, Description: p.Description, State: PlanDraft,
			Currency: p.Currency, Timezone: p.Timezone, BoxSizes: p.BoxSizes, ChargeHourLocal: p.ChargeHourLocal,
			ShippingFeeMinor: p.ShippingFeeMinor, MaxCycleMinor: p.MaxCycleMinor, ShipCountries: p.ShipCountries,
			MinAge: p.MinAge, GiftVariantID: p.GiftVariantID, MaxSkipsPerYear: &skips, SkipNoticeDays: &notice,
			RetryDays: p.RetryDays, LinkDays: p.LinkDays, TokenKeepDays: &keep, ReceiptMode: p.ReceiptMode,
			TermsText: p.TermsText,
		})
		if err != nil {
			return planWriteErr(err)
		}
		if err := s.writePlanItemsTx(ctx, q, row, in.VariantIDs); err != nil {
			return err
		}
		if p.State != PlanDraft {
			upd := planUpdateParams(row, row.Version)
			upd.State = p.State
			if p.State == PlanActive {
				if err := s.checkPublishTx(ctx, q, row); err != nil {
					return err
				}
			}
			if row, err = q.UpdateShopSubscriptionPlan(ctx, upd); err != nil {
				return planWriteErr(err)
			}
		}
		out = row
		return nil
	})
	return out, err
}

// UpdatePlan writes a changed plan back (expectedVersion is the If-Match
// value). The list is replaced when VariantIDs is not nil. Publishing runs
// CheckPublishable; an active plan that is changed is checked again.
func (s *Service) UpdatePlan(ctx context.Context, in PlanInput, expectedVersion int32) (gen.ShopSubscriptionPlanRow, error) {
	if err := s.wired(); err != nil {
		return gen.ShopSubscriptionPlanRow{}, err
	}
	p := in.Plan
	if err := checkPlanFields(p); err != nil {
		return gen.ShopSubscriptionPlanRow{}, err
	}
	var out gen.ShopSubscriptionPlanRow
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		cur, err := q.GetShopSubscriptionPlan(ctx, p.ID, p.OrgID)
		if isNoRows(err) {
			return ErrPlanNotFound
		}
		if err != nil {
			return err
		}
		if cur.Version != expectedVersion {
			return ErrVersionConflict
		}
		if p.Currency != cur.Currency {
			n, err := q.CountShopSubscriptionsOfPlan(ctx, cur.ID, cur.OrgID)
			if err != nil {
				return err
			}
			if n > 0 {
				e := *ErrInvalidPlan
				e.Details = map[string]any{"field": "currency", "reason": "plan_has_subscribers"}
				return &e
			}
		}
		upd := planUpdateParams(p, expectedVersion)
		upd.TermsVersion = cur.TermsVersion
		if p.TermsText != cur.TermsText {
			upd.TermsVersion = cur.TermsVersion + 1
		}
		row, err := q.UpdateShopSubscriptionPlan(ctx, upd)
		if isNoRows(err) {
			return ErrVersionConflict
		}
		if err != nil {
			return planWriteErr(err)
		}
		if in.VariantIDs != nil {
			if err := q.DeleteShopSubscriptionPlanItems(ctx, row.ID); err != nil {
				return err
			}
			if err := s.writePlanItemsTx(ctx, q, row, in.VariantIDs); err != nil {
				return err
			}
		} else if row.GiftVariantID != nil {
			// The list stays; the gift is still checked to be one of this
			// organization's variants.
			if err := checkOrgVariantsTx(ctx, q, row.OrgID, []uuid.UUID{*row.GiftVariantID}, "gift_variant_id"); err != nil {
				return err
			}
		}
		if row.State == PlanActive {
			if err := s.checkPublishTx(ctx, q, row); err != nil {
				return err
			}
		}
		out = row
		return nil
	})
	return out, err
}

func planUpdateParams(p gen.ShopSubscriptionPlanRow, expected int32) gen.UpdateShopSubscriptionPlanParams {
	return gen.UpdateShopSubscriptionPlanParams{
		ID: p.ID, OrgID: p.OrgID, ExpectedVersion: expected, Slug: p.Slug, Title: p.Title,
		Description: p.Description, State: p.State, Currency: p.Currency, Timezone: p.Timezone, BoxSizes: p.BoxSizes,
		ChargeHourLocal: p.ChargeHourLocal, ShippingFeeMinor: p.ShippingFeeMinor, MaxCycleMinor: p.MaxCycleMinor,
		ShipCountries: p.ShipCountries, MinAge: p.MinAge, GiftVariantID: p.GiftVariantID,
		MaxSkipsPerYear: p.MaxSkipsPerYear, SkipNoticeDays: p.SkipNoticeDays, RetryDays: p.RetryDays,
		LinkDays: p.LinkDays, TokenKeepDays: p.TokenKeepDays, ReceiptMode: p.ReceiptMode,
		TermsVersion: p.TermsVersion, TermsText: p.TermsText,
	}
}

// writePlanItemsTx writes the plan's list: variants of this organization's
// shop only, each once; the gift must be one of the organization's variants
// too.
func (s *Service) writePlanItemsTx(ctx context.Context, q *gen.Queries, plan gen.ShopSubscriptionPlanRow, ids []uuid.UUID) error {
	if err := checkOrgVariantsTx(ctx, q, plan.OrgID, ids, "variant_ids"); err != nil {
		return err
	}
	if plan.GiftVariantID != nil {
		if err := checkOrgVariantsTx(ctx, q, plan.OrgID, []uuid.UUID{*plan.GiftVariantID}, "gift_variant_id"); err != nil {
			return err
		}
	}
	seen := map[uuid.UUID]bool{}
	for i, id := range ids {
		if seen[id] {
			return invalidPlan("variant_ids")
		}
		seen[id] = true
		if err := q.InsertShopSubscriptionPlanItem(ctx, plan.ID, id, int32(i)); err != nil { //nolint:gosec // a list of at most a few hundred
			return err
		}
	}
	return nil
}

// checkOrgVariantsTx refuses (invalid_plan naming field) any id that is not a
// variant of this organization's shop.
func checkOrgVariantsTx(ctx context.Context, q *gen.Queries, orgID uuid.UUID, ids []uuid.UUID, field string) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.ReadShopVariantsForCheckout(ctx, orgID, ids)
	if err != nil {
		return err
	}
	known := make(map[uuid.UUID]bool, len(rows))
	for _, r := range rows {
		known[r.ID] = true
	}
	for _, id := range ids {
		if !known[id] {
			return invalidPlan(field)
		}
	}
	return nil
}

// checkPublishTx runs CheckPublishable with the shop's currency, the plan's
// list and the payment channel the shop takes payments on.
func (s *Service) checkPublishTx(ctx context.Context, q *gen.Queries, plan gen.ShopSubscriptionPlanRow) error {
	in := PublishInput{Plan: plan}
	if st, err := q.GetShopSettings(ctx, plan.OrgID); err == nil {
		in.ShopCurrency = st.Currency
	} else if !isNoRows(err) {
		return err
	}
	planVariants, current, err := planPrices(ctx, q, plan)
	if err != nil {
		return err
	}
	for id := range planVariants {
		price, ok := current[id]
		in.Variants = append(in.Variants, PlanVariant{PriceMinor: price, Active: ok})
	}
	if s.o.Links != nil {
		if ch, err := s.o.Links.PrepareLink(ctx, plan.OrgID); err == nil {
			if row, err := q.GetSalesChannelByID(ctx, ch.ChannelID, plan.OrgID); err == nil {
				in.TokenCharge = TokenProviderSupported(row.Provider)
				in.MerchantOfRecord = row.PaymentMode == "merchant_of_record"
			} else if !isNoRows(err) {
				return err
			}
		}
	}
	return CheckPublishable(in)
}

// planWriteErr turns the plan table's slug conflict into its refusal.
func planWriteErr(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			return ErrPlanSlugTaken
		case "23514", "23503":
			return invalidPlan(pgErr.ConstraintName)
		}
	}
	return err
}
