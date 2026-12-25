package eventbot

// wizard_fresh.go — the dates of an edited event are read again before the
// draft decides anything about them.
//
// A draft lives for days, and its dates may change meanwhile: from the
// "Sessions" screens, the web event center, a site or another manager. The
// rules:
//
//   - the time, the place, the sales end and the doors of a date that exists
//     are the site's. The draft takes them over and never sends them;
//   - the categories of a date the person did not change are the site's too;
//   - the categories the person entered are theirs, but when the site's have
//     changed since, they are saved only after the person was told ("Save
//     anyway", DraftSession.Clash);
//   - a date cancelled or deleted elsewhere is never sent;
//   - a date whose prices the bot cannot say in full (wizard_shape.go) takes no
//     price change from here.
//
// Everything is judged by this read, never by what the stored draft claims
// about itself: a draft of an older version of the bot is as safe as a new one.

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// freshScope is how much refreshDates reads.
type freshScope int

const (
	// freshPlan: only what the save needs. Nothing is read when the save
	// sends no existing date.
	freshPlan freshScope = iota
	// freshScreen: the times of every date, the categories of the dates in
	// the plan.
	freshScreen
	// freshAll: the times and the categories of every date.
	freshAll
)

// siteDate is one existing date as the site has it now.
type siteDate struct {
	gone    bool
	date    DraftSession // time, place, sales end, doors, currency, plan, partner
	tickets *DraftTickets
}

// freshFound is what a read of the dates found that the person was not told yet.
type freshFound struct {
	news  []string // about the dates the save would send
	clash bool     // categories the person changed were changed there too
}

func (f freshFound) anything() bool { return len(f.news) > 0 || f.clash }

// refreshDates reads the draft's existing dates again and brings the draft up
// to them. It returns what the person has to know about the dates the save
// would send. On an error the draft is as it was, and err is nil when the
// failed read concerns no date in the plan.
func (w *Wizard) refreshDates(ctx context.Context, io EditIO, ws WizSession, d *Draft, scope freshScope) (freshFound, error) {
	eventID, perr := uuid.Parse(d.Event.EventID)
	if d.Mode != ModeEdit || perr != nil {
		return freshFound{}, nil
	}
	currency := d.currencyChanged()
	need := make([]bool, len(d.Sessions)) // dates the save sends: their read must succeed
	needed, existing := false, false
	for i, p := range d.sendPlan() {
		s := d.Sessions[i]
		existing = existing || s.SessionID != ""
		need[i] = s.SessionID != "" && !s.Gone && (p || currency)
		needed = needed || need[i]
	}
	if !existing || (scope == freshPlan && !needed) {
		return freshFound{}, nil
	}
	forgive := func(err error) (freshFound, error) {
		if needed {
			return freshFound{}, err
		}
		return freshFound{}, nil
	}
	sessions, err := io.ListSessions(ctx, ws.JWT, ws.OrgID, eventID)
	if err != nil {
		return forgive(err)
	}
	byID := map[string]openapi.SessionItem{}
	for _, s := range sessions {
		byID[s.Id.String()] = s
	}
	// Everything is read before anything is changed.
	var venues map[string]VenueRef
	site := make([]*siteDate, len(d.Sessions))
	for i, ds := range d.Sessions {
		if ds.SessionID == "" {
			continue
		}
		s, ok := byID[ds.SessionID]
		if !ok || string(s.Status) == "cancelled" {
			site[i] = &siteDate{gone: true}
			continue
		}
		v := VenueRef{ID: ds.VenueID, Name: ds.VenueName, CityID: ds.CityID, Timezone: ds.Timezone, CountryISO2: ds.CountryISO2}
		if s.VenueId.String() != ds.VenueID {
			if venues == nil {
				if venues, err = w.venuesByID(ctx, ws); err != nil {
					return forgive(err)
				}
			}
			v = venues[s.VenueId.String()]
		}
		at := &siteDate{date: siteDateOf(s, v)}
		if need[i] || scope == freshAll {
			tk := DraftTickets{Mode: d.ticketsOf(i).Mode}
			if at.date.External == nil {
				read, places, err := readTickets(ctx, io, ws, eventID, s, zoneOf(v))
				if err != nil {
					if need[i] {
						return freshFound{}, err
					}
					site[i] = at // its times are known, its categories stay as read before
					continue
				}
				if hasCategories(read) {
					tk = read
				}
				if places > 0 {
					at.date.Capacity = places
				}
			}
			at.tickets = &tk
		}
		site[i] = at
	}

	var found freshFound
	for i, at := range site {
		if at == nil {
			continue
		}
		news, clash := w.adoptDate(ws.Locale, d, i, *at, need[i])
		found.news = append(found.news, news...)
		found.clash = found.clash || clash
	}
	switch {
	case !currency:
		// The event's currency is its first date's, as when it was opened.
		if s := d.Sessions[d.firstLive()]; s.SessionID != "" && s.SaleCurrency != "" {
			d.Currency = s.SaleCurrency
			if d.Loaded != nil {
				d.Loaded.Currency = s.SaleCurrency
			}
		}
	case d.anyWebOnly():
		// A new currency goes with every price of the event.
		d.Currency = d.Loaded.Currency
		found.news = append(found.news, w.texts.T(ws.Locale, "bot.wz.fresh_currency_web", nil))
	}
	if len(d.Sessions) > 0 {
		d.Tickets = cloneTickets(*d.ticketsOf(d.firstLive()))
	}
	d.refreshChanged()
	return found, nil
}

// currencyChanged reports a currency the person picked for an edited event.
func (d *Draft) currencyChanged() bool {
	return d.Mode == ModeEdit && d.Loaded != nil && d.fieldChanged("currency")
}

// venuesByID is every venue the organization may use.
func (w *Wizard) venuesByID(ctx context.Context, ws WizSession) (map[string]VenueRef, error) {
	venues, err := w.refs.Venues(ctx, ws.JWT, ws.OrgID)
	if err != nil {
		return nil, err
	}
	// An event may sit at a venue another organization owns and the platform
	// verified: its name and zone come from the shared list.
	venues = append(venues, w.sharedVenues(ctx, ws, "", "")...)
	out := make(map[string]VenueRef, len(venues))
	for _, v := range venues {
		out[v.ID] = v
	}
	return out, nil
}

func zoneOf(v VenueRef) *time.Location {
	if v.Timezone != "" {
		if l, err := time.LoadLocation(v.Timezone); err == nil {
			return l
		}
	}
	return time.UTC
}

// siteDateOf reads a session of the site into the draft's form, its
// categories aside.
func siteDateOf(s openapi.SessionItem, v VenueRef) DraftSession {
	start := s.StartAt.In(zoneOf(v))
	ds := DraftSession{
		SessionID:    s.Id.String(),
		Date:         start.Format(isoLayout),
		Time:         start.Format("15:04"), // allow:timeformat: wall-clock time of the draft
		VenueID:      v.ID,
		VenueName:    v.Name,
		CityID:       v.CityID,
		Timezone:     v.Timezone,
		CountryISO2:  v.CountryISO2,
		Capacity:     int(s.CapacityTotal),
		SaleCurrency: s.Currency,
	}
	if s.CapacityOverride != nil {
		ds.Capacity = int(*s.CapacityOverride)
	}
	if !s.SalesEndAt.IsZero() {
		ds.SalesEndMin = int(s.SalesEndAt.Sub(s.StartAt).Round(time.Minute) / time.Minute)
	}
	if s.DoorsOpenAt != nil {
		ds.DoorsMin = int(s.StartAt.Sub(*s.DoorsOpenAt).Round(time.Minute) / time.Minute)
	}
	if s.SeatingPlanVersionId != nil {
		ds.PlanVersionID = s.SeatingPlanVersionId.String()
	}
	if s.SalesMode == "external" && s.External != nil {
		ds.External = draftExternalFromAPI(s.External)
	}
	return ds
}

// adoptDate brings date i up to the site and says what changed there, for a
// date the save would send.
func (w *Wizard) adoptDate(loc string, d *Draft, i int, at siteDate, planned bool) (news []string, clash bool) {
	t := func(key string, data map[string]any) string { return w.texts.T(loc, key, data) }
	s := &d.Sessions[i]
	if at.gone {
		told := s.Gone || !planned
		s.Gone, s.Clash = true, false
		if told {
			return nil, false
		}
		return []string{t("bot.wz.fresh_gone", map[string]any{"When": dateLabel(*s)})}, false
	}
	s.Gone = false
	was, now := w.dateWords(loc, *s, at.date)
	if was != now && planned {
		news = append(news, t("bot.wz.fresh_moved", map[string]any{"Old": was, "Now": now}))
	}
	n := at.date
	s.Date, s.Time, s.SalesEndMin, s.DoorsMin, s.SaleCurrency = n.Date, n.Time, n.SalesEndMin, n.DoorsMin, n.SaleCurrency
	if s.VenueID != n.VenueID {
		s.VenueID, s.VenueName, s.CityID, s.Timezone, s.CountryISO2 = n.VenueID, n.VenueName, n.CityID, n.Timezone, n.CountryISO2
		s.CityName, s.CountryID, s.CountryName = "", "", ""
	}
	if at.tickets == nil {
		return news, false
	}
	line, clash := w.adoptTickets(loc, d, i, at)
	if line != "" {
		news = append(news, line)
	}
	return news, clash
}

// adoptTickets reconciles the categories (or the partner box office) of an
// existing date with the site's. line tells the person their change is not
// sent; clash reports that the site's categories changed under theirs (told by
// clashLines on every screen until the person decides).
func (w *Wizard) adoptTickets(loc string, d *Draft, i int, at siteDate) (line string, clash bool) {
	t := func(key string, data map[string]any) string { return w.texts.T(loc, key, data) }
	s := &d.Sessions[i]
	fresh := cloneTickets(*at.tickets)
	planChanged := s.PlanVersionID != at.date.PlanVersionID
	sellerChanged := (s.External == nil) != (at.date.External == nil)
	s.PlanVersionID = at.date.PlanVersionID

	var before DraftLoadedDate
	known := false
	if d.Loaded == nil {
		d.Loaded = &DraftLoaded{Event: d.Event, Currency: d.Currency}
	}
	if d.Loaded.Dates == nil {
		d.Loaded.Dates = map[string]DraftLoadedDate{}
	}
	before, known = d.Loaded.Dates[s.SessionID]
	d.Loaded.Dates[s.SessionID] = DraftLoadedDate{Tickets: cloneTickets(fresh), Capacity: at.date.Capacity, External: at.date.External.clone()}

	takeSite := func() {
		s.Tickets, s.Capacity, s.External = &fresh, at.date.Capacity, at.date.External.clone()
		s.Dirty, s.Clash = false, false
	}
	switch {
	case !s.Dirty:
		takeSite()
		return "", false
	case sellerChanged || planChanged:
		takeSite()
		return t("bot.wz.fresh_dropped", map[string]any{"When": dateLabel(*s)}), false
	case fresh.WebOnly:
		takeSite()
		return t("bot.wz.fresh_web", map[string]any{"When": dateLabel(*s)}), false
	}
	if s.External == nil {
		mine := s.Tickets
		if s.seated() {
			// The categories are the plan's: only the prices are the person's.
			merged := mergeSeatPrices(*mine, before.Tickets, fresh)
			s.Tickets = &merged
		} else {
			bindTierIDs(mine, fresh)
			if mine.Mode != ModeParallel {
				// The person is not asked for the places of the date.
				s.Capacity = at.date.Capacity
			}
		}
		if i == 0 {
			d.Tickets = cloneTickets(*s.Tickets)
		}
	}
	if !known || (sameSiteTickets(before.Tickets, fresh) && extEqual(before.External, at.date.External)) {
		return "", false
	}
	s.Clash = true
	return "", true
}

// dateWords spells what a date was in the draft and what it is on the site:
// the day and the time, and of the rest only what differs.
func (w *Wizard) dateWords(loc string, was, now DraftSession) (string, string) {
	t := func(key string, data map[string]any) string { return w.texts.T(loc, key, data) }
	a, b := []string{dateLabel(was)}, []string{dateLabel(now)}
	add := func(x, y string) { a, b = append(a, x), append(b, y) }
	if was.VenueID != now.VenueID {
		add(Esc(was.VenueName), Esc(now.VenueName))
	}
	if was.SalesEndMin != now.SalesEndMin {
		label := t("bot.wz.ack_sales_end", nil) + ": "
		add(label+salesEndLabel(t, &was), label+salesEndLabel(t, &now))
	}
	if was.DoorsMin != now.DoorsMin {
		doors := func(s DraftSession) string {
			if v := doorsLabel(&s); v != "" {
				return v
			}
			return t("bot.wz.ack_doors_none", nil)
		}
		label := t("bot.wz.ack_doors", nil) + ": "
		add(label+doors(was), label+doors(now))
	}
	return strings.Join(a, " · "), strings.Join(b, " · ")
}

// clashLines names the dates whose categories the person changed while the
// site's changed too, with what the site has now.
func (w *Wizard) clashLines(loc string, d *Draft) []string {
	var out []string
	for i, s := range d.Sessions {
		if !s.Clash || s.Gone || !s.Dirty || d.Loaded == nil {
			continue
		}
		l := d.Loaded.Dates[s.SessionID]
		list := w.ticketsText(loc, d.dateCurrency(i), &l.Tickets)
		if l.External != nil {
			list = w.externalText(loc, d.dateCurrency(i), l.External)
		}
		out = append(out, w.texts.T(loc, "bot.wz.fresh_clash", map[string]any{"When": dateLabel(s), "List": list}))
	}
	return out
}

func (d *Draft) anyClash() bool {
	for _, s := range d.Sessions {
		if s.Clash && s.Dirty && !s.Gone {
			return true
		}
	}
	return false
}

func (d *Draft) clearClashes() {
	for i := range d.Sessions {
		d.Sessions[i].Clash = false
	}
}

// sameSiteTickets compares what the draft read with what the site has now, by
// what a person sets: how many were sold is not a change, and a category the
// draft itself created has no id in it yet.
func sameSiteTickets(a, b DraftTickets) bool {
	if a.WebOnly != b.WebOnly || a.Mode != b.Mode || len(a.Categories) != len(b.Categories) || len(a.Schedule) != len(b.Schedule) {
		return false
	}
	for i := range a.Categories {
		x, y := a.Categories[i], b.Categories[i]
		if x.TierID != "" && y.TierID != "" && x.TierID != y.TierID {
			return false
		}
		if !sameName(x.Name, y.Name) || x.PriceMinor != y.PriceMinor || x.SellUntil != y.SellUntil ||
			x.SellLimit != y.SellLimit || x.Addon != y.Addon || x.Goods != y.Goods {
			return false
		}
		if a.Mode == ModeParallel && x.Places != y.Places {
			return false
		}
	}
	for i := range a.Schedule {
		if a.Schedule[i] != b.Schedule[i] {
			return false
		}
	}
	return true
}

func sameName(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// bindTierIDs gives the person's categories the ids the site has now: an id
// that still exists stays, a category without one takes its namesake's, an id
// that is gone is dropped (the category is then a new one).
func bindTierIDs(mine *DraftTickets, site DraftTickets) {
	free := map[string]bool{}
	for _, c := range site.Categories {
		free[c.TierID] = true
	}
	for i := range mine.Categories {
		if c := &mine.Categories[i]; free[c.TierID] {
			free[c.TierID] = false
		} else {
			c.TierID = ""
		}
	}
	for i := range mine.Categories {
		c := &mine.Categories[i]
		if c.TierID != "" {
			continue
		}
		for _, x := range site.Categories {
			if free[x.TierID] && sameName(x.Name, c.Name) {
				c.TierID, free[x.TierID] = x.TierID, false
				break
			}
		}
	}
}

// mergeSeatPrices is the site's categories of a seated date with the prices
// the person changed.
func mergeSeatPrices(mine, before, site DraftTickets) DraftTickets {
	was, set := map[string]int64{}, map[string]int64{}
	for _, c := range before.Categories {
		was[c.TierID] = c.PriceMinor
	}
	for _, c := range mine.Categories {
		if p, ok := was[c.TierID]; !ok || p != c.PriceMinor {
			set[c.TierID] = c.PriceMinor
		}
	}
	out := cloneTickets(site)
	for i := range out.Categories {
		if p, ok := set[out.Categories[i].TierID]; ok {
			out.Categories[i].PriceMinor = p
		}
	}
	return out
}
