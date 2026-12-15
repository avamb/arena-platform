package shopsub

import (
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Plan states (shop_subscription_plans.state).
const (
	PlanDraft    = "draft"
	PlanActive   = "active"
	PlanArchived = "archived"
)

// Payment modes (shop_subscriptions.payment_mode).
const (
	PaymentToken = "token"
	PaymentLink  = "link"
)

// MinCycleMinorILS is the smallest box a plan in shekels may offer (5 ₪; the
// provider's lower bound for a card payment), spec 73 §3.1.
const MinCycleMinorILS = 500

// Locales are the languages of the shop letters; any other buyer language
// falls back to English (spec 73 §7).
var Locales = []string{"cs", "de", "en", "es", "fr", "he", "ru"}

// NormalizeLocale folds a page language to one of Locales ("en" otherwise).
func NormalizeLocale(raw string) string {
	l := strings.ToLower(strings.TrimSpace(raw))
	if len(l) > 2 {
		l = l[:2]
	}
	for _, x := range Locales {
		if x == l {
			return l
		}
	}
	return "en"
}

// PlanVariant is a variant of the plan's list with its current regular price.
type PlanVariant struct {
	PriceMinor int64
	Active     bool
}

// PublishInput is what publishing a plan is checked against (spec 73 §3.1).
type PublishInput struct {
	Plan gen.ShopSubscriptionPlanRow
	// Variants are the plan's list with their regular prices.
	Variants []PlanVariant
	// ShopCurrency is shop_settings.currency.
	ShopCurrency string
	// TokenCharge tells whether the shop's payment module is AllPay and can
	// charge a saved card.
	TokenCharge bool
	// MerchantOfRecord tells whether the shop's sales channel is in
	// merchant_of_record mode (subscriptions are refused there).
	MerchantOfRecord bool
}

// Publish problems (Details["problems"] of shop_subscription.plan_not_publishable).
const (
	ProblemNoTokenCharge    = "provider_no_token_charge"
	ProblemMerchantOfRecord = "merchant_of_record"
	ProblemCurrency         = "currency_mismatch"
	ProblemNoItems          = "no_items"
	ProblemBoxTooCheap      = "box_below_minimum"
	ProblemBoxOverLimit     = "box_over_limit"
	ProblemNoTerms          = "terms_missing"
	ProblemCountry          = "invalid_country"
	ProblemEUCountry        = "eu_country"
	ProblemBoxSizes         = "invalid_box_sizes"
	ProblemTimezone         = "invalid_timezone"
)

// CheckPublishable lists why a plan cannot be published; nil when it can.
// The answer is a 422 shop_subscription.plan_not_publishable with every
// problem found, so the organizer fixes them in one go.
func CheckPublishable(in PublishInput) error {
	var problems []string
	add := func(p string) {
		for _, x := range problems {
			if x == p {
				return
			}
		}
		problems = append(problems, p)
	}
	p := in.Plan
	if !in.TokenCharge {
		add(ProblemNoTokenCharge)
	}
	if in.MerchantOfRecord {
		add(ProblemMerchantOfRecord)
	}
	if p.Currency != in.ShopCurrency {
		add(ProblemCurrency)
	}
	if strings.TrimSpace(p.TermsText) == "" {
		add(ProblemNoTerms)
	}
	if _, err := LoadLocation(p.Timezone); err != nil {
		add(ProblemTimezone)
	}
	for _, c := range p.ShipCountries {
		n, ok := NormalizeCountry(c)
		if !ok || n != c {
			add(ProblemCountry)
		} else if IsEU(c) {
			add(ProblemEUCountry)
		}
	}
	if len(p.ShipCountries) == 0 {
		add(ProblemCountry)
	}
	minBox, maxBox, ok := boxSizeRange(p.BoxSizes)
	if !ok {
		add(ProblemBoxSizes)
	}
	var cheapest, dearest int64 = -1, -1
	for _, v := range in.Variants {
		if !v.Active {
			continue
		}
		if cheapest < 0 || v.PriceMinor < cheapest {
			cheapest = v.PriceMinor
		}
		if v.PriceMinor > dearest {
			dearest = v.PriceMinor
		}
	}
	if cheapest < 0 {
		add(ProblemNoItems)
	} else if ok {
		low := cheapest*int64(minBox) + p.ShippingFeeMinor
		high := dearest*int64(maxBox) + p.ShippingFeeMinor
		if p.Currency == "ILS" && low < MinCycleMinorILS {
			add(ProblemBoxTooCheap)
		}
		if high > p.MaxCycleMinor {
			add(ProblemBoxOverLimit)
		}
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	e := newErr(http.StatusUnprocessableEntity, "shop_subscription.plan_not_publishable", "the plan cannot be published yet")
	e.Details = map[string]any{"problems": problems}
	return e
}

// boxSizeRange is the smallest and largest box size of a plan; ok is false
// for an empty list or a size outside 1-48.
func boxSizeRange(sizes []int16) (lo, hi int16, ok bool) {
	if len(sizes) == 0 {
		return 0, 0, false
	}
	lo, hi = sizes[0], sizes[0]
	for _, s := range sizes {
		if s < 1 || s > 48 {
			return 0, 0, false
		}
		if s < lo {
			lo = s
		}
		if s > hi {
			hi = s
		}
	}
	return lo, hi, true
}

// PlanAllowsBoxSize tells whether a box size is one of the plan's.
func PlanAllowsBoxSize(p gen.ShopSubscriptionPlanRow, size int) bool {
	for _, s := range p.BoxSizes {
		if int(s) == size {
			return true
		}
	}
	return false
}

// PlanShipsTo tells whether the plan ships to a (normalized) country: listed
// by the plan and never in the EU.
func PlanShipsTo(p gen.ShopSubscriptionPlanRow, country string) bool {
	if IsEU(country) {
		return false
	}
	for _, c := range p.ShipCountries {
		if c == country {
			return true
		}
	}
	return false
}

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

func isUniqueViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}
