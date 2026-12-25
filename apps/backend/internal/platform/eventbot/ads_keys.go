package eventbot

// adsKeys lists the bot.mads.* keys of the ad account screens (ads_screens.go).
var adsKeys = func() []string {
	var keys []string
	add := func(prefix string, names ...string) {
		for _, n := range names {
			keys = append(keys, "bot.mads."+prefix+n)
		}
	}
	add("", "btn", "title", "week_btn", "camps_btn", "loading", "unavailable", "graph_error",
		"week_period", "week_spent", "week_purchases", "week_orders", "orders_item", "orders_none", "week_campaigns",
		"findings_title", "findings_none", "finding_unknown",
		"account", "period", "days_btn", "filter_running", "filter_not_running", "filter_all", "empty", "filter_empty",
		"truncated", "rec_title", "rec_counts", "rec_unmatched", "utm_title", "utm_text",
		"f_status", "f_objective", "f_dates", "dates_range", "dates_from", "dates_to", "f_budget", "budget_daily", "budget_lifetime",
		"f_spend", "f_reach", "f_meta", "f_ours", "f_revenue", "f_roas", "roas_value", "roas_differs", "roas_none",
		"flag_unknown", "adsets_btn", "adsets_title", "no_adsets", "ads_title", "no_ads")
	add("sev_", "alert", "warn", "info")
	add("finding_", adsFindings...)
	add("status_", adsStatuses...)
	add("objective_", adsObjectives...)
	add("flag_", adsFlags...)
	return keys
}()

func init() { MessageKeys = append(MessageKeys, adsKeys...) }
