package doorreminder

import (
	"html"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	goi18n "github.com/nicksnyder/go-i18n/v2/i18n"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/doorbutton"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesnotify"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

const (
	// maxDates is how many dates one message names; the rest are counted.
	maxDates = 8
	// maxText stays under the 4096 UTF-16 units Telegram accepts.
	maxText = 4000

	maxEventRunes  = 100
	maxVenueRunes  = 60
	maxNameRunes   = 80
	maxButtonRunes = 40
	spareFrom      = 2 // with fewer phones seen lately the message advises a spare one
)

// The texts. The ones of the controllers' screens of the bot are shared, so a
// controller reads the same in the reminder and on the screen behind it.
const (
	keyTitleDay     = "bot.doorrem.title_day"
	keyTitleSoon    = "bot.doorrem.title_soon"
	keyOrg          = "bot.doorrem.org"
	keyDate         = "bot.doorrem.date"
	keyPhones       = "bot.doorrem.phones"
	keyNone         = "bot.doorrem.none"
	keyMore         = "bot.doorrem.more"
	keyMoreDates    = "bot.doorrem.more_dates"
	keyStandingHead = "bot.doorrem.standing_head"
	keyStandingNote = "bot.doorrem.standing_note"
	keySoonHint     = "bot.doorrem.soon_hint"
	keyAddDateBtn   = "bot.doorrem.add_date_btn"

	keyLine         = "bot.scan.ctl_line"
	keyKindOnce     = "bot.scan.kind_once"
	keyKindStanding = "bot.scan.kind_standing"
	keyPhoneOn      = "bot.scan.phone_on"
	keyPhoneOff     = "bot.scan.phone_off"
	keyPhoneSeen    = "bot.scan.phone_seen"
	keyAdvice       = "bot.scan.advice"
	keyAddBtn       = "bot.scan.new_btn"
	keyPhoneBtn     = "bot.scan.pair_btn"
	keyListBtn      = "bot.scan.ctrl_btn"
)

// MessageKeys are the texts the reminder needs in every locale of the bot.
var MessageKeys = []string{
	keyTitleDay, keyTitleSoon, keyOrg, keyDate, keyPhones, keyNone, keyMore, keyMoreDates,
	keyStandingHead, keyStandingNote, keySoonHint, keyAddDateBtn,
	keyLine, keyKindOnce, keyKindStanding, keyPhoneOn, keyPhoneOff, keyPhoneSeen, keyAdvice,
	keyAddBtn, keyPhoneBtn, keyListBtn,
}

// message is what one person is told.
type message struct {
	Kind    string
	OrgID   uuid.UUID
	OrgName string
	Dates   []scannerapp.OverviewSession
	// Standing are the permanent controllers of at least one of the dates.
	Standing []scannerapp.Controller
}

type texts struct{ bundle *i18n.Bundle }

func (t texts) t(locale, key string, data map[string]any) string {
	if t.bundle == nil {
		return key
	}
	cfg := &goi18n.LocalizeConfig{MessageID: key}
	if len(data) > 0 {
		cfg.TemplateData = data
	}
	// The English text comes back together with an error for a locale
	// without the key.
	if msg, _ := t.bundle.LocalizerFor(locale).Localize(cfg); msg != "" {
		return msg
	}
	return key
}

// render builds the text (Telegram HTML) and the buttons. A long list of
// controllers is shortened until the message fits.
func (t texts) render(locale string, m message) (string, [][]salesnotify.Button) {
	var text string
	for _, names := range []int{20, 10, 5, 3, 1, 0} {
		if text = t.text(locale, m, names); textUnits(text) <= maxText {
			break
		}
	}
	return text, t.buttons(locale, m)
}

// textUnits is the length Telegram counts: UTF-16 units with the entities
// resolved. The tags are counted too, so it never says too little.
func textUnits(s string) int { return len(utf16.Encode([]rune(html.UnescapeString(s)))) }

func (t texts) text(locale string, m message, names int) string {
	title := keyTitleDay
	if m.Kind == KindSoon {
		title = keyTitleSoon
	}
	blocks := []string{
		t.t(locale, title, nil) + "\n" + t.t(locale, keyOrg, map[string]any{"Name": esc(m.OrgName, maxEventRunes)}),
	}
	spare := false
	for i, d := range m.Dates {
		spare = spare || d.PhonesRecent < spareFrom
		if i >= maxDates {
			continue
		}
		data := map[string]any{"Name": esc(d.EventName, maxEventRunes), "When": when(d.StartAt, d.Timezone), "Doors": "", "Venue": ""}
		if d.DoorsOpenAt != nil {
			data["Doors"] = clock(*d.DoorsOpenAt, d.Timezone)
		}
		if d.VenueName != nil {
			data["Venue"] = esc(*d.VenueName, maxVenueRunes)
		}
		block := t.t(locale, keyDate, data)
		if len(d.Controllers) == 0 {
			block += "\n" + t.t(locale, keyNone, nil)
		} else {
			block += t.controllers(locale, d.Controllers, names, d.Timezone)
		}
		if m.Kind == KindDay {
			block += "\n" + t.t(locale, keyPhones, map[string]any{"N": d.PhonesConnected})
		}
		blocks = append(blocks, block)
	}
	if more := len(m.Dates) - maxDates; more > 0 {
		blocks = append(blocks, t.t(locale, keyMoreDates, map[string]any{"N": more}))
	}
	if len(m.Standing) > 0 {
		blocks = append(blocks, t.t(locale, keyStandingHead, nil)+
			t.controllers(locale, m.Standing, names, m.Dates[0].Timezone)+
			"\n"+t.t(locale, keyStandingNote, nil))
	}
	if m.Kind == KindSoon {
		blocks = append(blocks, t.t(locale, keySoonHint, nil))
	}
	if spare {
		blocks = append(blocks, t.t(locale, keyAdvice, nil))
	}
	return strings.Join(blocks, "\n\n")
}

// controllers writes one line per controller, at most limit.
func (t texts) controllers(locale string, list []scannerapp.Controller, limit int, tz *string) string {
	var b strings.Builder
	for i, c := range list {
		if i >= limit {
			b.WriteString("\n" + t.t(locale, keyMore, map[string]any{"N": len(list) - limit}))
			break
		}
		kind, mark := keyKindOnce, "👤 "
		if c.Kind == scannerapp.PassKindStanding {
			kind, mark = keyKindStanding, "⭐ "
		}
		state := t.t(locale, keyPhoneOff, nil)
		switch {
		case c.PhonesConnected > 0 && c.LastSeenAt != nil:
			state = t.t(locale, keyPhoneSeen, map[string]any{"When": when(*c.LastSeenAt, tz)})
		case c.PhonesConnected > 0:
			state = t.t(locale, keyPhoneOn, nil)
		}
		b.WriteString("\n" + mark + t.t(locale, keyLine, map[string]any{
			"Name": esc(c.Name, maxNameRunes), "Label": t.t(locale, kind, nil), "State": state,
		}))
	}
	return b.String()
}

func (t texts) buttons(locale string, m message) [][]salesnotify.Button {
	var rows [][]salesnotify.Button
	add := func(text, data string) { rows = append(rows, []salesnotify.Button{{Text: text, Data: data}}) }
	for i, d := range m.Dates {
		if i >= maxDates {
			break
		}
		label := t.t(locale, keyAddBtn, nil)
		if len(m.Dates) > 1 {
			label = t.t(locale, keyAddDateBtn, map[string]any{"When": dayTime(d.StartAt, d.Timezone), "Name": cut(d.EventName, maxButtonRunes)})
		}
		add(label, doorbutton.AddController(m.OrgID, d.SessionID))
	}
	add(t.t(locale, keyPhoneBtn, nil), doorbutton.ConnectPhone(m.OrgID))
	add(t.t(locale, keyListBtn, nil), doorbutton.Controllers(m.OrgID))
	return rows
}

func esc(s string, limit int) string { return html.EscapeString(cut(s, limit)) }

func cut(s string, limit int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) <= limit {
		return string(r)
	}
	return string(r[:limit-1]) + "…"
}

// inZone is the moment on the venue's clock; without a known zone it is UTC,
// and suffix says so.
func inZone(at time.Time, tz *string) (local time.Time, suffix string) {
	if tz != nil && *tz != "" {
		if loc, err := time.LoadLocation(*tz); err == nil {
			return at.In(loc), ""
		}
	}
	return at.UTC(), " UTC"
}

func when(at time.Time, tz *string) string {
	l, suffix := inZone(at, tz)
	// allow:timeformat: human-readable date for an organizer's chat message, not a wire timestamp
	return l.Format("02.01.2006 15:04") + suffix
}

func dayTime(at time.Time, tz *string) string {
	l, _ := inZone(at, tz)
	// allow:timeformat: human-readable date for a button, not a wire timestamp
	return l.Format("02.01 15:04")
}

func clock(at time.Time, tz *string) string {
	l, _ := inZone(at, tz)
	// allow:timeformat: human-readable time for an organizer's chat message, not a wire timestamp
	return l.Format("15:04")
}
