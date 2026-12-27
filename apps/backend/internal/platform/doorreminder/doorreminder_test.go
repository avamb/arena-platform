package doorreminder

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/doorbutton"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

func TestDue_Windows(t *testing.T) {
	now := time.Date(2090, 5, 1, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		left time.Duration
		want string
	}{
		{24*time.Hour + time.Second, ""},
		{24 * time.Hour, KindDay},
		{20*time.Hour + time.Second, KindDay},
		{20 * time.Hour, ""},
		{3*time.Hour + time.Second, ""},
		{3 * time.Hour, KindSoon},
		{30*time.Minute + time.Second, KindSoon},
		{30 * time.Minute, ""},
		{-time.Hour, ""},
	} {
		if got := Due(now, now.Add(c.left)); got != c.want {
			t.Errorf("Due(%v before) = %q, want %q", c.left, got, c.want)
		}
	}
}

func ptr[T any](v T) *T { return &v }

func testTexts(t *testing.T) texts {
	t.Helper()
	b, err := i18n.NewBundle()
	if err != nil {
		t.Fatal(err)
	}
	return texts{b}
}

func sampleMessage(kind string, dates int) message {
	start := time.Date(2090, 5, 2, 18, 0, 0, 0, time.UTC)
	seen := time.Date(2090, 5, 1, 9, 30, 0, 0, time.UTC)
	m := message{Kind: kind, OrgID: uuid.New(), OrgName: "Tom & Co", Standing: []scannerapp.Controller{
		{Name: "Oleg", Kind: scannerapp.PassKindStanding, PhonesConnected: 0},
	}}
	for i := 0; i < dates; i++ {
		m.Dates = append(m.Dates, scannerapp.OverviewSession{
			SessionID: uuid.New(), EventName: "Show <1>", StartAt: start.Add(time.Duration(i) * time.Minute),
			DoorsOpenAt: ptr(start.Add(-time.Hour)), Timezone: ptr("Europe/Madrid"), VenueName: ptr("Hall"), PhonesConnected: 1,
			Controllers: []scannerapp.Controller{{Name: "Anna <b>", Kind: scannerapp.PassKindStandard, PhonesConnected: 1, LastSeenAt: &seen}},
		})
	}
	return m
}

func TestRender_EveryLocale(t *testing.T) {
	tx := testTexts(t)
	en, _ := tx.render("en", sampleMessage(KindDay, 1))
	for _, loc := range []string{"en", "ru", "es", "uk"} {
		for _, k := range MessageKeys {
			if got := tx.t(loc, k, nil); got == k || got == "" {
				t.Errorf("%s: no text for %s", loc, k)
			}
		}
		for _, kind := range []string{KindDay, KindSoon} {
			m := sampleMessage(kind, 1)
			text, rows := tx.render(loc, m)
			if loc != "en" && kind == KindDay && text == en {
				t.Errorf("%s: English text", loc)
			}
			// 18:00 UTC is 20:00 in Madrid in May; the doors open at 19:00.
			for _, want := range []string{"Show &lt;1&gt;", "Anna &lt;b&gt;", "Tom &amp; Co", "02.05.2090 20:00", "19:00", "Hall", "Oleg", "01.05.2090 11:30", tx.t(loc, keyAdvice, nil), tx.t(loc, keyStandingNote, nil)} {
				if !strings.Contains(text, want) {
					t.Errorf("%s/%s: no %q in\n%s", loc, kind, want, text)
				}
			}
			if strings.Contains(text, "{{") || strings.Contains(text, "bot.") || strings.Contains(text, "<no value>") {
				t.Errorf("%s/%s: raw template:\n%s", loc, kind, text)
			}
			if strings.Contains(text, tx.t(loc, keySoonHint, nil)) != (kind == KindSoon) {
				t.Errorf("%s/%s: hint of the soon reminder", loc, kind)
			}
			if len(rows) != 3 || rows[0][0].Data != doorbutton.AddController(m.OrgID, m.Dates[0].SessionID) ||
				rows[1][0].Data != doorbutton.ConnectPhone(m.OrgID) || rows[2][0].Data != doorbutton.Controllers(m.OrgID) {
				t.Errorf("%s: buttons %+v", loc, rows)
			}
			t.Logf("%s/%s\n%s\n%v", loc, kind, text, rows)
		}
	}
}

func TestRender_TwoPhonesNeedNoAdvice(t *testing.T) {
	tx := testTexts(t)
	m := sampleMessage(KindDay, 2)
	m.Dates[0].PhonesConnected, m.Dates[1].PhonesConnected = 2, 3
	if text, _ := tx.render("en", m); strings.Contains(text, tx.t("en", keyAdvice, nil)) {
		t.Fatalf("advice with two phones:\n%s", text)
	}
}

func TestRender_ManyDatesAndLongLists(t *testing.T) {
	tx := testTexts(t)
	m := sampleMessage(KindDay, 11)
	text, rows := tx.render("en", m)
	if n := strings.Count(text, "Show &lt;1&gt;"); n != maxDates || !strings.Contains(text, "and 3 more dates") {
		t.Fatalf("%d dates listed:\n%s", n, text)
	}
	if strings.Count(text, "Oleg") != 1 {
		t.Fatal("a permanent controller is listed once")
	}
	if len(rows) != maxDates+2 {
		t.Fatalf("%d button rows", len(rows))
	}
	for _, r := range rows {
		if len(r[0].Data) > 64 {
			t.Fatalf("callback data of %d bytes", len(r[0].Data))
		}
	}
	// Long names and long lists: the message still fits.
	for i := range m.Dates {
		m.Dates[i].EventName, m.Dates[i].VenueName = strings.Repeat("&", 300), ptr(strings.Repeat("я", 300))
		for n := 0; n < 40; n++ {
			m.Dates[i].Controllers = append(m.Dates[i].Controllers, scannerapp.Controller{Name: strings.Repeat("ж", 80), Kind: scannerapp.PassKindStandard})
		}
	}
	for n := 0; n < 100; n++ {
		m.Standing = append(m.Standing, scannerapp.Controller{Name: strings.Repeat("😀", 80), Kind: scannerapp.PassKindStanding})
	}
	for _, loc := range []string{"en", "ru", "es", "uk"} {
		if text, _ := tx.render(loc, m); textUnits(text) > maxText {
			t.Errorf("%s: %d units", loc, textUnits(text))
		}
	}
}

func TestRender_WithoutZoneOrControllers(t *testing.T) {
	tx := testTexts(t)
	m := sampleMessage(KindSoon, 1)
	m.Standing, m.Dates[0].Controllers, m.Dates[0].Timezone, m.Dates[0].DoorsOpenAt, m.Dates[0].VenueName = nil, nil, nil, nil, nil
	text, _ := tx.render("en", m)
	if !strings.Contains(text, "02.05.2090 18:00 UTC\n"+tx.t("en", keyNone, nil)) {
		t.Fatalf("text:\n%s", text)
	}
}
