package shop

import (
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// TestLinkedShopHoldQueryContract covers the query-level part of spec 71 §6.3:
// ticket-cart holds survive both pending payment and manual review without an
// expires_at gate. The integration tests cover the resulting rows and sweeps.
func TestLinkedShopHoldQueryContract(t *testing.T) {
	sql := strings.ToLower(gen.ShopHeldSQL)
	for _, fragment := range []string{"ticket_cart", "pending_payment", "manual_review"} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("ShopHeldSQL is missing %q", fragment)
		}
	}
}

func TestShopOffersLinkedShopChannel(t *testing.T) {
	for _, tt := range []struct {
		provider string
		mode     string
		wantOK   bool
	}{
		{"allpay", "direct_merchant", true},
		{"allpay", "merchant_of_record", false},
		{"stripe", "direct_merchant", false},
		{"payplus", "direct_merchant", false},
	} {
		t.Run(tt.provider+"/"+tt.mode, func(t *testing.T) {
			err := CheckLinkedShopChannel(gen.SalesChannelRow{Provider: tt.provider, PaymentMode: tt.mode})
			if tt.wantOK {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if e, ok := AsError(err); !ok || e.Status != http.StatusUnprocessableEntity || e.Code != "checkout.shop_items_not_allowed" {
				t.Fatalf("unexpected refusal: %v", err)
			}
		})
	}
}

func TestLinkedShopSelectionRules(t *testing.T) {
	product, unofferedProduct := uuid.New(), uuid.New()
	first, second, unoffered := uuid.New(), uuid.New(), uuid.New()
	now := time.Now()
	makeVariant := func(id, productID uuid.UUID, status string) gen.ShopCheckoutVariantRow {
		return gen.ShopCheckoutVariantRow{
			ShopVariantRow: gen.ShopVariantRow{ID: id, ProductID: productID, PriceMinor: 125},
			ProductKind:    KindPhysical, ProductStatus: status,
		}
	}
	for _, tt := range []struct {
		name       string
		status     string
		maxProduct int32
		maxLine    int
		cutoff     int32
		items      []LinkedItem
		wantCode   string
	}{
		{"combined duplicates", ProductActive, 6, 4, 30, []LinkedItem{{VariantID: first, Qty: 2}, {VariantID: first, Qty: 2}}, ""},
		{"quantity across variants", ProductActive, 3, 4, 30, []LinkedItem{{VariantID: first, Qty: 2}, {VariantID: second, Qty: 2}}, "shop.invalid_items"},
		{"line quantity", ProductActive, 6, 3, 30, []LinkedItem{{VariantID: first, Qty: 4}}, "shop.invalid_items"},
		{"inactive", "draft", 6, 4, 30, []LinkedItem{{VariantID: first, Qty: 4}}, "shop.invalid_item"},
		{"cutoff", ProductActive, 6, 4, 60, []LinkedItem{{VariantID: first, Qty: 4}}, "checkout.shop_items_closed"},
		{"unoffered", ProductActive, 6, 4, 30, []LinkedItem{{VariantID: unoffered, Qty: 4}}, "shop.invalid_item"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sel := &linkedSelection{items: tt.items}
			offers := []gen.EventShopOfferRow{{ProductID: product, MaxPerOrder: tt.maxProduct, CutoffMinutes: tt.cutoff}}
			variants := map[uuid.UUID]gen.ShopCheckoutVariantRow{
				first:     makeVariant(first, product, tt.status),
				second:    makeVariant(second, product, tt.status),
				unoffered: makeVariant(unoffered, unofferedProduct, ProductActive),
			}
			err := priceLinkedSelection(sel, now.Add(time.Hour), now, offers, variants, SalePricing{ServerNow: now}, tt.maxLine, make(map[uuid.UUID]int))
			if tt.wantCode != "" {
				if e, ok := AsError(err); !ok || e.Status != http.StatusUnprocessableEntity || e.Code != tt.wantCode {
					t.Fatalf("unexpected refusal: %v", err)
				}
				return
			}
			if err != nil || len(sel.lines) != 1 || sel.lines[0].Qty != 4 || sel.total != 500 {
				t.Fatalf("selection total %d, lines %v, error %v", sel.total, sel.lines, err)
			}
		})
	}
}

// A linked line records its sale the way a shop order does: the sale price
// is charged, the regular price and the sale stay on the line.
func TestLinkedShopSelectionSalePrice(t *testing.T) {
	now := time.Now()
	product, variant := uuid.New(), uuid.New()
	percent, fixed := int16(15), int64(500)
	sale := func(kind, state string, end time.Duration) Sale {
		start, until := now.Add(-2*time.Hour), now.Add(end)
		s := Sale{ID: uuid.New(), State: state, SaleInput: SaleInput{DiscountKind: kind, StartsAt: &start, EndsAt: &until}}
		if kind == "percent" {
			s.Scope, s.Percent = "all", &percent
		} else {
			s.Scope = "selected"
			s.Items = []SaleItem{{ProductID: product, VariantID: &variant, PriceMinor: &fixed}}
		}
		return s
	}
	for _, tt := range []struct {
		name     string
		regular  int64
		sale     Sale
		wantUnit int64 // 0: refused as too large
		onSale   bool
	}{
		{"percent", 700, sale("percent", "published", time.Hour), 595, true},
		{"fixed price", 700, sale("fixed_price", "published", time.Hour), 500, true},
		{"fixed price above regular", 400, sale("fixed_price", "published", time.Hour), 400, false},
		{"ended", 700, sale("percent", "published", -time.Hour), 700, false},
		{"stopped", 700, sale("percent", "stopped", time.Hour), 700, false},
		{"sale price too large", math.MaxInt64, sale("percent", "published", time.Hour), 0, false},
		{"only the regular price too large", math.MaxInt64, sale("fixed_price", "published", time.Hour), 500, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sel := &linkedSelection{items: []LinkedItem{{VariantID: variant, Qty: 1}, {VariantID: variant, Qty: 1}}}
			offers := []gen.EventShopOfferRow{{ProductID: product, MaxPerOrder: 6}}
			variants := map[uuid.UUID]gen.ShopCheckoutVariantRow{variant: {
				ShopVariantRow: gen.ShopVariantRow{ID: variant, ProductID: product, PriceMinor: tt.regular},
				ProductKind:    KindPhysical, ProductStatus: ProductActive,
			}}
			err := priceLinkedSelection(sel, now.Add(time.Hour), now, offers, variants,
				SalePricing{ServerNow: now, Sales: []Sale{tt.sale}}, 4, make(map[uuid.UUID]int))
			if tt.wantUnit == 0 {
				if e, ok := AsError(err); !ok || e.Code != "shop.invalid_items" {
					t.Fatalf("got %v, want shop.invalid_items", err)
				}
				return
			}
			if err != nil || len(sel.lines) != 1 || sel.total != 2*tt.wantUnit {
				t.Fatalf("total %d, lines %+v, error %v; want unit price %d", sel.total, sel.lines, err, tt.wantUnit)
			}
			line := sel.lines[0]
			if line.UnitPriceMinor != tt.wantUnit || line.TotalMinor != 2*tt.wantUnit {
				t.Fatalf("line = %+v, want unit price %d", line, tt.wantUnit)
			}
			if !tt.onSale {
				if line.SaleID != nil || line.ListPriceMinor != nil {
					t.Fatalf("a regular-price line names a sale: %+v", line)
				}
				return
			}
			if line.SaleID == nil || *line.SaleID != tt.sale.ID || line.ListPriceMinor == nil || *line.ListPriceMinor != tt.regular {
				t.Fatalf("sale snapshot = %+v, want sale %s and list price %d", line, tt.sale.ID, tt.regular)
			}
		})
	}
}
