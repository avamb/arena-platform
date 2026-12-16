package hshop

// subscriptions_public_view.go — the JSON of the buyer's subscription routes
// (spec 73 §8, contract of stage S6a): the published plan and the
// subscriber's page. Read-only; the numbers come from the core
// (shopsub.LoadBuyerView), the goods' names and pictures from the catalog.

import (
	"context"
	"strconv"
	"strings"

	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
)

// catalogGoods are the organization's products by variant, for names,
// pictures and availability.
type catalogGoods struct {
	product map[uuid.UUID]shop.ProductView
	variant map[uuid.UUID]gen.ShopVariantRow
}

func (h *Handler) loadGoods(ctx context.Context, orgID uuid.UUID) (catalogGoods, error) {
	ps, err := h.o.Service.ListProducts(ctx, orgID, "")
	if err != nil {
		return catalogGoods{}, err
	}
	g := catalogGoods{product: map[uuid.UUID]shop.ProductView{}, variant: map[uuid.UUID]gen.ShopVariantRow{}}
	for _, p := range ps {
		for _, v := range p.Variants {
			g.product[v.ID] = p
			g.variant[v.ID] = v
		}
	}
	return g, nil
}

// publicVariant is a good of the plan; ok is false when the variant is gone
// from the catalog or its product is not on sale.
func (h *Handler) publicVariant(ctx context.Context, g catalogGoods, id uuid.UUID) (openapi.PublicShopSubscriptionVariant, bool) {
	p, okP := g.product[id]
	v, okV := g.variant[id]
	if !okP || !okV || p.Status != shop.ProductActive {
		return openapi.PublicShopSubscriptionVariant{}, false
	}
	out := openapi.PublicShopSubscriptionVariant{
		VariantId: openapi_types.UUID(id), ProductSlug: p.Slug, ProductTitle: p.Title,
		VariantTitle: variantTitle(v), PriceMinor: v.PriceMinor,
	}
	if imgs := h.images(ctx, p.Images); len(imgs) > 0 {
		out.ImageUrl = imgs[0].URL
	}
	shelf := available(v)
	out.Available = shelf == nil || *shelf > 0
	return out, true
}

// variantTitle is empty for a product with one unnamed variant.
func variantTitle(v gen.ShopVariantRow) string {
	if strings.EqualFold(strings.TrimSpace(v.Title), "Default Title") {
		return ""
	}
	return v.Title
}

// publicPlan is the plan as the buyer sees it.
func (h *Handler) publicPlan(ctx context.Context, plan gen.ShopSubscriptionPlanRow, g catalogGoods) (openapi.PublicShopSubscriptionPlan, error) {
	out := openapi.PublicShopSubscriptionPlan{
		Id: openapi_types.UUID(plan.ID), Slug: plan.Slug, Title: plan.Title, Description: plan.Description,
		Currency: plan.Currency, Timezone: plan.Timezone, ChargeHourLocal: int(plan.ChargeHourLocal),
		ShippingFeeMinor: plan.ShippingFeeMinor, MaxCycleMinor: plan.MaxCycleMinor,
		ShipCountries: append([]string{}, plan.ShipCountries...), MaxSkipsPerYear: int(plan.MaxSkipsPerYear),
		SkipNoticeDays: int(plan.SkipNoticeDays), TermsVersion: int(plan.TermsVersion), TermsText: plan.TermsText,
		CaptchaSiteKey: h.captchaSiteKey(), BoxSizes: []int{}, Variants: []openapi.PublicShopSubscriptionVariant{},
	}
	for _, s := range plan.BoxSizes {
		out.BoxSizes = append(out.BoxSizes, int(s))
	}
	if plan.MinAge != nil {
		a := int(*plan.MinAge)
		out.MinAge = &a
	}
	items, err := h.subs.PlanItems(ctx, plan.ID)
	if err != nil {
		return out, err
	}
	for _, it := range items {
		if v, ok := h.publicVariant(ctx, g, it.VariantID); ok {
			out.Variants = append(out.Variants, v)
		}
	}
	if plan.GiftVariantID != nil {
		if v, ok := h.publicVariant(ctx, g, *plan.GiftVariantID); ok {
			out.Gift = &v
		}
	}
	return out, nil
}

func boxItems(g catalogGoods, items []gen.ShopSubscriptionItemRow) []openapi.ShopSubscriptionBoxItem {
	out := make([]openapi.ShopSubscriptionBoxItem, 0, len(items))
	for _, it := range items {
		b := openapi.ShopSubscriptionBoxItem{VariantId: openapi_types.UUID(it.VariantID), Qty: int(it.Qty), UnitPriceMinor: it.UnitPriceMinor}
		if p, ok := g.product[it.VariantID]; ok {
			b.Title = p.Title
		}
		if v, ok := g.variant[it.VariantID]; ok {
			b.VariantTitle = variantTitle(v)
		}
		out = append(out, b)
	}
	return out
}

func boxJSON(g catalogGoods, b *shopsub.BuyerBox) *openapi.ShopSubscriptionItemSet {
	if b == nil {
		return nil
	}
	return &openapi.ShopSubscriptionItemSet{
		FromCycleNo: int(b.Set.FromCycleNo), BoxSize: int(b.Set.BoxSize), ShippingFeeMinor: b.Set.ShippingFeeMinor,
		TotalMinor: b.Total, Items: boxItems(g, b.Items),
	}
}

func subAddressJSON(a *gen.ShopSubscriptionAddressRow) *openapi.ShopSubscriptionAddress {
	if a == nil {
		return nil
	}
	out := &openapi.ShopSubscriptionAddress{FromCycleNo: int(a.FromCycleNo), Line1: a.ShipLine1, City: a.ShipCity,
		Postal: a.ShipPostal, Country: a.ShipCountry}
	name, line2 := a.ShipName, a.ShipLine2
	out.Name, out.Line2 = &name, &line2
	return out
}

func cardJSON(c *gen.ShopSubscriptionCardRow) *openapi.ShopSubscriptionCard {
	if c == nil {
		return nil
	}
	return &openapi.ShopSubscriptionCard{Brand: c.CardBrand, Mask: c.CardMask, Exp: c.CardExp, State: c.State, ForeignCard: c.ForeignCard}
}

func cycleJSON(g catalogGoods, c shopsub.BuyerCycle) openapi.ShopSubscriptionCycle {
	out := openapi.ShopSubscriptionCycle{
		Id: openapi_types.UUID(c.Cycle.ID), CycleNo: int(c.Cycle.CycleNo), PeriodMonth: c.Cycle.PeriodMonth.Format("2006-01-02"), // allow:timeformat
		ChargeAt: c.Cycle.ChargeAt, State: c.Cycle.State, BlockReason: c.Cycle.BlockReason, AmountMinor: c.Cycle.AmountMinor,
		ReceiptStatus: c.ReceiptStatus, ReceiptUrl: c.ReceiptURL, FulfillmentStep: c.FulfillmentStep,
		CanSkip: c.CanSkip, CanUnskip: c.CanUnskip, Address: subAddressJSON(c.Address),
	}
	if c.Set != nil {
		items := boxItems(g, c.Items)
		out.Items = &items
	}
	return out
}

// myView is the subscriber's page of the subscription the access names.
func (h *Handler) myView(ctx context.Context, a subAccess) (openapi.MyShopSubscription, error) {
	sub := a.sub
	v, err := h.subs.LoadBuyerView(ctx, sub)
	if err != nil {
		return openapi.MyShopSubscription{}, err
	}
	g, err := h.loadGoods(ctx, sub.OrgID)
	if err != nil {
		return openapi.MyShopSubscription{}, err
	}
	plan, err := h.publicPlan(ctx, v.Plan, g)
	if err != nil {
		return openapi.MyShopSubscription{}, err
	}
	out := openapi.MyShopSubscription{
		Id: openapi_types.UUID(sub.ID), Number: int(sub.Number), Status: sub.Status, PauseReason: sub.PauseReason,
		PaymentMode: sub.PaymentMode, Currency: sub.Currency, Locale: sub.Locale, BuyerName: sub.BuyerName,
		BuyerEmail: sub.BuyerEmail, Version: int(sub.Version), NextChargeAt: sub.NextChargeAt,
		CancelNoticeAt: sub.CancelNoticeAt, FullAccess: a.full, Plan: plan, SkipsLeft: v.SkipsLeft,
		CurrentBox: boxJSON(g, v.CurrentBox), NextBox: boxJSON(g, v.NextBox),
		Address: subAddressJSON(v.Address), NextAddress: subAddressJSON(v.NextAddress),
		Card: cardJSON(v.Card), PendingCard: cardJSON(v.PendingCard),
		History: []openapi.ShopSubscriptionCycle{}, OtherSubscriptions: []openapi.MyShopSubscriptionRef{},
	}
	if v.NextCycle != nil {
		c := cycleJSON(g, *v.NextCycle)
		out.NextCycle = &c
	}
	for _, c := range v.History {
		out.History = append(out.History, cycleJSON(g, c))
	}
	org, contact, phone, err := h.subs.Organizer(ctx, sub.OrgID)
	if err != nil {
		return openapi.MyShopSubscription{}, err
	}
	if st, err := h.o.Service.GetSettings(ctx, sub.OrgID); err == nil {
		if st.ContactEmail != nil && strings.TrimSpace(*st.ContactEmail) != "" {
			contact = strings.TrimSpace(*st.ContactEmail)
		}
		if st.ShopName != nil && strings.TrimSpace(*st.ShopName) != "" {
			org = strings.TrimSpace(*st.ShopName)
		}
	}
	out.OrganizerName, out.OrganizerEmail, out.OrganizerPhone = org, contact, phone
	for _, o := range a.others {
		ref := openapi.MyShopSubscriptionRef{Id: openapi_types.UUID(o.ID), Number: int(o.Number), Status: o.Status}
		if p, err := h.subs.Plan(ctx, o); err == nil {
			ref.PlanTitle = p.Title
		}
		out.OtherSubscriptions = append(out.OtherSubscriptions, ref)
	}
	return out, nil
}

// itoa is strconv.Itoa for the request fingerprint.
func itoa(n int64) string { return strconv.FormatInt(n, 10) }
