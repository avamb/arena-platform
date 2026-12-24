package eventbot

// funnelKeys lists the bot.fn.* keys of the funnel screens (funnel_screens.go).
var funnelKeys = func() []string {
	keys := []string{
		"bot.fn.card_btn", "bot.fn.org_btn", "bot.fn.events_btn", "bot.fn.events_title", "bot.fn.events_empty",
		"bot.fn.title_event", "bot.fn.title_org", "bot.fn.window", "bot.fn.session", "bot.fn.session_btn",
		"bot.fn.all_sessions", "bot.fn.pick_session", "bot.fn.one_session_note", "bot.fn.no_browser",
		"bot.fn.steps_title", "bot.fn.transition", "bot.fn.suspect", "bot.fn.revenue", "bot.fn.traffic",
		"bot.fn.empty", "bot.fn.note", "bot.fn.today", "bot.fn.last_days",
		"bot.fn.sources_btn", "bot.fn.links_btn", "bot.fn.gateway_btn", "bot.fn.delivery_btn", "bot.fn.outbound_btn", "bot.fn.refresh_btn",
		"bot.fn.kind_ad", "bot.fn.kind_meta", "bot.fn.kind_other", "bot.fn.meta_hint", "bot.fn.direct", "bot.fn.campaign",
		"bot.fn.gateway_note", "bot.fn.delivery_note", "bot.fn.delivery_line", "bot.fn.skipped",
		"bot.fn.out_total", "bot.fn.out_share", "bot.fn.out_empty", "bot.fn.out_by_day", "bot.fn.out_by_seller",
		"bot.fn.out_by_source", "bot.fn.out_direct", "bot.fn.charts_btn",
	}
	for _, step := range funnelSteps {
		keys = append(keys, "bot.fn.step_"+step)
	}
	for _, kind := range funnelKinds {
		keys = append(keys, "bot.fn.conv_"+kind)
	}
	return keys
}()

func init() { MessageKeys = append(MessageKeys, funnelKeys...) }
