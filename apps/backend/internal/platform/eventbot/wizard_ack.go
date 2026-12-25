package eventbot

import (
	"context"
	"strings"
)

// Apply advances the draft by one answer (see apply) and, when the answer
// was accepted silently, prefixes the next question with a one-line
// confirmation of what was just chosen — "✔ Name: Wine tasting" — so the
// person always sees what the bot understood before answering the next
// question. A step that already explains itself (an error, a poster
// accepted, a date added) keeps its own note; "back" and "cancel" confirm
// nothing.
func (w *Wizard) Apply(ctx context.Context, ws WizSession, d *Draft, in WizInput) (string, error) {
	before := d.Step
	d.rejected = ""
	note, err := w.apply(ctx, ws, d, in)
	if err == nil {
		if in := strings.TrimSpace(in.Data); d.Step != before && in != "cancel" && in != "back" {
			d.Untouched = false
		}
		// What the edit card lists is the draft against the loaded event,
		// worked out after every answer (wizard_undo.go).
		d.refreshChanged()
	}
	if err != nil || note != "" || d.Step == before {
		return note, err
	}
	switch strings.TrimSpace(in.Data) {
	case "back", "cancel", "cancel:no", "cancel:keep", "e:home":
		return note, nil
	}
	return w.ack(ws, before, d), nil
}

// ack renders the confirmation line for the step just answered, or "" when
// the value is not final yet (a new promoter, city or venue being typed in).
func (w *Wizard) ack(ws WizSession, step string, d *Draft) string {
	loc := ws.Locale
	t := func(key string, data map[string]any) string { return w.texts.T(loc, key, data) }
	line := func(labelKey, value string) string {
		if value == "" {
			return ""
		}
		return t("bot.wz.ack", map[string]any{"Label": t(labelKey, nil), "Value": value})
	}
	cur := d.currencyOrGuess()
	s := d.session()
	lastCat := func() *DraftCategory {
		cats := d.tk().Categories
		if len(cats) == 0 {
			return nil
		}
		return &cats[len(cats)-1]
	}
	// A date of an edited event got its categories and the person is back on
	// "one more date?": say what the date now sells.
	if d.Step == stSMore && d.Mode == ModeEdit && d.Cur >= 0 && d.Cur < len(d.Sessions) {
		switch step {
		case stSTickets, stTChanges, stTChangeMore, stTCatLast, stTCatMore:
			return line("bot.wz.ack_tickets", w.ticketsText(loc, cur, d.ticketsOf(d.Cur)))
		}
	}
	switch step {
	case stEvSeller:
		if d.External != nil {
			return line("bot.wz.ack_seller", t("bot.wz.ack_seller_partner", nil))
		}
		return line("bot.wz.ack_seller", t("bot.wz.ack_seller_us", nil))
	case stExtURL:
		return line("bot.wz.ack_ext_url", Esc(d.extCurrent().URL))
	case stExtName:
		return line("bot.wz.ack_ext_name", Esc(d.extCurrent().SellerName))
	case stExtPrice:
		if d.Mode == ModeEdit {
			return "" // the card follows: its list of changes says it
		}
		if e := d.extCurrent(); e.PriceFromMinor != nil {
			return line("bot.wz.ack_ext_price", FormatMoney(*e.PriceFromMinor, cur, loc))
		}
		return line("bot.wz.ack_ext_price", t("bot.wz.ack_none", nil))
	case stEvName:
		return line("bot.wz.ack_name", Esc(d.Event.Name))
	case stEvAge:
		return line("bot.wz.ack_age", d.Event.Age)
	case stEvPromoter, stPromoterLegal:
		if d.Step == stPromoterName || d.Step == stPromoterLegal {
			return ""
		}
		if d.Event.PromoterID == "" && d.Event.PromoterName == "" {
			// The organization itself, by its own name — "your organization"
			// meant nothing to the first organizers who saw it (2026-09-29).
			if ws.OrgName != "" {
				return line("bot.wz.ack_promoter", Esc(ws.OrgName))
			}
			return line("bot.wz.ack_promoter", t("bot.wz.ack_promoter_org", nil))
		}
		return line("bot.wz.ack_promoter", Esc(d.Event.PromoterName))
	case stEvSeries:
		return line("bot.ser.wz_label", Esc(d.Event.SeriesName))
	case stEvPoster:
		if d.Event.PosterMediaID == "" {
			return line("bot.wz.ack_poster", t("bot.wz.ack_poster_none", nil))
		}
		return ""
	case stSDate:
		if s == nil {
			return ""
		}
		return line("bot.wz.ack_date", DisplayDate(s.Date))
	case stSTime:
		if s == nil {
			return ""
		}
		return line("bot.wz.ack_time", s.Time)
	case stSSalesEnd, stSSalesEndTime:
		if s == nil || d.Step == stSSalesEndTime {
			return ""
		}
		return line("bot.wz.ack_sales_end", salesEndLabel(t, s))
	case stSDoors:
		if s == nil {
			return ""
		}
		if v := doorsLabel(s); v != "" {
			return line("bot.wz.ack_doors", v)
		}
		return line("bot.wz.ack_doors", t("bot.wz.ack_doors_none", nil))
	case stSCountry:
		if s == nil {
			return ""
		}
		return line("bot.wz.ack_country", Esc(s.CountryName))
	case stSCity, stCityName:
		if s == nil || d.Step == stCityName {
			return ""
		}
		return line("bot.wz.ack_city", Esc(s.CityName))
	case stSVenue, stVName, stVAddress, stVCapacity, stVTz:
		switch d.Step {
		case stVName, stVAddress, stVCapacity, stVTz:
			return ""
		}
		if s == nil {
			return ""
		}
		// A venue arena already knows the size of says so at once, so the
		// "keep 220" button on the next question is not a mystery number.
		if s.Capacity > 0 {
			return line("bot.wz.ack_venue", t("bot.wz.ack_venue_cap", map[string]any{"Venue": Esc(s.VenueName), "Capacity": s.Capacity}))
		}
		return line("bot.wz.ack_venue", Esc(s.VenueName))
	case stSCapacity:
		if s == nil || s.Capacity <= 0 {
			return ""
		}
		return line("bot.wz.ack_capacity", itoa(s.Capacity))
	case stTName:
		if c := lastCat(); c != nil {
			return line("bot.wz.ack_category", Esc(c.Name))
		}
	case stTPrice:
		if c := lastCat(); c != nil {
			return line("bot.wz.ack_price", w.priceText(loc, c.PriceMinor, cur))
		}
	case stTChangePrice:
		if sched := d.tk().Schedule; len(sched) > 0 {
			st := sched[len(sched)-1]
			return line("bot.wz.ack_step", t("bot.wz.summary_schedule_item", map[string]any{"Date": DisplayDate(st.From), "Price": w.priceText(loc, st.PriceMinor, cur)}))
		}
	case stTCatName:
		return line("bot.wz.ack_category", Esc(d.Scratch.Cat.Name))
	case stTCatPrice:
		return line("bot.wz.ack_price", w.priceText(loc, d.Scratch.Cat.PriceMinor, cur))
	case stTCatPlaces:
		if c := lastCat(); c != nil && c.Places > 0 {
			return line("bot.wz.ack_places", itoa(c.Places))
		}
	case stTCatLast:
		if d.Step == stTCatUntil {
			return ""
		}
		if c := lastCat(); c != nil {
			return line("bot.wz.ack_category", t("bot.wz.ack_category_last", map[string]any{"Name": Esc(c.Name)}))
		}
	case stTCatUntil:
		c := lastCat()
		if c == nil {
			return ""
		}
		until := ""
		if c.SellUntil != "" {
			until = DisplayDate(c.SellUntil)
		}
		limit := ""
		if c.SellLimit > 0 {
			limit = itoa(c.SellLimit)
		}
		return t("bot.wz.ack_end", map[string]any{"Name": Esc(c.Name), "Until": until, "Limit": limit})
	case stXDescription:
		if strings.TrimSpace(d.Event.Description) == "" {
			return line("bot.wz.ack_description", t("bot.wz.ack_none", nil))
		}
		return line("bot.wz.ack_description", t("bot.wz.ack_saved", nil))
	case stXCurrency:
		return line("bot.wz.ack_currency", d.Currency)
	case stXChannels:
		names := make([]string, 0, len(d.Channels))
		for _, c := range d.Channels {
			names = append(names, Esc(c.Name))
		}
		return line("bot.wz.ack_channels", strings.Join(names, ", "))
	}
	return ""
}
