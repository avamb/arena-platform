package metaconnect

// reconcile.go - stage 2 of the ads view: what the platform itself sold in the
// same days, set next to what Meta says it sold. Read only, nothing is stored.
// An order is tied to a Meta campaign through its UTM labels (utm_campaign is
// the campaign id, or its name); the numbers are kept per currency and never
// converted, and every disagreement is flagged, never hidden. No buyer data is
// read: the query selects ids' sums only.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Flag codes of one campaign.
const (
	FlagPurchasesMismatch = "purchases_mismatch"
	FlagSpendNoSales      = "spend_no_sales"
	FlagMetaNoOurs        = "meta_no_ours"
	FlagOursNoMeta        = "ours_no_meta"
	FlagCurrencyDiffers   = "currency_differs"
)

// Match kinds of one order group.
const (
	MatchByID   = "id"
	MatchByName = "name"
)

const maxOrderGroups = 5000

// metaSources are the utm_source values that mean "came from Meta".
var metaSources = map[string]bool{
	"facebook": true, "fb": true, "instagram": true, "ig": true, "meta": true,
	"facebook_ads": true, "instagram_ads": true, "an": true, "msg": true,
}

// IsMetaSource reports whether a utm_source value names Meta (case-insensitive).
func IsMetaSource(s string) bool { return metaSources[strings.ToLower(strings.TrimSpace(s))] }

// OrderGroup is the paid ticket and shop orders of one (utm_source,
// utm_campaign, currency). RevenueMinor is the order totals minus their
// refunds, plus the goods bought with those ticket orders; Orders may be 0
// when only such goods fall into the period.
type OrderGroup struct {
	Source       string
	Campaign     string
	Currency     string
	Orders       int64
	RevenueMinor int64
}

// OursCurrency is the platform's own sales of one campaign in one currency.
type OursCurrency struct {
	Currency     string `json:"currency"`
	Orders       int64  `json:"orders"`
	RevenueMinor int64  `json:"revenue_minor"`
	MatchByID    int64  `json:"match_by_id"`
	MatchByName  int64  `json:"match_by_name"`
}

// CurrencyTotal is a count and a sum in one currency.
type CurrencyTotal struct {
	Currency     string `json:"currency"`
	Orders       int64  `json:"orders"`
	RevenueMinor int64  `json:"revenue_minor"`
}

// UnmatchedMeta is the orders that came from Meta but name no campaign of the
// report.
type UnmatchedMeta struct {
	Orders     int64           `json:"orders"`
	ByCurrency []CurrencyTotal `json:"by_currency"`
}

// Reconciliation is the top-level block of the platform's own numbers.
type Reconciliation struct {
	OrdersTotal    int64         `json:"orders_total"`
	OrdersTagged   int64         `json:"orders_tagged"`
	OrdersUntagged int64         `json:"orders_untagged"`
	UnmatchedMeta  UnmatchedMeta `json:"unmatched_meta"`
}

// QueryOrderGroups reads the organization's paid orders of the report period
// (paid_at in [since 00:00, until+1 day 00:00) in the ad account's timezone;
// an empty or unknown zone means UTC), grouped by UTM labels and
// currency. The labels come from the order's attribution, and from the sales
// link when a ticket order carries none. Always scoped to orgID.
func QueryOrderGroups(ctx context.Context, q Querier, orgID uuid.UUID, since, until, timezone string) ([]OrderGroup, error) {
	from, to, err := PeriodBounds(since, until, timezone)
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, orderGroupsSQL, orgID, from, to, maxOrderGroups)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrderGroup
	for rows.Next() {
		var g OrderGroup
		if err := rows.Scan(&g.Source, &g.Campaign, &g.Currency, &g.Orders, &g.RevenueMinor); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// PeriodBounds turns the report's calendar dates (YYYY-MM-DD in the ad
// account's timezone) into the instants [since 00:00 local, until+1 day 00:00
// local). An empty or invalid zone falls back to UTC.
func PeriodBounds(since, until, timezone string) (time.Time, time.Time, error) {
	loc := time.UTC
	if tz := strings.TrimSpace(timezone); tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			loc = l
		}
	}
	from, err := time.ParseInLocation("2006-01-02", since, loc) // allow:timeformat: plain calendar date
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("metaconnect: bad period start: %w", err)
	}
	last, err := time.ParseInLocation("2006-01-02", until, loc) // allow:timeformat: plain calendar date
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("metaconnect: bad period end: %w", err)
	}
	return from, last.AddDate(0, 0, 1), nil
}

// orderGroupsSQL counts two kinds of paid orders of the organization:
//   - ticket orders (not test, not complimentary), and
//   - storefront merchandise orders (shop_orders origin 'shop', source 'web';
//     'shopify' is an old import), one order each, revenue total -
//     refunded_minor, labels from shop_orders.attribution (no sales link).
//
// Goods bought with tickets ('ticket_cart', 'ticket_topup' with a
// ticket_order_id) are not inside orders.total: their total - refunded_minor
// is added to the group of the labels of THAT ticket order, with orders +0
// (the ticket order is the order that is counted). Their own paid_at decides
// the period, so a ticket order outside it still gets the goods money, with
// orders 0. The currency is always the one of the money itself, never
// converted. Origin 'subscription' is excluded: a monthly charge is not a
// visit.
//
// A refund of tickets reaches its order the way ListSessionSummaryRefunds
// ties it to a session: through the order it names, else the ticket it names,
// else (older provider refunds) the checkout session of its payment intent.
// Only succeeded refunds count; the referral cashback is money to a referrer,
// not a refund to a buyer.
// Attribution of ticket and shop orders is read through one rule (eff): a bare
// fbclid last touch gives way to a Meta campaign first touch at most 90 days
// older. Its source list mirrors metaSources.
const orderGroupsSQL = `
WITH goods AS (
    SELECT so.id, so.origin, so.ticket_order_id, so.currency::text AS currency,
           so.total - so.refunded_minor AS amount, so.attribution
    FROM   shop_orders so
    WHERE so.org_id = $1
      AND  so.origin IN ('shop', 'ticket_cart', 'ticket_topup')
      AND  so.source = 'web'
      AND  so.status IN ('paid', 'shipped', 'partially_refunded', 'refunded')
      AND  so.paid_at >= $2 AND so.paid_at < $3
), tickets_paid AS (
    SELECT o.id, o.currency::text AS currency, o.total, o.attribution, o.sales_link_id, o.paid_at
    FROM   orders o
    WHERE o.org_id = $1
      AND  o.status IN ('paid', 'partially_refunded', 'refunded')
      AND  NOT o.is_test
      AND  o.source <> 'complimentary'
), items AS (
    SELECT t.id, t.currency, t.total, 1 AS n, t.attribution, t.sales_link_id
    FROM   tickets_paid t
    WHERE  t.paid_at >= $2 AND t.paid_at < $3
    UNION ALL
    SELECT g.id, g.currency, g.amount, 1, g.attribution, NULL::uuid
    FROM   goods g
    WHERE  g.origin = 'shop'
    UNION ALL
    SELECT NULL::uuid, g.currency, g.amount, 0, t.attribution, t.sales_link_id
    FROM   goods g JOIN tickets_paid t ON t.id = g.ticket_order_id
    WHERE  g.origin <> 'shop'
), o AS (
    SELECT i.id, i.currency, i.total, i.n,
           CASE WHEN COALESCE(eff.a->>'utm_source', '') <> '' OR COALESCE(eff.a->>'utm_campaign', '') <> ''
                THEN eff.a->>'utm_source' ELSE sl.utm->>'utm_source' END AS src,
           CASE WHEN COALESCE(eff.a->>'utm_source', '') <> '' OR COALESCE(eff.a->>'utm_campaign', '') <> ''
                THEN eff.a->>'utm_campaign' ELSE sl.utm->>'utm_campaign' END AS cmp
    FROM   items i
    LEFT JOIN sales_links sl ON sl.id = i.sales_link_id AND sl.org_id = $1
    CROSS JOIN LATERAL (
        SELECT CASE WHEN i.attribution->>'utm_medium' = 'fbclid'
                     AND COALESCE(i.attribution->>'utm_campaign', '') = ''
                     AND COALESCE(i.attribution#>>'{first,utm_campaign}', '') <> ''
                     AND lower(btrim(i.attribution#>>'{first,utm_source}')) IN
                         ('facebook', 'fb', 'instagram', 'ig', 'meta', 'facebook_ads', 'instagram_ads', 'an', 'msg')
                     AND (i.attribution#>>'{first,landed_at}')::timestamptz
                         >= (i.attribution->>'landed_at')::timestamptz - interval '2160 hours'
                    THEN i.attribution->'first' ELSE i.attribution END AS a
    ) eff
), ref AS (
    SELECT r.order_id AS oid, r.amount
    FROM   refunds r JOIN o ON o.id = r.order_id
    WHERE  r.state = 'succeeded' AND r.shop_order_id IS NULL AND r.origin <> 'referral_cashback'
    UNION ALL
    SELECT rt.order_id, r.amount
    FROM   refunds r
    JOIN   tickets rt ON rt.id = r.ticket_id
    JOIN   o ON o.id = rt.order_id
    WHERE  r.order_id IS NULL
      AND  r.state = 'succeeded' AND r.shop_order_id IS NULL AND r.origin <> 'referral_cashback'
    UNION ALL
    SELECT po.id, r.amount
    FROM   refunds r
    JOIN   payment_intents pi ON pi.id = r.payment_intent_id
    JOIN   orders po ON po.checkout_session_id = pi.checkout_session_id
    JOIN   o ON o.id = po.id
    LEFT JOIN tickets rt ON rt.id = r.ticket_id
    WHERE  r.order_id IS NULL AND rt.order_id IS NULL
      AND  r.state = 'succeeded' AND r.shop_order_id IS NULL AND r.origin <> 'referral_cashback'
), refsum AS (
    SELECT oid, sum(amount)::bigint AS amount FROM ref GROUP BY oid
)
SELECT lower(btrim(left(COALESCE(o.src, ''), 128))) AS src,
       btrim(left(COALESCE(o.cmp, ''), 128))        AS cmp,
       o.currency,
       sum(o.n)::bigint,
       COALESCE(sum(o.total - COALESCE(rs.amount, 0)), 0)::bigint
FROM   o LEFT JOIN refsum rs ON rs.oid = o.id
GROUP  BY 1, 2, 3
ORDER  BY 4 DESC, 1, 2, 3
LIMIT  $4`

func normName(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

type oursAcc struct {
	byCur map[string]*OursCurrency
}

func (a *oursAcc) add(cur string, g OrderGroup, kind string) {
	if a.byCur == nil {
		a.byCur = map[string]*OursCurrency{}
	}
	c := a.byCur[cur]
	if c == nil {
		c = &OursCurrency{Currency: cur}
		a.byCur[cur] = c
	}
	c.Orders += g.Orders
	c.RevenueMinor += g.RevenueMinor
	if kind == MatchByID {
		c.MatchByID += g.Orders
	} else {
		c.MatchByName += g.Orders
	}
}

func (a *oursAcc) list() []OursCurrency {
	out := make([]OursCurrency, 0, len(a.byCur))
	for _, c := range a.byCur {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Currency < out[j].Currency })
	return out
}

// Reconcile sets the platform's own sales beside Meta's numbers: per campaign
// `Ours` (per currency, never converted) and `Flags`, and the report's
// Reconciliation block. A campaign id match wins over a name match; a name is
// used only when exactly one campaign carries it. Nothing is hidden: orders
// of a Meta source that name no campaign are counted as unmatched, orders with
// no labels only counted.
func Reconcile(rep AdsReport, groups []OrderGroup) AdsReport {
	byID := make(map[string]int, len(rep.Campaigns))
	nameCount := map[string]int{}
	byName := map[string]int{}
	for i, c := range rep.Campaigns {
		byID[c.ID] = i
		if n := normName(c.Name); n != "" {
			nameCount[n]++
			byName[n] = i
		}
	}
	camps := make([]AdCampaignItem, len(rep.Campaigns))
	copy(camps, rep.Campaigns)
	acc := make([]oursAcc, len(camps))
	var rec Reconciliation
	unmatched := map[string]*CurrencyTotal{}

	for _, g := range groups {
		cur := strings.ToUpper(strings.TrimSpace(g.Currency))
		rec.OrdersTotal += g.Orders
		src := strings.TrimSpace(g.Source)
		cmp := strings.TrimSpace(g.Campaign)
		if src == "" && cmp == "" {
			rec.OrdersUntagged += g.Orders
			continue
		}
		rec.OrdersTagged += g.Orders
		if cmp != "" {
			if i, ok := byID[cmp]; ok {
				acc[i].add(cur, g, MatchByID)
				continue
			}
			if n := normName(cmp); (src == "" || IsMetaSource(src)) && nameCount[n] == 1 { // a name is weaker than an id: Meta or unlabelled source only
				acc[byName[n]].add(cur, g, MatchByName)
				continue
			}
		}
		if IsMetaSource(src) {
			rec.UnmatchedMeta.Orders += g.Orders
			u := unmatched[cur]
			if u == nil {
				u = &CurrencyTotal{Currency: cur}
				unmatched[cur] = u
			}
			u.Orders += g.Orders
			u.RevenueMinor += g.RevenueMinor
		}
	}
	rec.UnmatchedMeta.ByCurrency = make([]CurrencyTotal, 0, len(unmatched))
	for _, u := range unmatched {
		rec.UnmatchedMeta.ByCurrency = append(rec.UnmatchedMeta.ByCurrency, *u)
	}
	sort.Slice(rec.UnmatchedMeta.ByCurrency, func(i, j int) bool {
		return rec.UnmatchedMeta.ByCurrency[i].Currency < rec.UnmatchedMeta.ByCurrency[j].Currency
	})

	acctCur := strings.ToUpper(strings.TrimSpace(rep.AdAccount.Currency))
	for i := range camps {
		ours := acc[i].list()
		var m, revenue int64
		differs := false
		for _, o := range ours {
			m += o.Orders
			revenue += o.RevenueMinor
			if o.Currency != acctCur {
				differs = true
			}
		}
		n := camps[i].MetaPurchases
		flags := []string{}
		// Goods money without an order (a top-up of an earlier ticket order)
		// is still a sale: it silences the two "nothing sold" flags only.
		sold := m > 0 || revenue > 0
		switch {
		case n > 0 && !sold:
			flags = append(flags, FlagMetaNoOurs)
		case n == 0 && m > 0:
			flags = append(flags, FlagOursNoMeta)
		case n > 0 && m > 0:
			diff := n - m
			if diff < 0 {
				diff = -diff
			}
			big := n
			if m > big {
				big = m
			}
			limit := big / 4
			if limit < 2 {
				limit = 2
			}
			if diff > limit {
				flags = append(flags, FlagPurchasesMismatch)
			}
		}
		if camps[i].SpendMinor > 0 && !sold {
			flags = append(flags, FlagSpendNoSales)
		}
		if differs {
			flags = append(flags, FlagCurrencyDiffers)
		}
		camps[i].Ours = ours
		camps[i].Flags = flags
	}
	rep.Campaigns = camps
	rep.Reconciliation = rec
	return rep
}
