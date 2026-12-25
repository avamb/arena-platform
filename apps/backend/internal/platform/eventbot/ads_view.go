package eventbot

// ads_view.go — the pure part of the ad account screens. It repeats the rules of
// the web event center (apps/event-center/src/lib/adsOverview.ts): the status
// filter, the return on ad spend, the parameters of a finding. Money is never
// converted between currencies.

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// adsUTMTemplate goes into the "URL parameters" field of an ad.
const adsUTMTemplate = "utm_source=facebook&utm_campaign={{campaign.id}}&utm_term={{adset.id}}&utm_content={{ad.id}}"

var (
	adsStatuses   = []string{"running", "paused", "rejected", "no_budget", "ended", "scheduled", "other"}
	adsObjectives = []string{"sales_site", "leads", "traffic", "engagement", "awareness", "app", "other"}
	adsFlags      = []string{"purchases_mismatch", "spend_no_sales", "meta_no_ours", "ours_no_meta", "currency_differs"}
	adsFindings   = []string{"nothing_running", "spend_no_sales", "rejected_ad", "no_budget", "price_jump", "pixel_drop", "purchases_mismatch", "untagged_share", "unmatched_meta"}
)

// The status filter, as it travels in a callback.
const (
	adsRunning    = "r"
	adsNotRunning = "n"
	adsAll        = "a"
)

func adsMatches(status, filter string) bool {
	switch filter {
	case adsRunning:
		return status == "running"
	case adsNotRunning:
		return status != "running"
	}
	return true
}

// filterCampaigns keeps the campaigns of a filter by THEIR OWN status, with only
// the matching ads inside; an ad set stays when it matches or one of its ads
// does.
func filterCampaigns(list []openapi.MetaAdsCampaign, filter string) []openapi.MetaAdsCampaign {
	if filter == adsAll {
		return list
	}
	var out []openapi.MetaAdsCampaign
	for _, c := range list {
		if !adsMatches(c.Status, filter) {
			continue
		}
		var sets []openapi.MetaAdsAdset
		for _, s := range c.Adsets {
			var ads []openapi.MetaAdsAd
			for _, a := range s.Ads {
				if adsMatches(a.Status, filter) {
					ads = append(ads, a)
				}
			}
			s.Ads = ads
			if adsMatches(s.Status, filter) || len(ads) > 0 {
				sets = append(sets, s)
			}
		}
		c.Adsets = sets
		out = append(out, c)
	}
	return out
}

type roasKind int

const (
	roasNone roasKind = iota
	roasDiffers
	roasValue
)

// roasOf is revenue over spend, only when the revenue is in the currency of the
// ad account.
func roasOf(c openapi.MetaAdsCampaign, accountCurrency string) (roasKind, float64) {
	if len(c.Ours) == 0 || c.SpendMinor <= 0 {
		return roasNone, 0
	}
	i := slices.IndexFunc(c.Ours, func(o openapi.MetaAdsOurs) bool { return o.Currency == accountCurrency })
	if i < 0 {
		return roasDiffers, 0
	}
	return roasValue, math.Floor(float64(c.Ours[i].RevenueMinor)/float64(c.SpendMinor)*100+0.5) / 100
}

func adsNumber(v float64, locale string) string {
	s := strconv.FormatFloat(v, 'f', -1, 64)
	if NormalizeLocale(locale) != "en" {
		s = strings.Replace(s, ".", ",", 1)
	}
	return s
}

// adsCount is a whole number with the thousands separator of the language.
func adsCount(n int64, locale string) string {
	return strings.TrimSpace(FormatMoney(n*100, "", locale))
}

// adsKey names a Meta object in a callback: the end of its id, so that two ids
// always fit 64 bytes.
func adsKey(id string) string {
	if len(id) > 12 {
		return id[len(id)-12:]
	}
	return id
}

// adsFind is the one item with the key; two matches refuse rather than guess.
func adsFind[T any](list []T, key string, id func(T) string) (T, int, bool) {
	var found T
	at, n := 0, 0
	for i, it := range list {
		if adsKey(id(it)) == key {
			found, at, n = it, i, n+1
		}
	}
	return found, at, n == 1
}

// ─── the short memory of Meta's answers ───────────────────────────────────────

const adsCacheTTL = time.Minute

type adsCacheKey struct {
	org  uuid.UUID
	days int // 0: the weekly summary
}

type adsCacheEntry struct {
	at  time.Time
	val any
}

// adsCache keeps an answer of Meta for a minute, so that paging does not ask
// again. The role is checked before every read of it (adsPress).
type adsCache struct {
	mu sync.Mutex
	m  map[adsCacheKey]adsCacheEntry
}

func (c *adsCache) get(k adsCacheKey, now time.Time) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[k]
	if !ok || now.Sub(e.at) >= adsCacheTTL {
		return nil, false
	}
	return e.val, true
}

func (c *adsCache) put(k adsCacheKey, val any, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[adsCacheKey]adsCacheEntry{}
	}
	for old, e := range c.m {
		if now.Sub(e.at) >= adsCacheTTL {
			delete(c.m, old)
		}
	}
	c.m[k] = adsCacheEntry{at: now, val: val}
}
